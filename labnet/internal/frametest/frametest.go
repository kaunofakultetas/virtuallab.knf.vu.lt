// Package frametest builds frames for labnet's tests. It is deliberately
// independent of labnet's own builders, so a test never checks labnet
// against itself.
package frametest

import (
	"encoding/binary"
	"net"
	"net/netip"
)

const (
	EtherIPv4 = 0x0800
	EtherARP  = 0x0806
	EtherIPv6 = 0x86dd
	EtherVLAN = 0x8100

	ProtoICMP = 1
	ProtoTCP  = 6
	ProtoUDP  = 17

	FIN = 0x01
	SYN = 0x02
	RST = 0x04
	PSH = 0x08
	ACK = 0x10
)

var Broadcast = [6]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}

func MAC(s string) [6]byte {
	hw, err := net.ParseMAC(s)
	if err != nil || len(hw) != 6 {
		panic("frametest: bad MAC " + s)
	}
	return [6]byte(hw)
}

func IP(s string) [4]byte { return netip.MustParseAddr(s).As4() }

func Eth(dst, src [6]byte, etherType uint16, payload []byte) []byte {
	f := make([]byte, 14, 14+len(payload))
	copy(f[0:], dst[:])
	copy(f[6:], src[:])
	binary.BigEndian.PutUint16(f[12:], etherType)
	f = append(f, payload...)
	for len(f) < 60 {
		f = append(f, 0)
	}
	return f
}

// An IPv4 packet with no options, TTL 64 and a valid header checksum.
func IPv4(src, dst [4]byte, proto uint8, payload []byte) []byte {
	return IPv4Opts(src, dst, proto, nil, 0, payload)
}

// IPv4 with extra options bytes (a multiple of 4) and the fragment field.
func IPv4Opts(src, dst [4]byte, proto uint8, options []byte, fragField uint16, payload []byte) []byte {
	hl := 20 + len(options)
	p := make([]byte, hl+len(payload))
	p[0] = 0x40 | byte(hl/4)
	binary.BigEndian.PutUint16(p[2:], uint16(len(p)))
	binary.BigEndian.PutUint16(p[6:], fragField)
	p[8] = 64
	p[9] = proto
	copy(p[12:], src[:])
	copy(p[16:], dst[:])
	copy(p[20:], options)
	binary.BigEndian.PutUint16(p[10:], Checksum(p[:hl]))
	copy(p[hl:], payload)
	return p
}

// A TCP segment with a 20-byte header; the checksum is left zero.
func TCP(sport, dport uint16, flags uint8, payload []byte) []byte {
	t := make([]byte, 20+len(payload))
	binary.BigEndian.PutUint16(t[0:], sport)
	binary.BigEndian.PutUint16(t[2:], dport)
	t[12] = 5 << 4
	t[13] = flags
	binary.BigEndian.PutUint16(t[14:], 65535)
	copy(t[20:], payload)
	return t
}

// A UDP datagram; the checksum is left zero (allowed for IPv4).
func UDP(sport, dport uint16, payload []byte) []byte {
	u := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint16(u[0:], sport)
	binary.BigEndian.PutUint16(u[2:], dport)
	binary.BigEndian.PutUint16(u[4:], uint16(len(u)))
	copy(u[8:], payload)
	return u
}

// An ICMP echo request (typ 8) or reply (typ 0) with a valid checksum.
func ICMPEcho(typ uint8, id, seq uint16, data []byte) []byte {
	m := make([]byte, 8+len(data))
	m[0] = typ
	binary.BigEndian.PutUint16(m[4:], id)
	binary.BigEndian.PutUint16(m[6:], seq)
	copy(m[8:], data)
	binary.BigEndian.PutUint16(m[2:], Checksum(m))
	return m
}

func ARP(op uint16, sha [6]byte, spa [4]byte, tha [6]byte, tpa [4]byte) []byte {
	a := make([]byte, 28)
	binary.BigEndian.PutUint16(a[0:], 1)
	binary.BigEndian.PutUint16(a[2:], EtherIPv4)
	a[4], a[5] = 6, 4
	binary.BigEndian.PutUint16(a[6:], op)
	copy(a[8:], sha[:])
	copy(a[14:], spa[:])
	copy(a[18:], tha[:])
	copy(a[24:], tpa[:])
	return a
}

// A virtio_net_hdr in host (little-endian) byte order.
func VnetHdr(flags, gsoType uint8, hdrLen, gsoSize, csumStart, csumOffset uint16) []byte {
	h := make([]byte, 10)
	h[0], h[1] = flags, gsoType
	binary.LittleEndian.PutUint16(h[2:], hdrLen)
	binary.LittleEndian.PutUint16(h[4:], gsoSize)
	binary.LittleEndian.PutUint16(h[6:], csumStart)
	binary.LittleEndian.PutUint16(h[8:], csumOffset)
	return h
}

// A DHCP client message (BOOTREQUEST) with the given options appended
// as {code, value} pairs, terminated by END.
func DHCP(msgType uint8, chaddr [6]byte, ciaddr, giaddr [4]byte, opts ...[]byte) []byte {
	b := make([]byte, 240)
	b[0], b[1], b[2] = 1, 1, 6
	copy(b[4:], []byte{0xde, 0xad, 0xbe, 0xef})
	copy(b[12:], ciaddr[:])
	copy(b[24:], giaddr[:])
	copy(b[28:], chaddr[:])
	copy(b[236:], []byte{99, 130, 83, 99})
	b = append(b, 53, 1, msgType)
	for _, o := range opts {
		b = append(b, o...)
	}
	return append(b, 255)
}

func Checksum(b []byte) uint16 {
	var sum uint32
	for len(b) >= 2 {
		sum += uint32(b[0])<<8 | uint32(b[1])
		b = b[2:]
	}
	if len(b) == 1 {
		sum += uint32(b[0]) << 8
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}
