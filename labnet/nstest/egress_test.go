package nstest

// Traffic leaving the lab: what the V1 Gateway's forward chain dropped, and
// what labnet now proxies or answers itself. The internet is a namespace at
// 198.51.100.2 behind the host's uplink0.

import (
	"testing"
	"time"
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
