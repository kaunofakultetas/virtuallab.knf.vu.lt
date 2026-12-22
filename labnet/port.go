package labnet

// A port is one interface labnet forwards on: a student VM's tap, read and
// written through an AF_PACKET socket, or labnet-access, read and written
// through its tun file descriptor. Every fd is non-blocking and wrapped in an
// *os.File, so Close wakes a reader blocked in the poller and a closed port
// can never write into a reused fd number.

import (
	"encoding/binary"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type port struct {
	name    string
	ifindex int
	f       *os.File
	rc      syscall.RawConn
	tun     bool          // labnet-access: plain read/write on the tun fd
	peer    atomic.Uint64 // labnet-access: the host's MAC on the link, see setPeer

	rx, tx atomic.Uint64
	// Frames Access sent to this VM: an SSH terminal or web UI in use. The
	// backend stops VMs whose count stops moving (idle stop).
	fromAccess atomic.Uint64
	drops      [nReasons]atomic.Uint64
	bucket     bucket // touched only by this port's reader
	dead       atomic.Bool
	closing    atomic.Bool

	log         portLog
	dnsInflight atomic.Int32
	proxyConns  atomic.Int32
	proxyMu     sync.Mutex
	proxied     map[*proxyConn]struct{} // nil once the port is closed
}

// Registers an open proxied connection; false once the port is closed.
func (p *port) addProxied(pc *proxyConn) bool {
	p.proxyMu.Lock()
	defer p.proxyMu.Unlock()
	if p.closing.Load() {
		return false
	}
	if p.proxied == nil {
		p.proxied = map[*proxyConn]struct{}{}
	}
	p.proxied[pc] = struct{}{}
	return true
}

func (p *port) removeProxied(pc *proxyConn) {
	p.proxyMu.Lock()
	delete(p.proxied, pc)
	p.proxyMu.Unlock()
}

func (p *port) count(r Reason) { p.drops[r].Add(1) }

// Counts a decision (unless it allowed something) and logs it.
func (p *port) note(e LogEntry) {
	if e.Reason != Forward {
		p.count(e.Reason)
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	p.log.add(e)
}

// Counts and logs a dropped frame; f may be nil when nothing parsed.
func (p *port) drop(r Reason, f []byte) { p.note(frameEntry(r, f, time.Now())) }

// The host's MAC on labnet-access. It is learned from every frame the host
// sends there, not read once at creation: systemd-udevd's default
// MACAddressPolicy=persistent replaces a new interface's MAC moments after
// labnet creates it. Only the host's kernel sends on labnet-access.
func (p *port) setPeer(mac []byte) {
	var b [8]byte
	copy(b[:6], mac)
	p.peer.Store(binary.LittleEndian.Uint64(b[:]))
}

func (p *port) peerMAC() (mac [6]byte) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], p.peer.Load())
	copy(mac[:], b[:6])
	return mac
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }

// Opens an AF_PACKET socket on one interface. It is created with protocol
// 0, so it receives nothing until it is bound: a socket created with
// ETH_P_ALL would see every interface's frames until then.
func openPacket(name string, ifindex int) (*port, error) {
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: socket: %w", name, err)
	}
	for _, opt := range []struct {
		name string
		opt  int
	}{
		// Frames this host sends to the guest (ND, MLD) are not ours to forward.
		{"PACKET_IGNORE_OUTGOING", unix.PACKET_IGNORE_OUTGOING},
		{"PACKET_VNET_HDR", unix.PACKET_VNET_HDR},
		// AF_PACKET sees 802.1Q frames already untagged; the tag is in auxdata.
		{"PACKET_AUXDATA", unix.PACKET_AUXDATA},
	} {
		if err := unix.SetsockoptInt(fd, unix.SOL_PACKET, opt.opt, 1); err != nil {
			unix.Close(fd)
			return nil, fmt.Errorf("%s: %s: %w", name, opt.name, err)
		}
	}
	sa := &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ALL), Ifindex: ifindex}
	if err := unix.Bind(fd, sa); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("%s: bind: %w", name, err)
	}
	return newPort(name, ifindex, fd, false)
}

func newPort(name string, ifindex, fd int, tun bool) (*port, error) {
	f := os.NewFile(uintptr(fd), name)
	rc, err := f.SyscallConn()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &port{name: name, ifindex: ifindex, f: f, rc: rc, tun: tun}, nil
}

// Reads one frame with its virtio_net_hdr into buf. n is the frame's real
// length, which is larger than buf when the frame was truncated. vlan
// reports a frame that carried an 802.1Q tag.
func (p *port) recv(buf, oob []byte) (n int, vlan bool, err error) {
	if p.tun {
		n, err = p.f.Read(buf)
		return n, false, err
	}
	var oobn int
	var serr error
	err = p.rc.Read(func(fd uintptr) bool {
		n, oobn, _, _, serr = unix.Recvmsg(int(fd), buf, oob, unix.MSG_TRUNC)
		return serr != unix.EAGAIN
	})
	if err == nil {
		err = serr
	}
	if err != nil {
		return 0, false, err
	}
	return n, auxVLAN(oob[:oobn]), nil
}

// Reports whether PACKET_AUXDATA says the frame carried a VLAN tag
// (struct tpacket_auxdata: status at 0, vlan_tci at 16).
func auxVLAN(oob []byte) bool {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return true // cannot tell: treat as tagged and drop
	}
	for _, m := range msgs {
		if m.Header.Level == unix.SOL_PACKET && m.Header.Type == unix.PACKET_AUXDATA && len(m.Data) >= 20 {
			status := binary.NativeEndian.Uint32(m.Data[0:])
			tci := binary.NativeEndian.Uint16(m.Data[16:])
			return status&unix.TP_STATUS_VLAN_VALID != 0 || tci != 0
		}
	}
	return false
}

// Writes one frame (virtio_net_hdr included) without waiting: a full queue
// on one port is a counted drop and never stalls the goroutine that is
// forwarding for another port.
func (p *port) write(b []byte) {
	var werr error
	err := p.rc.Write(func(fd uintptr) bool {
		_, werr = unix.Write(int(fd), b)
		return true
	})
	if err == nil {
		err = werr
	}
	if err != nil {
		p.count(TxError)
		return
	}
	p.tx.Add(1)
}

// Sends a frame generated by labnet, with an all-zero virtio_net_hdr.
func (p *port) writeReply(frame []byte) {
	b := make([]byte, vnetHdrLen+len(frame))
	copy(b[vnetHdrLen:], frame)
	p.write(b)
}

// Closing wakes the port's reader, which then sees closing and exits. The
// poller's "use of closed file" error is not os.ErrClosed, so the flag, not
// the error value, is what the reader checks.
func (p *port) close() {
	p.proxyMu.Lock()
	p.closing.Store(true)
	for pc := range p.proxied {
		pc.close() // a detached tap keeps no proxied connections
	}
	p.proxyMu.Unlock()
	p.f.Close()
}

// A packets-per-second token bucket with a one-second burst. Only the
// owning port's reader touches it, so it needs no lock.
// ponytail: counts packets, not bytes; add a byte bucket if CPU stays high
// under GSO floods.
type bucket struct {
	rate, tokens float64
	last         time.Time
}

func newBucket(pps int) bucket { return bucket{rate: float64(pps), tokens: float64(pps)} }

func (b *bucket) take(cost int, now time.Time) bool {
	if b.rate == 0 {
		return true
	}
	if !b.last.IsZero() {
		b.tokens = min(b.rate, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	}
	b.last = now
	if b.tokens < float64(cost) {
		return false
	}
	b.tokens -= float64(cost)
	return true
}
