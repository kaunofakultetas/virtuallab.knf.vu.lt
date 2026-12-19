package labnet

import (
	"bytes"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

func dnsMsg(t testing.TB, m dnsmessage.Message) []byte {
	b, err := m.Pack()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func question(name string, typ dnsmessage.Type) dnsmessage.Question {
	return dnsmessage.Question{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET}
}

func query(id uint16, q dnsmessage.Question, ednsSize uint16) dnsmessage.Message {
	m := dnsmessage.Message{Header: dnsmessage.Header{ID: id, RecursionDesired: true}, Questions: []dnsmessage.Question{q}}
	if ednsSize != 0 {
		m.Additionals = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName("."), Type: dnsmessage.TypeOPT, Class: dnsmessage.Class(ednsSize)},
			Body:   &dnsmessage.OPTResource{},
		}}
	}
	return m
}

func dnsSeeds(t testing.TB) map[string][]byte {
	a := question("example.com.", dnsmessage.TypeA)
	twoQ := query(1, a, 0)
	twoQ.Questions = append(twoQ.Questions, a)
	resp := query(1, a, 0)
	resp.Header.Response = true
	withAnswer := query(1, a, 0)
	withAnswer.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: a.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}, Body: &dnsmessage.AResource{A: [4]byte{1, 2, 3, 4}}}}
	notify := query(1, a, 0)
	notify.Header.OpCode = 4
	chaos := query(1, dnsmessage.Question{Name: a.Name, Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassCHAOS}, 0)
	return map[string][]byte{
		"a":            dnsMsg(t, query(1, a, 0)),
		"a edns 4096":  dnsMsg(t, query(2, a, 4096)),
		"a edns 512":   dnsMsg(t, query(3, a, 512)),
		"txt":          dnsMsg(t, query(4, question("example.com.", dnsmessage.TypeTXT), 1232)),
		"any":          dnsMsg(t, query(5, question("example.com.", dnsmessage.TypeALL), 0)),
		"axfr":         dnsMsg(t, query(6, question("example.com.", dnsmessage.TypeAXFR), 0)),
		"ixfr":         dnsMsg(t, query(7, question("example.com.", typeIXFR), 0)),
		"https":        dnsMsg(t, query(8, question("example.com.", dnsmessage.TypeHTTPS), 0)),
		"svcb":         dnsMsg(t, query(9, question("example.com.", dnsmessage.TypeSVCB), 0)),
		"two":          dnsMsg(t, twoQ),
		"response":     dnsMsg(t, resp),
		"with answer":  dnsMsg(t, withAnswer),
		"notify":       dnsMsg(t, notify),
		"chaos":        dnsMsg(t, chaos),
		"short":        {0, 1, 0, 0},
		"garbage":      bytes.Repeat([]byte{0xc0}, 40),
		"empty header": make([]byte, 12),
	}
}

func TestCheckQuery(t *testing.T) {
	seeds := dnsSeeds(t)
	for name, want := range map[string]string{
		"a": "forward", "a edns 4096": "forward", "a edns 512": "forward", "txt": "forward",
		"any": "refused", "axfr": "refused", "ixfr": "refused", "https": "refused", "svcb": "refused",
		"two": "drop", "response": "drop", "with answer": "drop", "notify": "drop", "chaos": "drop",
		"short": "drop", "garbage": "drop", "empty header": "drop",
	} {
		fwd, answer := checkQuery(seeds[name])
		got := "drop"
		switch {
		case fwd != nil && answer == nil:
			got = "forward"
		case fwd == nil && answer != nil:
			var m dnsmessage.Message
			if m.Unpack(answer) == nil && m.Header.RCode == dnsmessage.RCodeRefused && m.Header.Response {
				got = "refused"
			}
		}
		if got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	// The client's EDNS buffer size is capped, so no answer needs IP
	// fragmentation; smaller sizes pass unchanged.
	for name, size := range map[string]dnsmessage.Class{"a edns 4096": maxDNSAnswer, "a edns 512": 512} {
		fwd, _ := checkQuery(seeds[name])
		var m dnsmessage.Message
		if err := m.Unpack(fwd); err != nil || m.Additionals[0].Header.Class != size {
			t.Errorf("%s: forwarded %+v (%v)", name, m.Additionals, err)
		}
	}
}

func TestCheckReply(t *testing.T) {
	q := question("example.com.", dnsmessage.TypeTXT)
	sent := dnsMsg(t, query(7, q, 1232))
	answer := func(id uint16, q dnsmessage.Question, txt int) []byte {
		m := query(id, q, 0)
		m.Header.Response = true
		for range txt {
			m.Answers = append(m.Answers, dnsmessage.Resource{
				Header: dnsmessage.ResourceHeader{Name: q.Name, Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassINET},
				Body:   &dnsmessage.TXTResource{TXT: []string{string(bytes.Repeat([]byte("x"), 200))}},
			})
		}
		return dnsMsg(t, m)
	}
	if r, ok := checkReply(sent, answer(7, q, 2)); !ok || len(r) > maxDNSAnswer {
		t.Fatalf("a good answer: %v %d", ok, len(r))
	}
	if _, ok := checkReply(sent, answer(8, q, 1)); ok {
		t.Fatal("accepted another query's ID")
	}
	if _, ok := checkReply(sent, answer(7, question("evil.com.", dnsmessage.TypeTXT), 1)); ok {
		t.Fatal("accepted another question")
	}
	if _, ok := checkReply(sent, sent); ok {
		t.Fatal("accepted a query as an answer")
	}
	big := answer(7, q, 10)
	r, ok := checkReply(sent, big)
	var m dnsmessage.Message
	if !ok || len(r) > maxDNSAnswer || m.Unpack(r) != nil || !m.Header.Truncated || m.Header.ID != 7 || len(m.Questions) != 1 || m.Questions[0] != q || len(m.Answers) != 0 {
		t.Fatalf("a %d-byte answer became %+v (%v)", len(big), m, ok)
	}
}

// Whatever a VM sends, checkQuery never panics, and passes on only a single
// IN question with a capped buffer size, or a REFUSED answer to the same ID.
func FuzzDNSQuery(f *testing.F) {
	for _, s := range dnsSeeds(f) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		fwd, answer := checkQuery(b)
		if fwd != nil && answer != nil {
			t.Fatal("both forwarded and answered")
		}
		var m dnsmessage.Message
		switch {
		case fwd != nil:
			if err := m.Unpack(fwd); err != nil {
				t.Fatalf("forwarded an unparseable query: %v", err)
			}
			if m.Header.Response || len(m.Questions) != 1 || m.Questions[0].Class != dnsmessage.ClassINET || len(m.Answers)+len(m.Authorities) != 0 {
				t.Fatalf("forwarded %+v", m)
			}
			if len(m.Additionals) > 1 || len(m.Additionals) == 1 && (m.Additionals[0].Header.Type != dnsmessage.TypeOPT || m.Additionals[0].Header.Class > maxDNSAnswer) {
				t.Fatalf("forwarded additionals %+v", m.Additionals)
			}
		case answer != nil:
			if err := m.Unpack(answer); err != nil || m.Header.RCode != dnsmessage.RCodeRefused || m.Header.ID != be16(b) {
				t.Fatalf("answered %+v (%v)", m, err)
			}
		}
	})
}
