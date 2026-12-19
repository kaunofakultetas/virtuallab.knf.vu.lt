// Stage 0 spike: a dumb two-port wire between two VM taps over AF_PACKET.
//
// It answers one question from the labnet proposal: how fast can userspace
// forward frames between two Incus p2p taps? No policy, no parsing. Throwaway.
//
//	spike -a lnt-a -b lnt-b [-vnethdr]
//
// With -vnethdr both sockets carry the 10-byte virtio-net header, so GSO
// frames and unfinished checksums pass through untouched. Without it, guests
// must run `ethtool -K eth0 tx off` or frames larger than the MTU fail to
// send with EMSGSIZE.
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	packetVnetHdr        = 15 // PACKET_VNET_HDR
	packetIgnoreOutgoing = 23 // PACKET_IGNORE_OUTGOING, Linux 4.20+
	vnetHdrLen           = 10
	maxFrame             = 1514
)

type counters struct {
	frames, bytes, oversize, truncated atomic.Uint64
	errs                               sync.Map // syscall.Errno -> *atomic.Uint64
}

func (c *counters) fail(err error) {
	e, _ := err.(syscall.Errno)
	v, _ := c.errs.LoadOrStore(e, new(atomic.Uint64))
	v.(*atomic.Uint64).Add(1)
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }

// Opens a packet socket bound to one interface. Ignoring outgoing frames keeps
// the host kernel's own traffic towards the guest (IPv6 ND, MLD) out of the
// wire; the kernel never hands a socket its own writes, so there is no loop.
func open(name string, vnet bool) int {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		log.Fatal(err)
	}
	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_RAW, int(htons(syscall.ETH_P_ALL)))
	if err != nil {
		log.Fatal(err)
	}
	if err := syscall.SetsockoptInt(fd, syscall.SOL_PACKET, packetIgnoreOutgoing, 1); err != nil {
		log.Fatalf("%s: PACKET_IGNORE_OUTGOING: %v", name, err)
	}
	if vnet {
		if err := syscall.SetsockoptInt(fd, syscall.SOL_PACKET, packetVnetHdr, 1); err != nil {
			log.Fatalf("%s: PACKET_VNET_HDR: %v", name, err)
		}
	}
	sa := &syscall.SockaddrLinklayer{Protocol: htons(syscall.ETH_P_ALL), Ifindex: ifi.Index}
	if err := syscall.Bind(fd, sa); err != nil {
		log.Fatal(err)
	}
	return fd
}

// Copies every frame from src to dst. A 64 KB GSO frame plus its header does
// not fit in 64 KiB, hence 128 KiB; MSG_TRUNC reports the real length so a
// truncated frame is counted and dropped instead of corrupting the stream.
func pump(src, dst int, hdr int, c *counters) {
	buf := make([]byte, 128<<10)
	for {
		n, _, err := syscall.Recvfrom(src, buf, syscall.MSG_TRUNC)
		if err == syscall.EINTR {
			continue
		}
		// A guest reboot takes its tap link-down for a few seconds; wait it out.
		if err == syscall.ENETDOWN {
			c.fail(err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if err != nil {
			log.Fatalf("read: %v (tap deleted? restart the spike after recreating the VM)", err)
		}
		if n > len(buf) {
			c.truncated.Add(1)
			continue
		}
		if n-hdr > maxFrame {
			c.oversize.Add(1)
		}
		if _, err := syscall.Write(dst, buf[:n]); err != nil {
			c.fail(err)
			continue
		}
		c.frames.Add(1)
		c.bytes.Add(uint64(n - hdr))
	}
}

func report(name string, c *counters, lastBytes *uint64, secs float64) {
	b := c.bytes.Load()
	line := fmt.Sprintf("%s frames=%d bytes=%d %.2f Gbit/s oversize=%d truncated=%d",
		name, c.frames.Load(), b, float64(b-*lastBytes)*8/secs/1e9, c.oversize.Load(), c.truncated.Load())
	c.errs.Range(func(k, v any) bool {
		line += fmt.Sprintf(" %v=%d", k, v.(*atomic.Uint64).Load())
		return true
	})
	*lastBytes = b
	log.Print(line)
}

func main() {
	a := flag.String("a", "", "first tap")
	b := flag.String("b", "", "second tap")
	vnet := flag.Bool("vnethdr", false, "pass the virtio-net header through (keeps GSO)")
	flag.Parse()
	if *a == "" || *b == "" {
		flag.Usage()
		os.Exit(2)
	}

	hdr := 0
	if *vnet {
		hdr = vnetHdrLen
	}
	fa, fb := open(*a, *vnet), open(*b, *vnet)
	var ab, ba counters
	go pump(fa, fb, hdr, &ab)
	go pump(fb, fa, hdr, &ba)

	const every = 5 * time.Second
	tick := time.NewTicker(every)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	var lastAB, lastBA uint64
	for {
		select {
		case <-tick.C:
			report(*a+"->"+*b, &ab, &lastAB, every.Seconds())
			report(*b+"->"+*a, &ba, &lastBA, every.Seconds())
		case <-sig:
			report(*a+"->"+*b, &ab, &lastAB, every.Seconds())
			report(*b+"->"+*a, &ba, &lastBA, every.Seconds())
			return
		}
	}
}
