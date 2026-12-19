package labnet

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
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
