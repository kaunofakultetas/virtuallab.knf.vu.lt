package labnet

import (
	"testing"
	"time"

	ft "virtuallab.knf.vu.lt/labnet/internal/frametest"
)

func TestLogRing(t *testing.T) {
	var l portLog
	now := time.Now()
	// A flood of one drop is one entry, counted.
	for range 1000 {
		l.add(frameEntry(RateLimited, tcpFrame(macB, macA, ipA, ipB, 1, 22, ft.SYN), now))
	}
	s := l.snapshot()
	if len(s.Entries) != 1 || s.Entries[0].Count != 1000 || s.Entries[0].Dport != 22 || s.Entries[0].Src.String() != "10.200.5.10" {
		t.Fatalf("flood: %+v", s.Entries)
	}
	// The ring keeps the newest logSize entries, oldest first.
	for i := range logSize + 10 {
		l.add(frameEntry(CrossGroupDenied, tcpFrame(gwMAC, macA, ipA, ipC, 1, uint16(i), ft.SYN), now))
	}
	s = l.snapshot()
	if len(s.Entries) != logSize || s.Entries[0].Dport != 10 || s.Entries[logSize-1].Dport != logSize+9 {
		t.Fatalf("ring: %d entries, first port %d, last %d", len(s.Entries), s.Entries[0].Dport, s.Entries[logSize-1].Dport)
	}
	// A frame that does not parse still gets its reason logged.
	l.add(frameEntry(Malformed, []byte{1, 2, 3}, now))
	if s = l.snapshot(); s.Entries[logSize-1].Reason != Malformed {
		t.Fatalf("malformed: %+v", s.Entries[logSize-1])
	}
}

func TestLogFlows(t *testing.T) {
	var l portLog
	now := time.Now()
	syn := tcpFrame(macB, macA, ipA, ipB, 40000, 22, ft.SYN)
	l.flow(syn, now)
	l.flow(syn, now)
	l.flow(tcpFrame(macB, macA, ipA, ipB, 40000, 22, ft.ACK), now)                      // not a start
	l.flow(tcpFrame(macB, macA, ipA, ipB, 22, 40000, ft.SYN|ft.ACK), now)               // not a start
	l.flow(ipFrame(macB, macA, ipA, ipB, ft.ProtoICMP, ft.ICMPEcho(0, 1, 1, nil)), now) // a reply
	l.flow(ipFrame(macB, macA, ipA, ipB, ft.ProtoUDP, ft.UDP(5000, 53, nil)), now)
	s := l.snapshot()
	if len(s.Flows) != 2 {
		t.Fatalf("flows: %+v", s.Flows)
	}
	for _, f := range s.Flows {
		if f.Proto == protoTCP && (f.Starts != 2 || f.Dport != 22) || f.Proto == protoUDP && f.Dport != 53 {
			t.Fatalf("flow %+v", f)
		}
	}
	for i := range maxFlows + 5 {
		l.flow(tcpFrame(macB, macA, ipA, ipB, 1, uint16(1000+i), ft.SYN), now)
	}
	if s = l.snapshot(); len(s.Flows) != maxFlows || s.FlowsDropped != 7 {
		t.Fatalf("%d flows, %d dropped", len(s.Flows), s.FlowsDropped)
	}
}
