package nstest

// Servers in the internet stand-in (198.51.100.2): the upstream resolver
// labnet forwards to, and, for the egress proxy, web servers.

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// What the fake upstream resolver answers. Names not listed get NXDOMAIN;
// slow.test never gets an answer; big.test is a TXT record too big for UDP.
var inetNames = map[string][]string{
	"allowed.test.":     {"198.51.100.2"},
	"sub.allowed.test.": {"198.51.100.2"},
	"exact.test.":       {"198.51.100.2"},
	"sub.exact.test.":   {"198.51.100.2"},
	"other.test.":       {"198.51.100.2"},
	"evilallowed.test.": {"198.51.100.2"},
	"private.test.":     {"10.200.6.12"},
	"campus.test.":      {"172.16.0.1"},
	"loop.test.":        {"127.0.0.1"},
	"host.test.":        {"198.51.100.1"}, // the host's own uplink address
	"mixed.test.":       {"198.51.100.2", "10.0.0.1"},
	"unroutable.test.":  {"203.0.113.9"},
}

type fakeDNS struct {
	udp     *net.UDPConn
	tcp     net.Listener
	queries atomic.Int64
	// rebind.test answers alternate between public and loopback.
	rebind atomic.Int64
}

func (e *Env) startDNS() *fakeDNS {
	e.t.Helper()
	s := &fakeDNS{}
	err := e.Inet.Do(func() (err error) {
		if s.udp, err = net.ListenUDP("udp4", &net.UDPAddr{Port: 53}); err != nil {
			return err
		}
		s.tcp, err = net.Listen("tcp4", "0.0.0.0:53")
		return err
	})
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { s.udp.Close(); s.tcp.Close() })
	go func() {
		b := make([]byte, 65535)
		for {
			n, peer, err := s.udp.ReadFromUDP(b)
			if err != nil {
				return
			}
			if r := s.answer(b[:n]); r != nil {
				s.udp.WriteToUDP(r, peer)
			}
		}
	}()
	go func() {
		for {
			c, err := s.tcp.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for {
					q, err := readTCPMsg(c)
					if err != nil {
						return
					}
					if r := s.answer(q); r != nil {
						writeTCPMsg(c, r)
					}
				}
			}()
		}
	}()
	return s
}

func (s *fakeDNS) answer(b []byte) []byte {
	s.queries.Add(1)
	var m dnsmessage.Message
	if m.Unpack(b) != nil || len(m.Questions) != 1 {
		return nil
	}
	q := m.Questions[0]
	name := strings.ToLower(q.Name.String())
	m.Header.Response, m.Header.RecursionAvailable = true, true
	m.Answers, m.Authorities, m.Additionals = nil, nil, nil
	rr := func(t dnsmessage.Type) dnsmessage.ResourceHeader {
		return dnsmessage.ResourceHeader{Name: q.Name, Type: t, Class: dnsmessage.ClassINET, TTL: 1}
	}
	addrs := inetNames[name]
	switch name {
	case "slow.test.":
		return nil
	case "rebind.test.":
		addrs = []string{"198.51.100.2"}
		if s.rebind.Add(1)%2 == 0 {
			addrs = []string{"127.0.0.1"}
		}
	case "big.test.":
		for range 10 {
			m.Answers = append(m.Answers, dnsmessage.Resource{Header: rr(dnsmessage.TypeTXT), Body: &dnsmessage.TXTResource{TXT: []string{strings.Repeat("x", 200)}}})
		}
	}
	if q.Type == dnsmessage.TypeA {
		for _, a := range addrs {
			m.Answers = append(m.Answers, dnsmessage.Resource{Header: rr(dnsmessage.TypeA), Body: &dnsmessage.AResource{A: [4]byte(net.ParseIP(a).To4())}})
		}
	}
	if addrs == nil && name != "big.test." {
		m.Header.RCode = dnsmessage.RCodeNameError
	}
	r, _ := m.Pack()
	return r
}

func readTCPMsg(c io.Reader) ([]byte, error) {
	var l [2]byte
	if _, err := io.ReadFull(c, l[:]); err != nil {
		return nil, err
	}
	b := make([]byte, binary.BigEndian.Uint16(l[:]))
	_, err := io.ReadFull(c, b)
	return b, err
}

func writeTCPMsg(c io.Writer, b []byte) error {
	_, err := c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(b))), b...))
	return err
}

func dnsQuery(id uint16, name string, typ dnsmessage.Type, edns uint16) []byte {
	m := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: id, RecursionDesired: true},
		Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}},
	}
	if edns != 0 {
		m.Additionals = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("."), Type: dnsmessage.TypeOPT, Class: dnsmessage.Class(edns)},
			Body:   &dnsmessage.OPTResource{},
		}}
	}
	b, err := m.Pack()
	if err != nil {
		panic(err)
	}
	return b
}

// Sends one raw DNS message from vm to server:53 and returns the answer.
func dnsAsk(vm *VM, server net.IP, msg []byte, tcp bool, timeout time.Duration) (dnsmessage.Message, error) {
	var m dnsmessage.Message
	var c net.Conn
	network := "udp4"
	if tcp {
		network = "tcp4"
	}
	if err := vm.Do(func() (err error) {
		c, err = net.DialTimeout(network, net.JoinHostPort(server.String(), "53"), timeout)
		return err
	}); err != nil {
		return m, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(timeout))
	var reply []byte
	var err error
	if tcp {
		if err = writeTCPMsg(c, msg); err == nil {
			reply, err = readTCPMsg(c)
		}
	} else if _, err = c.Write(msg); err == nil {
		b := make([]byte, 65535)
		var n int
		n, err = c.Read(b)
		reply = b[:n]
	}
	if err != nil {
		return m, err
	}
	if err := m.Unpack(reply); err != nil {
		return m, err
	}
	if m.Header.ID != binary.BigEndian.Uint16(msg) {
		return m, errors.New("answer for another query")
	}
	return m, nil
}

// An A lookup through vm's gateway that must succeed with exactly want.
func expectResolves(t *testing.T, vm *VM, name string, tcp bool, want ...string) {
	t.Helper()
	m, err := dnsAsk(vm, vm.GW, dnsQuery(42, name, dnsmessage.TypeA, 1232), tcp, 4*time.Second)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var got []string
	for _, a := range m.Answers {
		if r, ok := a.Body.(*dnsmessage.AResource); ok {
			got = append(got, net.IP(r.A[:]).String())
		}
	}
	if m.Header.RCode != dnsmessage.RCodeSuccess || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s: rcode %v, answers %v, want %v", name, m.Header.RCode, got, want)
	}
}

// ---- web ---------------------------------------------------------------------

// HTTP on :80 and HTTPS on :443 in the internet namespace. "/" echoes the
// Host and the TLS server name it saw, "/sum" returns the SHA-256 of a POST
// body, "/big" sends bigBody. accepts counts connections that reached it.
type fakeWeb struct {
	accepts atomic.Int64
	open    atomic.Int64 // connections currently open
}

const bigBody = 4 << 20

type countingListener struct {
	net.Listener
	n *atomic.Int64
}

func (l countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.n.Add(1)
	}
	return c, err
}

func (e *Env) startWeb() *fakeWeb {
	e.t.Helper()
	w := &fakeWeb{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) {
		sni := ""
		if r.TLS != nil {
			sni = r.TLS.ServerName
		}
		fmt.Fprintf(rw, "host=%s sni=%s", r.Host, sni)
	})
	mux.HandleFunc("/sum", func(rw http.ResponseWriter, r *http.Request) {
		h := sha256.New()
		io.Copy(h, r.Body)
		fmt.Fprintf(rw, "%x", h.Sum(nil))
	})
	mux.HandleFunc("/big", func(rw http.ResponseWriter, r *http.Request) {
		rw.Write(bigPayload())
	})
	for _, port := range []string{"80", "443"} {
		var ln net.Listener
		if err := e.Inet.Do(func() (err error) { ln, err = net.Listen("tcp4", "0.0.0.0:"+port); return }); err != nil {
			e.t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(mux)
		srv.Listener.Close()
		srv.Listener = countingListener{ln, &w.accepts}
		srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
			switch s {
			case http.StateNew:
				w.open.Add(1)
			case http.StateClosed, http.StateHijacked:
				w.open.Add(-1)
			}
		}
		if port == "443" {
			srv.StartTLS()
		} else {
			srv.Start()
		}
		e.t.Cleanup(srv.Close)
	}
	return w
}

func bigPayload() []byte {
	b := make([]byte, bigBody)
	for i := range b {
		b[i] = byte(i * 31)
	}
	return b
}

// An HTTP client whose connections start in vm and all go to ip, whatever
// the URL says: the URL's host becomes the Host header and the TLS server
// name, as a browser would send them.
func vmClient(vm *VM, ip net.IP, timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(addr)
			var c net.Conn
			err := vm.Do(func() (err error) {
				c, err = (&net.Dialer{}).DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
				return err
			})
			return c, err
		},
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives: true,
	}}
}

// A GET that must return 200 with a body containing want.
func webProbe(vm *VM, ip net.IP, url, want string) func(time.Duration) error {
	return func(timeout time.Duration) error {
		resp, err := vmClient(vm, ip, timeout).Get(url)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), want) {
			return fmt.Errorf("%s: %d %q", url, resp.StatusCode, body)
		}
		return nil
	}
}

// Writes raw bytes to ip:port from vm and requires an HTTP 200 back.
func rawWebProbe(vm *VM, ip net.IP, port int, raw string) func(time.Duration) error {
	return func(timeout time.Duration) error {
		c, err := dialTCP(vm, ip, port, 0, timeout)
		if err != nil {
			return err
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(timeout))
		if _, err := io.WriteString(c, raw); err != nil {
			return err
		}
		line, err := bufio.NewReader(c).ReadString('\n')
		if err != nil {
			return err
		}
		if !strings.HasPrefix(line, "HTTP/1.1 200") {
			return fmt.Errorf("got %q", line)
		}
		return nil
	}
}

// A TLS handshake to ip:443 from vm with the given server name ("" sends
// none) that must complete.
func tlsProbe(vm *VM, ip net.IP, sni string) func(time.Duration) error {
	return func(timeout time.Duration) error {
		c, err := dialTCP(vm, ip, 443, 0, timeout)
		if err != nil {
			return err
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(timeout))
		return tls.Client(c, &tls.Config{ServerName: sni, InsecureSkipVerify: true}).Handshake()
	}
}
