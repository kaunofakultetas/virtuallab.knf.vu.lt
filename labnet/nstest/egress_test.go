package nstest

// Traffic leaving the lab: what the V1 Gateway's forward chain dropped, and
// what labnet now proxies or answers itself. The internet is a namespace at
// 198.51.100.2 behind the host's uplink0.

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"

	"virtuallab.knf.vu.lt/labnet"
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

	// Too big for one frame: truncated over UDP, whole over TCP (through
	// the proxy's stack to the upstream).
	m, err := dnsAsk(a, a.GW, dnsQuery(7, "big.test.", dnsmessage.TypeTXT, 4096), false, 4*time.Second)
	if err != nil || !m.Header.Truncated || len(m.Answers) != 0 || len(m.Questions) != 1 {
		t.Fatalf("big.test over UDP: %+v %v", m.Header, err)
	}
	m, err = dnsAsk(a, a.GW, dnsQuery(8, "big.test.", dnsmessage.TypeTXT, 4096), true, 4*time.Second)
	if err != nil || m.Header.Truncated || len(m.Answers) != 10 {
		t.Fatalf("big.test over TCP: %+v, %d answers, %v", m.Header, len(m.Answers), err)
	}
	expectResolves(t, a, "other.test.", true, "198.51.100.2")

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

// ---- the egress proxy ----------------------------------------------------------

// Group 1 has an allowlist; group 2 has none, so no web access at all.
func proxyGroups() []groupSpec {
	g := standardGroups()
	g[0].domains = map[string]bool{
		"allowed.test": true, "exact.test": false, "rebind.test": false, "unroutable.test": false,
		"private.test": false, "campus.test": false, "loop.test": false, "host.test": false, "mixed.test": false,
	}
	return g
}

// 203.0.113.7 serves nothing and is routed nowhere: a connection to it can
// only succeed because labnet dialled the name instead.
var nowhere = ip("203.0.113.7")

func TestProxyAllowed(t *testing.T) {
	e := start(t, options{}, proxyGroups()...)
	e.startDNS()
	web := e.startWeb()
	a := e.VM("a")
	e.expectReach(t, "http, allowed name", webProbe(a, nowhere, "http://allowed.test/", "host=allowed.test sni="))
	e.expectReach(t, "https, allowed name", webProbe(a, nowhere, "https://allowed.test/", "sni=allowed.test"))
	e.expectReach(t, "https, subdomain", webProbe(a, nowhere, "https://sub.allowed.test/", "sni=sub.allowed.test"))
	e.expectReach(t, "https, exact entry", webProbe(a, nowhere, "https://exact.test/", "sni=exact.test"))
	e.expectReach(t, "http with a port in Host", rawWebProbe(a, nowhere, 80, "GET / HTTP/1.1\r\nHost: allowed.test:80\r\nConnection: close\r\n\r\n"))
	e.expectReach(t, "upper-case name", rawWebProbe(a, nowhere, 80, "GET / HTTP/1.1\r\nHost: ALLOWED.Test\r\nConnection: close\r\n\r\n"))

	// Bulk both ways: GSO super-frames with partial checksums into the
	// stack, and full-size segments back out of it.
	payload := bigPayload()
	want := fmt.Sprintf("%x", sha256.Sum256(payload))
	resp, err := vmClient(a, nowhere, 20*time.Second).Post("https://allowed.test/sum", "application/octet-stream", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != want {
		t.Fatalf("4 MiB upload: sum %q, want %q", got, want)
	}
	resp, err = vmClient(a, nowhere, 20*time.Second).Get("https://allowed.test/big")
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	io.Copy(h, resp.Body)
	resp.Body.Close()
	if fmt.Sprintf("%x", h.Sum(nil)) != want {
		t.Fatal("4 MiB download arrived corrupted")
	}
	if web.accepts.Load() == 0 {
		t.Fatal("nothing reached the web server")
	}
}

func TestProxyRefused(t *testing.T) {
	e := start(t, options{}, proxyGroups()...)
	e.startDNS()
	web := e.startWeb()
	a, c := e.VM("a"), e.VM("c")
	for _, url := range []string{
		"http://other.test/", "https://other.test/", // not listed
		"https://www.exact.test/",   // exact entry: no subdomains
		"https://evilallowed.test/", // not a subdomain of allowed.test
	} {
		e.expectBlocked(t, url, "lnt-a", "domain-denied", webProbe(a, nowhere, url, ""))
	}
	e.expectBlocked(t, "an IP address as Host", "lnt-a", "domain-denied", rawWebProbe(a, nowhere, 80, "GET / HTTP/1.1\r\nHost: 198.51.100.2\r\n\r\n"))
	e.expectBlocked(t, "a group with no allowlist", "lnt-c", "domain-denied", webProbe(c, nowhere, "https://allowed.test/", ""))

	e.expectBlocked(t, "TLS without a server name", "lnt-a", "no-server-name", tlsProbe(a, nowhere, ""))
	e.expectBlocked(t, "not TLS on 443", "lnt-a", "no-server-name", rawWebProbe(a, nowhere, 443, "GET / HTTP/1.1\r\nHost: allowed.test\r\n\r\n"))
	for name, raw := range map[string]string{
		"absolute form":    "GET http://allowed.test/ HTTP/1.1\r\nHost: allowed.test\r\n\r\n",
		"CONNECT":          "CONNECT allowed.test:443 HTTP/1.1\r\nHost: allowed.test\r\n\r\n",
		"HTTP/2 preface":   "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n",
		"two Host headers": "GET / HTTP/1.1\r\nHost: allowed.test\r\nHost: other.test\r\n\r\n",
		"no Host":          "GET / HTTP/1.0\r\n\r\n",
		"not HTTP":         "SSH-2.0-OpenSSH_9.9\r\n",
	} {
		e.expectBlocked(t, name, "lnt-a", "no-server-name", rawWebProbe(a, nowhere, 80, raw))
	}

	// Allowlisted names that resolve somewhere they must never lead.
	for _, name := range []string{"private.test", "campus.test", "loop.test", "host.test", "mixed.test"} {
		e.expectBlocked(t, name, "lnt-a", "private-address", webProbe(a, nowhere, "https://"+name+"/", ""))
	}
	e.expectBlocked(t, "a name that does not exist", "lnt-a", "upstream-failed", webProbe(a, nowhere, "https://nothere.allowed.test/", ""))
	e.expectBlocked(t, "an origin that cannot be reached", "lnt-a", "upstream-failed", webProbe(a, nowhere, "https://unroutable.test/", ""))
	if n := web.accepts.Load(); n != 0 {
		t.Fatalf("%d refused connections reached the web server", n)
	}
}

// Taking a name off the allowlist cuts connections already open to it, as
// restarting Squid did; so does taking the VM out of the policy. The origin
// sees its side closed; a VM still in the policy sees its side closed too.
func TestProxyRevoked(t *testing.T) {
	for _, tc := range []struct {
		name      string
		revoke    func() []groupSpec
		vmSeesCut bool
	}{
		{"domain removed", func() []groupSpec {
			g := proxyGroups()
			delete(g[0].domains, "allowed.test")
			return g
		}, true},
		{"VM removed", func() []groupSpec {
			g := proxyGroups()
			g[0].vms = []string{"b"}
			return g
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := start(t, options{}, proxyGroups()...)
			e.startDNS()
			web := e.startWeb()
			a := e.VM("a")
			conn, err := dialTCP(a, nowhere, 443, 0, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			sess := tls.Client(conn, &tls.Config{ServerName: "allowed.test", InsecureSkipVerify: true})
			if err := sess.Handshake(); err != nil {
				t.Fatal(err)
			}
			if web.open.Load() != 1 {
				t.Fatalf("%d connections open at the origin, want 1", web.open.Load())
			}
			if code := e.put(tc.revoke()...); code != http.StatusOK {
				t.Fatalf("PUT: %d", code)
			}
			for deadline := time.Now().Add(time.Second); web.open.Load() != 0; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the origin's connection stayed open")
				}
			}
			if !tc.vmSeesCut {
				return
			}
			sess.SetReadDeadline(time.Now().Add(2 * time.Second))
			start := time.Now()
			_, err = sess.Read(make([]byte, 1))
			var ne net.Error
			if err == nil || errors.As(err, &ne) && ne.Timeout() || time.Since(start) > time.Second {
				t.Fatalf("the connection was not cut: %v after %v", err, time.Since(start))
			}
		})
	}
}

// A name that changes its answer between lookups cannot lead the proxy to
// a private address: labnet resolves once, checks every address, and dials
// only an address it checked.
func TestProxyRebind(t *testing.T) {
	e := start(t, options{}, proxyGroups()...)
	e.startDNS()
	e.startWeb()
	a := e.VM("a")
	var hits atomic.Int64
	ln, err := net.Listen("tcp4", "127.0.0.1:443") // the host's own loopback
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			c.Close()
		}
	}()
	ok, refused := 0, e.drops("lnt-a", "private-address")
	for range 20 {
		if webProbe(a, nowhere, "https://rebind.test/", "sni=rebind.test")(2*time.Second) == nil {
			ok++
		}
	}
	refused = e.drops("lnt-a", "private-address") - refused
	if hits.Load() != 0 || ok == 0 || refused == 0 || ok+int(refused) != 20 {
		t.Fatalf("loopback hit %d times; %d allowed, %d refused", hits.Load(), ok, refused)
	}
}

// The guard on its own: a socket carrying the proxy's mark cannot reach a
// private address or one of the host's own, even if labnet's check failed.
func TestGuardMarkedDial(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	accessLn, err := listenTCP(e.Access, 9999)
	if err != nil {
		t.Fatal(err)
	}
	defer accessLn.Close()
	hostLn, err := net.Listen("tcp4", "198.51.100.1:9998")
	if err != nil {
		t.Fatal(err)
	}
	defer hostLn.Close()
	go func() {
		for {
			c, err := hostLn.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	dial := func(addr string, mark bool) error {
		d := net.Dialer{Timeout: time.Second}
		if mark {
			d.Control = func(_, _ string, c syscall.RawConn) error {
				var serr error
				c.Control(func(fd uintptr) { serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, 0x6c6e) })
				return serr
			}
		}
		c, err := d.Dial("tcp4", addr)
		if err == nil {
			c.Close()
		}
		return err
	}
	for _, addr := range []string{"172.30.0.2:9999", "198.51.100.1:9998"} {
		if err := dial(addr, false); err != nil {
			t.Fatalf("%s without the mark: %v", addr, err)
		}
		if err := dial(addr, true); err == nil {
			t.Fatalf("%s with the proxy's mark got through", addr)
		}
	}
}

// One VM cannot hold more than 64 proxied connections; a slot comes back
// when a connection closes.
func TestProxyConnLimit(t *testing.T) {
	e := start(t, options{}, proxyGroups()...)
	e.startDNS()
	e.startWeb()
	a, b := e.VM("a"), e.VM("b")
	var open []net.Conn
	defer func() {
		for _, c := range open {
			c.Close()
		}
	}()
	for i := range 64 {
		c, err := dialTCP(a, nowhere, 443, 0, 2*time.Second)
		if err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
		open = append(open, c)
		s := tls.Client(c, &tls.Config{ServerName: "allowed.test", InsecureSkipVerify: true})
		s.SetDeadline(time.Now().Add(2 * time.Second))
		if err := s.Handshake(); err != nil {
			t.Fatalf("connection %d: %v", i, err)
		}
	}
	e.expectBlocked(t, "the 65th connection", "lnt-a", "over-limit", tlsProbe(a, nowhere, "allowed.test"))
	e.expectReach(t, "another VM meanwhile", tlsProbe(b, nowhere, "allowed.test"))
	open[0].Close()
	open = open[1:]
	for deadline := time.Now().Add(2 * time.Second); tlsProbe(a, nowhere, "allowed.test")(time.Second) != nil; {
		if time.Now().After(deadline) {
			t.Fatal("closing a connection did not free a slot")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ---- what labnet reports ---------------------------------------------------------

func (e *Env) get(path string) (*http.Response, []byte) {
	e.t.Helper()
	resp, err := e.client.Get("http://labnet" + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, body
}

func TestMetrics(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	e.expectBlocked(t, "QUIC", "lnt-a", "quic-denied", udpProbe(e.VM("a"), e.Inet, 443))
	e.expectReach(t, "access -> a on the session port", tcpProbe(e.Access, e.VM("a"), e.VM("a").IP, sessionPort, 0))
	resp, body := e.get("/metrics")
	if ct := resp.Header.Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("Content-Type %q", ct)
	}
	for _, want := range []string{
		"# TYPE labnet_drops_total counter\n",
		`labnet_drops_total{port="lnt-a",reason="quic-denied"} `,
		`labnet_rx_frames_total{port="labnet-access"} `,
		`labnet_tx_frames_total{port="lnt-b"} `,
		"labnet_proxy_connections 0\n",
		// Only a's session was used; the idle stop reads this.
		`labnet_access_frames_total{port="lnt-b"} 0` + "\n",
	} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("no %q in\n%s", want, body)
		}
	}
	if regexp.MustCompile(`labnet_access_frames_total\{port="lnt-a"\} 0\n`).Match(body) {
		t.Fatalf("a's session frames were not counted:\n%s", body)
	}
	// Every sample line is name{labels} value.
	sample := regexp.MustCompile(`^labnet_[a-z_]+(\{[a-z]+="[a-z0-9-]+"(,[a-z]+="[a-z0-9-]+")*\})? [0-9]+$`)
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		if !strings.HasPrefix(line, "# ") && !sample.MatchString(line) {
			t.Fatalf("not a sample line: %q", line)
		}
	}
}

func TestDecisionLog(t *testing.T) {
	e := start(t, options{}, proxyGroups()...)
	e.startDNS()
	e.startWeb()
	a, b, c := e.VM("a"), e.VM("b"), e.VM("c")
	e.expectBlocked(t, "other.test", "lnt-a", "domain-denied", webProbe(a, nowhere, "https://other.test/", ""))
	e.expectReach(t, "allowed.test", webProbe(a, nowhere, "https://allowed.test/", "sni=allowed.test"))
	e.expectReach(t, "a->b", tcpProbe(a, b, b.IP, 8080, 0))
	for range 5 {
		tcpProbe(a, c, c.IP, 3389, 0)(100 * time.Millisecond)
	}

	var log labnet.PortLog
	if resp, body := e.get("/ports/lnt-a/log"); resp.StatusCode != http.StatusOK || json.Unmarshal(body, &log) != nil {
		t.Fatalf("GET log: %d %s", resp.StatusCode, body)
	}
	has := func(reason, name string, dport uint16, minCount uint64) bool {
		for _, en := range log.Entries {
			if en.Reason.String() == reason && en.Name == name && en.Dport == dport && en.Count >= minCount {
				return true
			}
		}
		return false
	}
	if !has("domain-denied", "other.test", 443, 1) || !has("forward", "allowed.test", 443, 1) {
		t.Fatalf("proxy decisions missing: %+v", log.Entries)
	}
	// Retransmitted SYNs to another group merge into one entry.
	if !has("cross-group-denied", "", 3389, 5) {
		t.Fatalf("cross-group drops not merged: %+v", log.Entries)
	}
	found := false
	for _, f := range log.Flows {
		found = found || f.Dst.String() == b.IP.String() && f.Proto == 6 && f.Dport == 8080
	}
	if !found {
		t.Fatalf("a->b:8080 not in the flows: %+v", log.Flows)
	}
	if resp, _ := e.get("/ports/lnt-zzz/log"); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown port: %d", resp.StatusCode)
	}
}
