package labnet

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"

	ft "virtuallab.knf.vu.lt/labnet/internal/frametest"
)

// A TCP segment with sequence numbers and a partial checksum, the way a
// guest with checksum offload sends it (NEEDS_CSUM: only the pseudo-header
// sum is filled in).
func partialTCP(src, dst [4]byte, sport, dport uint16, seq, ack uint32, flags uint8, payload []byte) []byte {
	t := ft.TCP(sport, dport, flags, payload)
	binary.BigEndian.PutUint32(t[4:], seq)
	binary.BigEndian.PutUint32(t[8:], ack)
	sum := csumAdd(csumAdd(0, src[:]), dst[:]) + protoTCP + uint32(len(t))
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	binary.BigEndian.PutUint16(t[16:], uint16(sum))
	return t
}

// The two things labnet assumes about gVisor: a SYN with only a partial
// checksum is accepted, and a GSO super-frame (several segments' worth,
// IPv4 total length 0, larger than the MSS) is taken whole.
func TestStackGSO(t *testing.T) {
	conns := make(chan net.Conn, 1)
	n, err := newNetstack(func(r *tcp.ForwarderRequest) {
		var wq waiter.Queue
		ep, err := r.CreateEndpoint(&wq)
		if err != nil {
			r.Complete(true)
			return
		}
		r.Complete(false)
		conns <- gonet.NewTCPConn(&wq, ep)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n.close()

	vm, origin := ft.IP("10.200.5.10"), ft.IP("198.51.100.2")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	n.inject(ft.IPv4(vm, origin, protoTCP, partialTCP(vm, origin, 40000, 443, 1000, 0, tcpSYN, nil)))
	synack := n.read(ctx)
	if synack == nil {
		t.Fatal("no SYN-ACK")
	}
	tcpHdr := synack[20:]
	if tcpHdr[13] != tcpSYN|tcpACK || binary.BigEndian.Uint32(tcpHdr[8:]) != 1001 {
		t.Fatalf("not a SYN-ACK for our SYN: % x", synack)
	}
	// Outbound packets must carry complete checksums: labnet writes them
	// to the VM with a zero vnet header.
	pseudo := csumAdd(csumAdd(0, synack[12:16]), synack[16:20]) + protoTCP + uint32(len(tcpHdr))
	if csumFold(csumAdd(pseudo, tcpHdr)) != 0 || csumFold(csumAdd(0, synack[:20])) != 0 {
		t.Fatal("SYN-ACK checksum is not complete")
	}
	isn := binary.BigEndian.Uint32(tcpHdr[4:])
	n.inject(ft.IPv4(vm, origin, protoTCP, partialTCP(vm, origin, 40000, 443, 1001, isn+1, tcpACK, nil)))

	data := bytes.Repeat([]byte("labnet-gso-"), 300) // 3300 bytes: several 536-byte MSS segments
	super := ft.IPv4(vm, origin, protoTCP, partialTCP(vm, origin, 40000, 443, 1001, isn+1, tcpACK|0x08, data))
	super[2], super[3] = 0, 0 // Windows LSO leaves the total length at 0
	n.inject(super)

	var c net.Conn
	select {
	case c = <-conns:
	case <-ctx.Done():
		t.Fatal("forwarder never accepted the connection")
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got := make([]byte, len(data))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("data differs")
	}
}

// A ClientHello as crypto/tls sends it, captured from a pipe.
func clientHello(t testing.TB, sni string) []byte {
	c, s := net.Pipe()
	defer s.Close()
	go func() {
		tls.Client(c, &tls.Config{ServerName: sni, InsecureSkipVerify: true}).Handshake()
		c.Close()
	}()
	hdr := make([]byte, 5)
	if _, err := io.ReadFull(s, hdr); err != nil {
		t.Fatal(err)
	}
	body := make([]byte, binary.BigEndian.Uint16(hdr[3:]))
	if _, err := io.ReadFull(s, body); err != nil {
		t.Fatal(err)
	}
	return append(hdr, body...)
}

// The same handshake message split over two TLS records.
func splitRecords(hello []byte) []byte {
	msg := hello[5:]
	cut := len(msg) / 2
	rec := func(b []byte) []byte {
		return append([]byte{22, hello[1], hello[2], byte(len(b) >> 8), byte(len(b))}, b...)
	}
	return append(rec(msg[:cut]), rec(msg[cut:])...)
}

// Feeds b to f over a pipe, chunk bytes at a time, then closes it.
func sniff[T any](b []byte, chunk int, f func(net.Conn) T) T {
	c, s := net.Pipe()
	defer s.Close()
	go func() {
		for i := 0; i < len(b); i += chunk {
			if _, err := c.Write(b[i:min(i+chunk, len(b))]); err != nil {
				break
			}
		}
		c.Close()
	}()
	return f(s)
}

type sniffed struct {
	name string
	seen []byte
}

func sniffSNI(c net.Conn) sniffed {
	n, s := readSNI(c)
	return sniffed{n, s}
}

func sniffHost(c net.Conn) sniffed {
	n, s := readHost(c)
	return sniffed{n, s}
}

func TestReadSNI(t *testing.T) {
	hello := clientHello(t, "Allowed.Example.com")
	for name, tc := range map[string]struct {
		in    []byte
		chunk int
		want  string
	}{
		"one write":        {hello, len(hello), "Allowed.Example.com"},
		"a byte at a time": {hello, 1, "Allowed.Example.com"},
		"two records":      {splitRecords(hello), 7, "Allowed.Example.com"},
		"no server name":   {clientHello(t, ""), 4096, ""},
		"not tls":          {[]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"), 4096, ""},
		"cut short":        {hello[:len(hello)/2], 4096, ""},
	} {
		got := sniff(tc.in, tc.chunk, sniffSNI)
		if got.name != tc.want || !bytes.HasPrefix(tc.in, got.seen) {
			t.Errorf("%s: name %q, want %q; replay is a prefix: %v", name, got.name, tc.want, bytes.HasPrefix(tc.in, got.seen))
		}
	}
	// What was read is replayed to the origin byte for byte.
	if got := sniff(hello, len(hello), sniffSNI); !bytes.Equal(got.seen, hello) {
		t.Errorf("replay is %d bytes, the hello %d", len(got.seen), len(hello))
	}
}

func TestReadHost(t *testing.T) {
	for in, want := range map[string]string{
		"GET / HTTP/1.1\r\nHost: example.com\r\n\r\n":                             "example.com",
		"GET / HTTP/1.1\r\nHost: example.com:8080\r\n\r\n":                        "example.com",
		"POST /x HTTP/1.1\r\nHost: a.example.com\r\nContent-Length: 3\r\n\r\nabc": "a.example.com",
		"GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\n\r\n":           "",
		"CONNECT example.com:443 HTTP/1.1\r\nHost: example.com\r\n\r\n":           "",
		"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n":                                        "",
		"GET / HTTP/1.1\r\nHost: a.com\r\nHost: b.com\r\n\r\n":                    "",
		"GET / HTTP/1.0\r\n\r\n":                                                  "",
		"\x16\x03\x01\x00\x05hello":                                               "",
	} {
		got := sniff([]byte(in), 3, sniffHost)
		if got.name != want || !bytes.HasPrefix([]byte(in), got.seen) {
			t.Errorf("%q: host %q, want %q", in, got.name, want)
		}
	}
	// Pipelined requests and a body are all replayed.
	two := "GET / HTTP/1.1\r\nHost: example.com\r\n\r\nGET /2 HTTP/1.1\r\nHost: evil.com\r\n\r\n"
	got := sniff([]byte(two), len(two), sniffHost)
	if got.name != "example.com" || !strings.HasPrefix(two, string(got.seen)) || len(got.seen) < len("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n") {
		t.Errorf("pipelined: %q, replay %q", got.name, got.seen)
	}
}

func TestPublicIP(t *testing.T) {
	for s, want := range map[string]bool{
		"8.8.8.8": true, "198.51.100.2": true, "::ffff:8.8.8.8": true,
		"10.0.0.1": false, "10.200.5.10": false, "172.16.0.1": false, "172.31.255.255": false, "192.168.1.1": false,
		"127.0.0.1": false, "169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false,
		"224.0.0.1": false, "255.255.255.255": false, "::ffff:10.0.0.1": false, "2001:db8::1": false,
		"172.32.0.1": true, "100.128.0.1": true,
	} {
		if got := publicIP(netip.MustParseAddr(s)); got != want {
			t.Errorf("publicIP(%s) = %v", s, got)
		}
	}
}

// Whatever a VM sends, the sniffers never panic, and what they keep for
// replay is exactly a prefix of what was sent.
func FuzzClientHelloSNI(f *testing.F) {
	hello := clientHello(f, "example.com")
	f.Add(hello)
	f.Add(splitRecords(hello))
	f.Add(clientHello(f, ""))
	f.Add([]byte("GET / HTTP/1.1\r\n\r\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		got := sniff(b, 512, sniffSNI)
		if !bytes.HasPrefix(b, got.seen) {
			t.Fatal("replay is not a prefix of the input")
		}
	})
}

func FuzzHTTPHost(f *testing.F) {
	f.Add([]byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"))
	f.Add([]byte("GET http://a/ HTTP/1.1\r\nHost: b\r\n\r\n"))
	f.Add([]byte("CONNECT a:443 HTTP/1.1\r\n\r\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		got := sniff(b, 512, sniffHost)
		if !bytes.HasPrefix(b, got.seen) {
			t.Fatal("replay is not a prefix of the input")
		}
	})
}
