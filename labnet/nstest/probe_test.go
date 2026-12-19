package nstest

// Probes, all standard-library sockets opened inside a VM's namespace, plus
// raw-frame send and capture for the rows a normal socket cannot express
// (MAC spoofing, ARP poisoning, other ethertypes, floods).

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// A TCP listener in vm's namespace that echoes what it reads.
func listenTCP(vm *VM, port int) (net.Listener, error) {
	var ln net.Listener
	err := vm.Do(func() (err error) {
		ln, err = net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%d", port))
		return err
	})
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return ln, nil
}

func dialTCP(from *VM, to net.IP, port int, localPort int, timeout time.Duration) (net.Conn, error) {
	var c net.Conn
	err := from.Do(func() (err error) {
		d := net.Dialer{Timeout: timeout}
		if localPort != 0 {
			d.LocalAddr = &net.TCPAddr{Port: localPort}
		}
		c, err = d.Dial("tcp4", net.JoinHostPort(to.String(), fmt.Sprint(port)))
		return err
	})
	return c, err
}

func echo(c net.Conn, msg []byte, timeout time.Duration) error {
	c.SetDeadline(time.Now().Add(timeout))
	if _, err := c.Write(msg); err != nil {
		return err
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		return err
	}
	if !bytes.Equal(got, msg) {
		return errors.New("echo mismatch")
	}
	return nil
}

// TCP from one VM to another: connect and echo a few bytes.
func tcpProbe(from, to *VM, toIP net.IP, port, localPort int) func(time.Duration) error {
	return func(timeout time.Duration) error {
		ln, err := listenTCP(to, port)
		if err != nil {
			return fmt.Errorf("listen: %w", err)
		}
		defer ln.Close()
		c, err := dialTCP(from, toIP, port, localPort, timeout)
		if err != nil {
			return err
		}
		defer c.Close()
		return echo(c, []byte("labnet"), timeout)
	}
}

// UDP from one VM to another: the receiver answers the datagram.
func udpProbe(from, to *VM, port int) func(time.Duration) error {
	return func(timeout time.Duration) error {
		var srv *net.UDPConn
		if err := to.Do(func() (err error) {
			srv, err = net.ListenUDP("udp4", &net.UDPAddr{Port: port})
			return err
		}); err != nil {
			return err
		}
		defer srv.Close()
		go func() {
			b := make([]byte, 64)
			srv.SetReadDeadline(time.Now().Add(timeout))
			n, peer, err := srv.ReadFromUDP(b)
			if err == nil {
				srv.WriteToUDP(b[:n], peer)
			}
		}()
		var c *net.UDPConn
		if err := from.Do(func() (err error) {
			c, err = net.DialUDP("udp4", nil, &net.UDPAddr{IP: to.IP, Port: port})
			return err
		}); err != nil {
			return err
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(timeout))
		if _, err := c.Write([]byte("labnet")); err != nil {
			return err
		}
		b := make([]byte, 64)
		n, err := c.Read(b)
		if err != nil {
			return err
		}
		if string(b[:n]) != "labnet" {
			return errors.New("udp echo mismatch")
		}
		return nil
	}
}

// ICMP echo from a VM's namespace, optionally from a chosen source address.
func pingProbe(from *VM, dst net.IP, src net.IP) func(time.Duration) error {
	return func(timeout time.Duration) error {
		var c net.PacketConn
		laddr := "0.0.0.0"
		if src != nil {
			laddr = src.String()
		}
		if err := from.Do(func() (err error) {
			c, err = net.ListenPacket("ip4:icmp", laddr)
			return err
		}); err != nil {
			return err
		}
		defer c.Close()
		const id = 0x4c4e
		msg := make([]byte, 16)
		msg[0] = 8
		binary.BigEndian.PutUint16(msg[4:], id)
		binary.BigEndian.PutUint16(msg[6:], 1)
		copy(msg[8:], "labnet!!")
		binary.BigEndian.PutUint16(msg[2:], checksum(msg))
		c.SetDeadline(time.Now().Add(timeout))
		if _, err := c.WriteTo(msg, &net.IPAddr{IP: dst}); err != nil {
			return err
		}
		b := make([]byte, 1500)
		for {
			n, peer, err := c.ReadFrom(b)
			if err != nil {
				return err
			}
			if n >= 8 && b[0] == 0 && binary.BigEndian.Uint16(b[4:]) == id && peer.(*net.IPAddr).IP.Equal(dst) {
				return nil
			}
		}
	}
}

func checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		sum += uint32(b[len(b)-1]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

// An AF_PACKET socket on eth0 inside a VM, for raw frames in and out.
func rawSocket(vm *VM) (*os.File, error) {
	var f *os.File
	err := vm.Do(func() error {
		ifi, err := net.InterfaceByName("eth0")
		if err != nil {
			return err
		}
		fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, int(htons(unix.ETH_P_ALL)))
		if err != nil {
			return err
		}
		if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ALL), Ifindex: ifi.Index}); err != nil {
			unix.Close(fd)
			return err
		}
		tv := unix.Timeval{Usec: 50_000}
		unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)
		f = os.NewFile(uintptr(fd), "raw")
		return nil
	})
	return f, err
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }

func sendRaw(vm *VM, frames ...[]byte) error {
	f, err := rawSocket(vm)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, fr := range frames {
		if _, err := f.Write(fr); err != nil {
			return err
		}
	}
	return nil
}

// Captures frames arriving at a VM's eth0 for d and reports whether any
// frame matched.
func captureRaw(vm *VM, d time.Duration, match func([]byte) bool) (bool, error) {
	f, err := rawSocket(vm)
	if err != nil {
		return false, err
	}
	defer f.Close()
	b := make([]byte, 65536)
	for deadline := time.Now().Add(d); time.Now().Before(deadline); {
		n, from, err := unix.Recvfrom(int(f.Fd()), b, 0)
		if err != nil {
			continue // receive timeout
		}
		if ll, ok := from.(*unix.SockaddrLinklayer); ok && ll.Pkttype == unix.PACKET_OUTGOING {
			continue
		}
		if match(b[:n]) {
			return true, nil
		}
	}
	return false, nil
}

// Sends frames from a VM and reports whether a matching frame came back
// within d. The capture starts first, so a fast reply is never missed.
func sendAndWatch(vm *VM, d time.Duration, match func([]byte) bool, frames ...[]byte) (bool, error) {
	type result struct {
		ok  bool
		err error
	}
	done := make(chan result, 1)
	ready := make(chan struct{})
	go func() {
		f, err := rawSocket(vm)
		if err != nil {
			close(ready)
			done <- result{false, err}
			return
		}
		defer f.Close()
		close(ready)
		b := make([]byte, 65536)
		for deadline := time.Now().Add(d); time.Now().Before(deadline); {
			n, from, err := unix.Recvfrom(int(f.Fd()), b, 0)
			if err != nil {
				continue
			}
			if ll, ok := from.(*unix.SockaddrLinklayer); ok && ll.Pkttype == unix.PACKET_OUTGOING {
				continue
			}
			if match(b[:n]) {
				done <- result{true, nil}
				return
			}
		}
		done <- result{false, nil}
	}()
	<-ready
	if err := sendRaw(vm, frames...); err != nil {
		return false, err
	}
	r := <-done
	return r.ok, r.err
}

// A probe that sends raw frames and fails if nothing matching comes back.
func rawProbe(vm *VM, match func([]byte) bool, frames ...[]byte) func(time.Duration) error {
	return func(timeout time.Duration) error {
		ok, err := sendAndWatch(vm, timeout, match, frames...)
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("no answer")
		}
		return nil
	}
}

// Frame matchers.
func isARPReplyFrom(ip net.IP) func([]byte) bool {
	return func(f []byte) bool {
		return len(f) >= 42 && binary.BigEndian.Uint16(f[12:]) == 0x0806 &&
			binary.BigEndian.Uint16(f[20:]) == 2 && net.IP(f[28:32]).Equal(ip)
	}
}

func isIPv4From(ip net.IP) func([]byte) bool {
	return func(f []byte) bool {
		return len(f) >= 34 && binary.BigEndian.Uint16(f[12:]) == 0x0800 && net.IP(f[26:30]).Equal(ip)
	}
}
