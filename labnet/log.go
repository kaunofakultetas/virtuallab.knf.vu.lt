package labnet

// What a port's VM did recently, for "why can my VM not reach X": the last
// decisions that dropped something or went through the egress proxy, and a
// summary of the flows the VM started. Served per port at
// GET /ports/{tap}/log.
//
// Forwarded frames are not logged one by one: only the first frame of a
// flow (a SYN, a UDP datagram, an echo request) touches the summary, so the
// bulk path stays as it is.

import (
	"fmt"
	"net/netip"
	"sync"
	"time"
)

const (
	logSize  = 256
	maxFlows = 256
)

type LogEntry struct {
	Time   time.Time  `json:"time"`   // the latest occurrence
	Reason Reason     `json:"reason"` // a drop reason, or "forward" for an allowed proxied connection
	Proto  uint8      `json:"proto,omitempty"`
	Src    netip.Addr `json:"src,omitzero"`
	Dst    netip.Addr `json:"dst,omitzero"`
	Sport  uint16     `json:"sport,omitempty"`
	Dport  uint16     `json:"dport,omitempty"`
	Name   string     `json:"name,omitempty"` // the checked server name of a proxied connection
	Count  uint64     `json:"count"`          // consecutive identical entries, merged
}

type Flow struct {
	Dst    netip.Addr `json:"dst"`
	Proto  uint8      `json:"proto"`
	Dport  uint16     `json:"dport,omitempty"`
	Starts uint64     `json:"starts"`
	First  time.Time  `json:"first"`
	Last   time.Time  `json:"last"`
}

type flowKey struct {
	dst   [4]byte
	proto uint8
	dport uint16
}

// ponytail: the log lives on the port, so it starts empty after a re-attach
// (incus restart); keep it on the daemon by tap if admins need history.
type portLog struct {
	mu           sync.Mutex
	ring         [logSize]LogEntry
	next, n      int
	flows        map[flowKey]*Flow
	flowsDropped uint64
}

func (r Reason) MarshalText() ([]byte, error) { return []byte(r.String()), nil }

func (r *Reason) UnmarshalText(b []byte) error {
	for i, name := range reasonNames {
		if name == string(b) {
			*r = Reason(i)
			return nil
		}
	}
	return fmt.Errorf("unknown reason %q", b)
}

// Adds an entry. One that repeats the previous one (a flood, a retrying
// client) only bumps its count and time, so it cannot push the history out.
func (l *portLog) add(e LogEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n > 0 {
		last := &l.ring[(l.next+logSize-1)%logSize]
		if last.Reason == e.Reason && last.Proto == e.Proto && last.Src == e.Src && last.Dst == e.Dst && last.Dport == e.Dport && last.Name == e.Name {
			last.Count++
			last.Time = e.Time
			return
		}
	}
	e.Count = 1
	l.ring[l.next] = e
	l.next = (l.next + 1) % logSize
	l.n = min(l.n+1, logSize)
}

// Notes a flow the VM started; f is a frame labnet forwarded.
func (l *portLog) flow(f []byte, now time.Time) {
	e, ok := parseEth(f)
	if !ok || e.typ != etherIPv4 {
		return
	}
	h, ok := parseIPv4(f, true)
	if !ok || h.frag {
		return
	}
	k := flowKey{dst: h.dst, proto: h.proto}
	switch h.proto {
	case protoTCP:
		_, dport, flags, _, ok := parseTCP(h.l4)
		if !ok || flags&(tcpSYN|tcpACK) != tcpSYN {
			return
		}
		k.dport = dport
	case protoUDP:
		_, dport, _, ok := parseUDP(h.l4)
		if !ok {
			return
		}
		k.dport = dport
	case protoICMP:
		if len(h.l4) < 1 || h.l4[0] != 8 {
			return
		}
	default:
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if fl := l.flows[k]; fl != nil {
		fl.Starts++
		fl.Last = now
		return
	}
	if l.flows == nil {
		l.flows = map[flowKey]*Flow{}
	}
	if len(l.flows) >= maxFlows {
		l.flowsDropped++
		return
	}
	l.flows[k] = &Flow{Dst: netip.AddrFrom4(k.dst), Proto: k.proto, Dport: k.dport, Starts: 1, First: now, Last: now}
}

type PortLog struct {
	Entries      []LogEntry `json:"entries"` // oldest first
	Flows        []Flow     `json:"flows"`
	FlowsDropped uint64     `json:"flows_dropped"` // flows not recorded because the summary was full
}

func (l *portLog) snapshot() PortLog {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := PortLog{Entries: make([]LogEntry, 0, l.n), Flows: make([]Flow, 0, len(l.flows)), FlowsDropped: l.flowsDropped}
	for i := range l.n {
		out.Entries = append(out.Entries, l.ring[(l.next+logSize-l.n+i)%logSize])
	}
	for _, f := range l.flows {
		out.Flows = append(out.Flows, *f)
	}
	return out
}

// A log entry for a dropped frame, with whatever of its headers parse.
func frameEntry(r Reason, f []byte, now time.Time) LogEntry {
	e := LogEntry{Time: now, Reason: r}
	if eth, ok := parseEth(f); !ok || eth.typ != etherIPv4 {
		return e
	}
	h, ok := parseIPv4(f, true)
	if !ok {
		return e
	}
	e.Proto, e.Src, e.Dst = h.proto, netip.AddrFrom4(h.src), netip.AddrFrom4(h.dst)
	switch h.proto {
	case protoTCP:
		e.Sport, e.Dport, _, _, _ = parseTCP(h.l4)
	case protoUDP:
		e.Sport, e.Dport, _, _ = parseUDP(h.l4)
	}
	return e
}
