package nstest

// Traffic leaving the lab: what the V1 Gateway's forward chain dropped, and
// what labnet now proxies or answers itself. The internet is a namespace at
// 198.51.100.2 behind the host's uplink0.

import (
	"net"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func TestEgressDrops(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a, inet := e.VM("a"), e.Inet
	e.expectBlocked(t, "QUIC", "lnt-a", "quic-denied", udpProbe(a, inet, 443))
	e.expectBlocked(t, "an outside resolver over UDP", "lnt-a", "external-dns-denied", udpProbe(a, inet, 53))
	e.expectBlocked(t, "an outside resolver over TCP", "lnt-a", "external-dns-denied", tcpProbe(a, inet, inet.IP, 53, 0))
	e.expectBlocked(t, "DNS over TLS", "lnt-a", "external-dns-denied", tcpProbe(a, inet, inet.IP, 853, 0))
	e.expectBlocked(t, "another port", "lnt-a", "lab-egress-denied", tcpProbe(a, inet, inet.IP, 8080, 0))
	e.expectBlocked(t, "UDP elsewhere", "lnt-a", "lab-egress-denied", udpProbe(a, inet, 123))
	// Web traffic to private, management and campus ranges is never proxied.
	// (Loopback never leaves a VM; decide_test covers it.)
	for _, dst := range []string{"172.16.0.1", "10.10.10.1", "192.168.1.1", "169.254.169.254", "172.30.0.2"} {
		e.expectBlocked(t, "https to "+dst, "lnt-a", "proxy-bypass-denied", tcpProbe(a, inet, ip(dst), 443, 0))
	}
	e.expectBlocked(t, "ssh to management", "lnt-a", "lab-egress-denied", tcpProbe(a, inet, ip("10.10.10.1"), 22, 0))
}

// Nothing outside can open a connection to a VM: the host routes 10.200/16
// only into labnet-access, and the guard admits only br-lab-access there.
func TestInternetCannotReachVM(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a := e.VM("a")
	ln, err := listenTCP(a, 3389)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{}, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			c.Close()
			accepted <- struct{}{}
		}
	}()
	if c, err := dialTCP(e.Inet, a.IP, 3389, 0, 1*time.Second); err == nil {
		c.Close()
		t.Fatal("the internet opened a connection to a VM")
	}
	if err := pingProbe(e.Inet, a.IP, nil)(500 * time.Millisecond); err == nil {
		t.Fatal("the internet pinged a VM")
	}
	select {
	case <-accepted:
		t.Fatal("the VM accepted a connection from the internet")
	case <-time.After(200 * time.Millisecond):
	}
}

// ---- DNS -------------------------------------------------------------------

func TestDNS(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	dns := e.startDNS()
	a := e.VM("a")
	// Any name resolves, as on the V1 Gateway: the allowlist is not consulted.
	expectResolves(t, a, "allowed.test.", false, "198.51.100.2")
	expectResolves(t, a, "other.test.", false, "198.51.100.2")
	expectResolves(t, a, "mixed.test.", false, "198.51.100.2", "10.0.0.1")

	// Too big for one frame: truncated over UDP.
	m, err := dnsAsk(a, a.GW, dnsQuery(7, "big.test.", dnsmessage.TypeTXT, 4096), false, 4*time.Second)
	if err != nil || !m.Header.Truncated || len(m.Answers) != 0 || len(m.Questions) != 1 {
		t.Fatalf("big.test over UDP: %+v %v", m.Header, err)
	}

	// Refused without asking the upstream.
	for _, typ := range []dnsmessage.Type{dnsmessage.TypeALL, dnsmessage.TypeAXFR, dnsmessage.TypeHTTPS, dnsmessage.TypeSVCB} {
		before, asked := e.drops("lnt-a", "dns-denied"), dns.queries.Load()
		m, err := dnsAsk(a, a.GW, dnsQuery(9, "allowed.test.", typ, 0), false, 2*time.Second)
		if err != nil || m.Header.RCode != dnsmessage.RCodeRefused {
			t.Fatalf("type %v: %+v %v", typ, m.Header, err)
		}
		if e.drops("lnt-a", "dns-denied") <= before || dns.queries.Load() != asked {
			t.Fatalf("type %v: not counted, or reached the upstream", typ)
		}
	}
	e.expectBlocked(t, "not DNS at all", "lnt-a", "dns-denied", func(timeout time.Duration) error {
		_, err := dnsAsk(a, a.GW, []byte("GET / HTTP/1.0\r\n\r\n"), false, timeout)
		return err
	})

	// No answer upstream: SERVFAIL rather than a five-second client timeout.
	before := e.drops("lnt-a", "upstream-failed")
	m, err = dnsAsk(a, a.GW, dnsQuery(11, "slow.test.", dnsmessage.TypeA, 0), false, 5*time.Second)
	if err != nil || m.Header.RCode != dnsmessage.RCodeServerFailure || e.drops("lnt-a", "upstream-failed") <= before {
		t.Fatalf("slow.test: %+v %v", m.Header, err)
	}

	// Only a VM's own gateway answers.
	e.expectBlocked(t, "another group's gateway", "lnt-a", "cross-group-denied", func(timeout time.Duration) error {
		_, err := dnsAsk(a, net.IPv4(10, 200, 6, 1), dnsQuery(12, "allowed.test.", dnsmessage.TypeA, 0), false, timeout)
		return err
	})
}

// One VM cannot tie up the forwarder: queries in flight are capped per VM.
func TestDNSInflightLimit(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	e.startDNS()
	a, b := e.VM("a"), e.VM("b")
	var c net.Conn
	if err := a.Do(func() (err error) { c, err = net.Dial("udp4", net.JoinHostPort(a.GW.String(), "53")); return }); err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	before := e.drops("lnt-a", "over-limit")
	for i := range 40 {
		c.Write(dnsQuery(uint16(i), "slow.test.", dnsmessage.TypeA, 0))
	}
	deadline := time.Now().Add(2 * time.Second)
	for e.drops("lnt-a", "over-limit") < before+8 {
		if time.Now().After(deadline) {
			t.Fatalf("over-limit rose by %d, want 8", e.drops("lnt-a", "over-limit")-before)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Another VM still gets answers meanwhile.
	expectResolves(t, b, "allowed.test.", false, "198.51.100.2")
}
