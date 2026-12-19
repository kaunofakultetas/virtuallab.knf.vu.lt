package nstest

// Servers in the internet stand-in (198.51.100.2): the upstream resolver
// labnet forwards to, and, for the egress proxy, web servers.

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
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
