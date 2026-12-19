package labnet

// DNS for the lab: every group's gateway address answers on port 53 by
// forwarding to the one upstream resolver, as dnsmasq did on the V1 Gateway.
// Any name resolves. What is refused is what has no place in a lab: zone
// transfers, ANY, and HTTPS/SVCB records, which carry the ECH keys that
// would hide the TLS server name from the egress proxy.
//
// UDP queries are answered here. TCP queries (after a truncated answer) go
// through the egress proxy's stack and are spliced to the upstream.

import (
	"errors"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	maxDNSPerPort  = 32   // queries in flight per VM
	maxDNSInflight = 1024 // in total
	maxDNSQuery    = 4096
	// The largest answer sent over UDP: it fits one 1500-byte frame, so
	// labnet never fragments. Anything bigger is truncated, and the client
	// retries over TCP.
	maxDNSAnswer = 1232
	dnsTimeout   = 3 * time.Second
)

const typeIXFR dnsmessage.Type = 251

// Checks a query from a VM. It returns either the query to forward (with
// the EDNS buffer size clamped), or an answer to send back at once
// (REFUSED), or neither for something that is not a DNS query at all.
func checkQuery(b []byte) (fwd, answer []byte) {
	var m dnsmessage.Message
	if len(b) < 12 || len(b) > maxDNSQuery || m.Unpack(b) != nil {
		return nil, nil
	}
	if m.Header.Response || m.Header.OpCode != 0 || len(m.Questions) != 1 ||
		len(m.Answers) != 0 || len(m.Authorities) != 0 || len(m.Additionals) > 1 {
		return nil, nil
	}
	q := m.Questions[0]
	if q.Class != dnsmessage.ClassINET {
		return nil, nil
	}
	if len(m.Additionals) == 1 {
		opt := &m.Additionals[0].Header
		if opt.Type != dnsmessage.TypeOPT {
			return nil, nil
		}
		opt.Class = min(opt.Class, maxDNSAnswer) // OPT's class is the client's UDP buffer size
	}
	switch q.Type {
	case dnsmessage.TypeALL, dnsmessage.TypeAXFR, typeIXFR, dnsmessage.TypeHTTPS, dnsmessage.TypeSVCB:
		return nil, dnsAnswer(m.Header.ID, q, dnsmessage.RCodeRefused, false)
	}
	fwd, err := m.Pack()
	if err != nil {
		return nil, nil
	}
	return fwd, nil
}

// Checks the upstream's answer against the query that was forwarded, and
// truncates it to fit one frame. A mismatch is not passed on.
func checkReply(query, reply []byte) ([]byte, bool) {
	var qp, rp dnsmessage.Parser
	qh, err := qp.Start(query)
	if err != nil {
		return nil, false
	}
	q, err := qp.Question()
	if err != nil {
		return nil, false
	}
	rh, err := rp.Start(reply)
	if err != nil || !rh.Response || rh.ID != qh.ID {
		return nil, false
	}
	if rq, err := rp.Question(); err != nil || rq != q {
		return nil, false
	}
	if len(reply) > maxDNSAnswer {
		return dnsAnswer(rh.ID, q, rh.RCode, true), true
	}
	return reply, true
}

// A reply with no records: REFUSED, SERVFAIL, or a truncated answer.
func dnsAnswer(id uint16, q dnsmessage.Question, rcode dnsmessage.RCode, truncated bool) []byte {
	m := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: id, Response: true, RecursionDesired: true, RecursionAvailable: true, Truncated: truncated, RCode: rcode},
		Questions: []dnsmessage.Question{q},
	}
	b, _ := m.Pack() // cannot fail: the question came out of a parser
	return b
}

func servfail(query []byte) []byte {
	var p dnsmessage.Parser
	h, _ := p.Start(query)
	q, _ := p.Question()
	return dnsAnswer(h.ID, q, dnsmessage.RCodeServerFailure, false)
}

// One query, one fresh socket: a random source port per query, and a
// connected socket only accepts the upstream's own reply.
func exchangeUDP(upstream netip.AddrPort, query []byte) ([]byte, error) {
	c, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(upstream))
	if err != nil {
		return nil, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(dnsTimeout))
	if _, err := c.Write(query); err != nil {
		return nil, err
	}
	b := make([]byte, 65535)
	n, err := c.Read(b)
	if err != nil {
		return nil, err
	}
	reply, ok := checkReply(query, b[:n])
	if !ok {
		return nil, errors.New("reply does not match the query")
	}
	return reply, nil
}

// Answers one UDP query from vm, sent to its gateway. udp is a copy of the
// datagram. Runs the upstream exchange in its own goroutine; the port's
// reader never waits.
func (d *daemon) dnsQuery(p *port, vm *VM, udp []byte) {
	if p.dnsInflight.Add(1) > maxDNSPerPort || d.dnsInflight.Add(1) > maxDNSInflight {
		p.dnsInflight.Add(-1)
		d.dnsInflight.Add(-1)
		p.note(LogEntry{Reason: OverLimit, Proto: protoUDP, Src: netip.AddrFrom4(vm.IP), Dst: netip.AddrFrom4(vm.Group.Gateway), Dport: 53})
		return
	}
	go func() {
		defer d.dnsInflight.Add(-1)
		defer p.dnsInflight.Add(-1)
		defer func() {
			if r := recover(); r != nil {
				p.count(Internal)
				d.log.Error("panic answering DNS", "port", p.name, "panic", r)
			}
		}()
		sport, payload := be16(udp[0:]), udp[8:]
		refused := func(r Reason) {
			p.note(LogEntry{Reason: r, Proto: protoUDP, Src: netip.AddrFrom4(vm.IP), Dst: netip.AddrFrom4(vm.Group.Gateway), Sport: sport, Dport: 53})
		}
		fwd, answer := checkQuery(payload)
		if fwd != nil {
			var err error
			if answer, err = exchangeUDP(d.cfg.UpstreamDNS, fwd); err != nil {
				refused(UpstreamFailed)
				answer = servfail(fwd)
			}
		} else {
			refused(DNSDenied)
			if answer == nil {
				return
			}
		}
		gw := vm.Group.Gateway
		p.writeReply(buildIPv4(vm.MAC, gw, vm.IP, protoUDP, buildUDP(gw, vm.IP, 53, sport, answer)))
	}()
}
