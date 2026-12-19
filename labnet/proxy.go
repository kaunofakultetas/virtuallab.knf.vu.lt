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
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"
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
	if total := int(be16(b[2:])); total != 0 && total < len(b) {
		b = b[:total] // Ethernet padding
	}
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

// ---- the proxy ----------------------------------------------------------------

const (
	maxProxyPerPort = 64               // open proxied connections per VM
	maxProxyConns   = 4096             // in total
	sniffTimeout    = 10 * time.Second // for the whole ClientHello or request header
	sniffLimit      = 64 << 10
	dialTimeout     = 5 * time.Second
	// Marks every socket the proxy dials, so host-guard.nft can refuse
	// private and host-local destinations even if labnet's own check is
	// wrong. ("ln")
	proxyMark = 0x6c6e
)

// One open proxied connection, for revocation.
type proxyConn struct {
	tap  string
	ip   [4]byte
	conn net.Conn

	mu     sync.Mutex
	name   string   // the checked name, once known
	up     net.Conn // the origin, once dialled
	closed bool
}

func (pc *proxyConn) close() {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	pc.closed = true
	pc.conn.Close()
	if pc.up != nil {
		pc.up.Close()
	}
}

func (pc *proxyConn) setName(name string) {
	pc.mu.Lock()
	pc.name = name
	pc.mu.Unlock()
}

func (pc *proxyConn) getName() string {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.name
}

// Reports false, and closes up, if the connection was revoked meanwhile.
func (pc *proxyConn) setUpstream(up net.Conn) bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if pc.closed {
		up.Close()
		return false
	}
	pc.up = up
	return true
}

// The forwarder's handler, one goroutine per SYN. decide() already chose
// these connections; this checks again on its own, so a bug there cannot
// make the stack talk to anything but the egress path.
func (d *daemon) accept(r *tcp.ForwarderRequest) {
	if d.ctx.Err() != nil { // shutting down
		r.Complete(true)
		return
	}
	id := r.ID()
	vmIP, dst, dport := id.RemoteAddress.As4(), id.LocalAddress.As4(), id.LocalPort
	vm := d.store.cur.Load().vmAt(vmIP)
	var p *port
	if vm != nil {
		p = (*d.ports.Load())[vm.Tap]
	}
	ok := p != nil && (dst == vm.Group.Gateway && dport == 53 ||
		(dport == 80 || dport == 443) && !blocked(dst))
	if !ok {
		r.Complete(true)
		return
	}
	if p.proxyConns.Add(1) > maxProxyPerPort || d.proxyConns.Add(1) > maxProxyConns {
		p.proxyConns.Add(-1)
		d.proxyConns.Add(-1)
		p.note(connEntry(OverLimit, vmIP, dst, dport, ""))
		r.Complete(true)
		return
	}
	defer d.proxyConns.Add(-1)
	defer p.proxyConns.Add(-1)
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		r.Complete(true)
		return
	}
	r.Complete(false)
	ep.SocketOptions().SetKeepAlive(true)
	pc := &proxyConn{tap: vm.Tap, ip: vmIP, conn: gonet.NewTCPConn(&wq, ep)}
	if !p.addProxied(pc) {
		pc.close()
		return
	}
	defer p.removeProxied(pc)
	defer pc.close()
	defer func() {
		if r := recover(); r != nil {
			p.count(Internal)
			d.log.Error("panic in the egress proxy", "port", p.name, "panic", fmt.Sprint(r))
		}
	}()
	d.serveConn(p, pc, dst, dport)
}

// A log entry for a proxied connection. name must be a checked one or "".
func connEntry(r Reason, vmIP, dst [4]byte, dport uint16, name string) LogEntry {
	return LogEntry{Reason: r, Proto: protoTCP, Src: netip.AddrFrom4(vmIP), Dst: netip.AddrFrom4(dst), Dport: dport, Name: name}
}

func (d *daemon) serveConn(p *port, pc *proxyConn, dst [4]byte, dport uint16) {
	if dport == 53 { // DNS over TCP to the gateway: spliced to the upstream
		up, err := d.dial(netip.AddrPortFrom(d.cfg.UpstreamDNS.Addr(), d.cfg.UpstreamDNS.Port()), false)
		if err != nil {
			p.note(connEntry(UpstreamFailed, pc.ip, dst, dport, ""))
			return
		}
		if pc.setUpstream(up) {
			splice(pc.conn, up, nil)
		}
		return
	}

	var name string
	var seen []byte
	if dport == 443 {
		name, seen = readSNI(pc.conn)
	} else {
		name, seen = readHost(pc.conn)
	}
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	logged := "" // only a name that passed validName reaches the log
	if validName(name) {
		logged = name
	}
	note := func(r Reason) { p.note(connEntry(r, pc.ip, dst, dport, logged)) }
	refuse := func(r Reason) {
		note(r) // before the close, so a client that sees the close sees the count
		if dport == 80 {
			msg := "labnet: this lab's allowlist does not include that site\n"
			fmt.Fprintf(pc.conn, "HTTP/1.1 403 Forbidden\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(msg), msg)
		}
	}
	if name == "" {
		refuse(NoServerName)
		return
	}
	// The name is recorded before the policy is read, so a revocation that
	// lands in between is seen either here or by recheck.
	pc.setName(name)
	vm := d.store.cur.Load().vmAt(pc.ip)
	if !validName(name) || vm == nil || vm.Tap != pc.tap || !vm.Group.allows(name) {
		refuse(DomainDenied)
		return
	}

	// Dial the name, never the address the VM chose: resolve it once,
	// refuse it if any answer is private or the host's own, and dial an
	// address that was checked.
	ctx, cancel := context.WithTimeout(d.ctx, dialTimeout)
	ips, err := d.resolver.LookupNetIP(ctx, "ip4", name+".")
	cancel()
	if err != nil || len(ips) == 0 {
		note(UpstreamFailed)
		return
	}
	for _, ip := range ips {
		if !publicIP(ip) {
			note(PrivateAddress)
			return
		}
	}
	var up net.Conn
	for _, ip := range ips[:min(3, len(ips))] {
		if up, err = d.dial(netip.AddrPortFrom(ip.Unmap(), dport), true); err == nil {
			break
		}
	}
	if err != nil {
		note(UpstreamFailed)
		return
	}
	note(Forward)
	if pc.setUpstream(up) {
		splice(pc.conn, up, seen)
	}
}

// A public IPv4 address that is not one of the host's own.
func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.Is4() || blocked(ip.As4()) {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(net.IP(ip.AsSlice())) {
			return false
		}
	}
	return true
}

// Dials for the proxy. Web dials are marked and checked once more just
// before connect; the upstream resolver is private, so its dials are not.
func (d *daemon) dial(to netip.AddrPort, web bool) (net.Conn, error) {
	dl := net.Dialer{Timeout: dialTimeout}
	if web {
		dl.ControlContext = func(_ context.Context, _, address string, c syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !publicIP(ap.Addr()) {
				return fmt.Errorf("refusing to dial %s", address)
			}
			var serr error
			if err := c.Control(func(fd uintptr) {
				serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_MARK, proxyMark)
			}); err != nil {
				return err
			}
			return serr
		}
	}
	return dl.DialContext(d.ctx, "tcp4", to.String())
}

// Copies both ways until both sides are done. seen is what was already
// read from the VM while looking for the name.
func splice(vm, up net.Conn, seen []byte) {
	if len(seen) > 0 {
		if _, err := up.Write(seen); err != nil {
			return
		}
	}
	done := make(chan struct{})
	go func() {
		io.Copy(vm, up)
		closeWrite(vm)
		close(done)
	}()
	io.Copy(up, vm)
	closeWrite(up)
	<-done
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
	}
}

// Closes every proxied connection the new policy no longer allows: its VM
// is gone or moved, or its name left the group's allowlist. The V1 Gateway
// restarted Squid for the same effect.
func (d *daemon) recheck(pol *Policy) {
	for _, p := range *d.ports.Load() {
		p.proxyMu.Lock()
		for pc := range p.proxied {
			vm := pol.vmAt(pc.ip)
			if name := pc.getName(); vm == nil || vm.Tap != pc.tap || name != "" && !vm.Group.allows(name) {
				pc.close()
			}
		}
		p.proxyMu.Unlock()
	}
}

// Delivers one packet from the stack to its VM, framed from the gateway.
// Only the egress path's own replies pass: from a public address on 80 or
// 443, or from the VM's gateway on 53. The stack can never speak as another
// VM, as Access or as the host.
func (d *daemon) deliver(ip []byte) {
	if len(ip) < 40 || ip[0]>>4 != 4 || ip[9] != protoTCP {
		return
	}
	ihl := int(ip[0]&0x0f) * 4
	if len(ip) < ihl+20 {
		return
	}
	src, dst, sport := [4]byte(ip[12:16]), [4]byte(ip[16:20]), be16(ip[ihl:])
	vm := d.store.cur.Load().vmAt(dst)
	if vm == nil {
		return
	}
	if !(src == vm.Group.Gateway && sport == 53 || (sport == 80 || sport == 443) && !blocked(src)) {
		return
	}
	out := (*d.ports.Load())[vm.Tap]
	if out == nil {
		return
	}
	f := make([]byte, ethHdrLen+len(ip))
	copy(f[0:6], vm.MAC[:])
	copy(f[6:12], gwMAC[:])
	binary.BigEndian.PutUint16(f[12:], etherIPv4)
	copy(f[ethHdrLen:], ip)
	out.writeReply(padFrame(f))
}

func (d *daemon) deliverLoop(ctx context.Context) {
	defer d.wg.Done()
	for {
		ip := d.stack.read(ctx)
		if ip == nil {
			return
		}
		d.deliver(ip)
	}
}

// ---- finding the name ----------------------------------------------------------

// A read-only view of the VM's connection for crypto/tls: it reads through
// the recorder, and anything the TLS server would write (an alert) goes
// nowhere.
type sniffConn struct {
	net.Conn
	r io.Reader
}

func (c sniffConn) Read(b []byte) (int, error) { return c.r.Read(b) }
func (sniffConn) Write(b []byte) (int, error)  { return 0, io.EOF }

// The server name from a TLS ClientHello, and every byte read to find it.
// crypto/tls does the parsing, including a ClientHello split over several
// records; it is stopped right after the hello, before anything is sent.
func readSNI(c net.Conn) (name string, seen []byte) {
	var rec bytes.Buffer
	c.SetReadDeadline(time.Now().Add(sniffTimeout))
	defer c.SetReadDeadline(time.Time{})
	tee := io.TeeReader(io.LimitReader(c, sniffLimit), &rec)
	tls.Server(sniffConn{c, tee}, &tls.Config{
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			name = h.ServerName
			return nil, errSniffed
		},
	}).Handshake()
	return name, rec.Bytes()
}

var errSniffed = errors.New("server name read")

// The Host of a plain HTTP/1 request, and every byte read to find it. Only
// origin-form requests with one Host header qualify (ReadRequest refuses
// two): no proxy requests (absolute form, CONNECT) and no HTTP/2 preface.
// The port is dropped: the proxy dials the port the VM connected to.
func readHost(c net.Conn) (host string, seen []byte) {
	var rec bytes.Buffer
	c.SetReadDeadline(time.Now().Add(sniffTimeout))
	defer c.SetReadDeadline(time.Time{})
	req, err := http.ReadRequest(bufio.NewReader(io.TeeReader(io.LimitReader(c, sniffLimit), &rec)))
	if err != nil || req.URL.Host != "" || req.Method == http.MethodConnect || req.Method == "PRI" {
		return "", rec.Bytes()
	}
	host = req.Host // the Host header; ReadRequest moves it out of Header
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return host, rec.Bytes()
}
