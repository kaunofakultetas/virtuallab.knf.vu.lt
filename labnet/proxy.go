package labnet

// The egress proxy's TCP side: one gVisor userspace stack that terminates
// every TCP connection decide() sends it (web traffic off the lab, and DNS
// over TCP to a VM's own gateway). The host kernel never sees those packets;
// labnet opens its own connections to the origin instead.
//
// Packets go in from a tap's reader goroutine with inject, and come back out
// of the channel endpoint as complete IPv4 packets (no GSO, full checksums)
// that labnet frames for the VM's port.

import (
	"context"
	"encoding/binary"
	"fmt"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

const (
	stackNIC      = 1
	stackQueueLen = 512
	maxHalfOpen   = 256 // SYNs the forwarder handles at once; more are dropped
)

type netstack struct {
	s  *stack.Stack
	ep *channel.Endpoint
}

// accept runs in its own goroutine for every SYN that reaches the stack.
func newNetstack(accept func(*tcp.ForwarderRequest)) (*netstack, error) {
	ep := channel.New(stackQueueLen, 1500, "")
	// Guests with checksum offload send TCP with only the pseudo-header sum
	// filled in (NEEDS_CSUM). Without this, the stack drops every such SYN.
	// A VM that sends a bad checksum only corrupts its own stream.
	ep.LinkEPCapabilities = stack.CapabilityRXChecksumOffload
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol},
	})
	fail := func(what string, err tcpip.Error) (*netstack, error) {
		s.Close()
		return nil, fmt.Errorf("netstack: %s: %s", what, err)
	}
	if err := s.CreateNIC(stackNIC, ep); err != nil {
		return fail("create NIC", err)
	}
	// Accept connections to any address and answer from it.
	if err := s.SetPromiscuousMode(stackNIC, true); err != nil {
		return fail("promiscuous mode", err)
	}
	if err := s.SetSpoofing(stackNIC, true); err != nil {
		return fail("spoofing", err)
	}
	s.AddRoute(tcpip.Route{Destination: header.IPv4EmptySubnet, NIC: stackNIC})

	// Small fixed buffers: hundreds of idle browser connections must not
	// grow toward the 4 MB defaults.
	opts := []tcpip.SettableTransportProtocolOption{
		&tcpip.TCPReceiveBufferSizeRangeOption{Min: 4 << 10, Default: 64 << 10, Max: 128 << 10},
		&tcpip.TCPSendBufferSizeRangeOption{Min: 4 << 10, Default: 64 << 10, Max: 128 << 10},
		ptr(tcpip.TCPModerateReceiveBufferOption(false)),
		ptr(tcpip.TCPTimeWaitTimeoutOption(5 * time.Second)),
	}
	for _, o := range opts {
		if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, o); err != nil {
			return fail(fmt.Sprintf("option %T", o), err)
		}
	}
	fwd := tcp.NewForwarder(s, 0, maxHalfOpen, accept)
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, fwd.HandlePacket)
	return &netstack{s: s, ep: ep}, nil
}

func ptr[T any](v T) *T { return &v }

// Hands one IPv4 packet from a VM to the stack. The packet is copied. A GSO
// super-frame may carry 0 as its total length (Windows LSO); the stack needs
// the real one. It is injected whole: the stack does not enforce the MSS on
// receive, so no segmentation is needed.
func (n *netstack) inject(ip []byte) {
	b := append([]byte(nil), ip...)
	if be16(b[2:]) == 0 {
		binary.BigEndian.PutUint16(b[2:], uint16(len(b)))
		ihl := int(b[0]&0x0f) * 4
		b[10], b[11] = 0, 0
		binary.BigEndian.PutUint16(b[10:], csumFold(csumAdd(0, b[:ihl])))
	}
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(b)})
	n.ep.InjectInbound(header.IPv4ProtocolNumber, pkt)
	pkt.DecRef()
}

// The next IPv4 packet the stack sends, or nil once ctx is done.
func (n *netstack) read(ctx context.Context) []byte {
	pkt := n.ep.ReadContext(ctx)
	if pkt == nil {
		return nil
	}
	v := pkt.ToView()
	b := append([]byte(nil), v.AsSlice()...)
	v.Release()
	pkt.DecRef()
	return b
}

func (n *netstack) close() {
	n.ep.Close()
	n.s.Close()
	n.s.Wait()
}
