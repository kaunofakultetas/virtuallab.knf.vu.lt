package labnet

// Fixed-offset readers and builders for the few frame types labnet looks at:
// Ethernet, ARP, IPv4, TCP, UDP and ICMP. Readers never trust a length field
// they have not checked against the slice; anything that does not add up is
// reported as not ok and dropped by the caller as malformed.

import (
	"encoding/binary"
)

const (
	ethHdrLen = 14
	etherIPv4 = 0x0800
	etherARP  = 0x0806

	protoICMP = 1
	protoTCP  = 6
	protoUDP  = 17

	tcpFIN = 0x01
	tcpSYN = 0x02
	tcpRST = 0x04
	tcpACK = 0x10

	// The largest frame without GSO: a 1500-byte MTU plus the Ethernet header.
	maxFrame = 1514
)

var (
	// Every gateway answers with this one locally administered MAC. It is
	// also the source of every frame labnet routes or generates.
	gwMAC = [6]byte{0x02, 0x00, 0x0a, 0xc8, 0xff, 0x01}

	// The labnet-access link: labnet's router side and the host's Access
	// address. Slot 255 is reserved for it, so no group can use 10.200.255.0/24.
	routerIP = [4]byte{10, 200, 255, 1}
	accessIP = [4]byte{10, 200, 255, 2}

	broadcastMAC = [6]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	zeroIP       = [4]byte{}
	broadcastIP  = [4]byte{255, 255, 255, 255}
)

func be16(b []byte) uint16 { return binary.BigEndian.Uint16(b) }

type ethHdr struct {
	dst, src [6]byte
	typ      uint16
}

func parseEth(f []byte) (e ethHdr, ok bool) {
	if len(f) < ethHdrLen {
		return e, false
	}
	copy(e.dst[:], f[0:6])
	copy(e.src[:], f[6:12])
	e.typ = be16(f[12:14])
	return e, true
}

type arpPkt struct {
	op       uint16
	sha, tha [6]byte
	spa, tpa [4]byte
}

// Only Ethernet/IPv4 ARP with the standard lengths is accepted.
func parseARP(f []byte) (a arpPkt, ok bool) {
	b := f[ethHdrLen:]
	if len(b) < 28 || be16(b[0:]) != 1 || be16(b[2:]) != etherIPv4 || b[4] != 6 || b[5] != 4 {
		return a, false
	}
	a.op = be16(b[6:])
	if a.op != 1 && a.op != 2 {
		return a, false
	}
	copy(a.sha[:], b[8:14])
	copy(a.spa[:], b[14:18])
	copy(a.tha[:], b[18:24])
	copy(a.tpa[:], b[24:28])
	return a, true
}

type ip4Hdr struct {
	ihl      int // header length in bytes
	proto    uint8
	src, dst [4]byte
	frag     bool   // more-fragments set or a non-zero offset
	l4       []byte // the payload after the IP header
}

// Parses the IPv4 header of an Ethernet frame. Without GSO the total length
// must match the frame, allowing only the Ethernet minimum-size padding. A GSO
// super-frame may carry 0 or its full length there: the kernel rewrites it per
// segment, and some guests (Windows LSO) leave it at 0.
func parseIPv4(f []byte, gso bool) (h ip4Hdr, ok bool) {
	b := f[ethHdrLen:]
	if len(b) < 20 || b[0]>>4 != 4 {
		return h, false
	}
	h.ihl = int(b[0]&0x0f) * 4
	if h.ihl < 20 || len(b) < h.ihl {
		return h, false
	}
	end := len(b)
	switch total := int(be16(b[2:])); {
	case gso && (total == 0 || total == len(b)):
	case total < h.ihl:
		return h, false
	case total == len(b):
	case len(f) <= 60 && total < len(b): // Ethernet padding
		end = total
	default:
		return h, false
	}
	h.proto = b[9]
	h.frag = be16(b[6:])&0x3fff != 0
	copy(h.src[:], b[12:16])
	copy(h.dst[:], b[16:20])
	h.l4 = b[h.ihl:end]
	return h, true
}

// TCP ports and flags; ok only when the whole TCP header is present.
func parseTCP(l4 []byte) (sport, dport uint16, flags uint8, hdrLen int, ok bool) {
	if len(l4) < 20 {
		return
	}
	hdrLen = int(l4[12]>>4) * 4
	if hdrLen < 20 || len(l4) < hdrLen {
		return
	}
	return be16(l4[0:]), be16(l4[2:]), l4[13], hdrLen, true
}

func parseUDP(l4 []byte) (sport, dport uint16, payload []byte, ok bool) {
	if len(l4) < 8 {
		return
	}
	return be16(l4[0:]), be16(l4[2:]), l4[8:], true
}

// Internet checksum over b, added to a running sum.
func csumAdd(sum uint32, b []byte) uint32 {
	for len(b) >= 2 {
		sum += uint32(b[0])<<8 | uint32(b[1])
		b = b[2:]
	}
	if len(b) == 1 {
		sum += uint32(b[0]) << 8
	}
	return sum
}

func csumFold(sum uint32) uint16 {
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}

// Builds a complete Ethernet + IPv4 frame from gwMAC to dstMAC. The IPv4
// header has no options, TTL 64 and a valid checksum.
func buildIPv4(dstMAC [6]byte, src, dst [4]byte, proto uint8, payload []byte) []byte {
	f := make([]byte, ethHdrLen+20+len(payload))
	copy(f[0:6], dstMAC[:])
	copy(f[6:12], gwMAC[:])
	binary.BigEndian.PutUint16(f[12:], etherIPv4)
	ip := f[ethHdrLen:]
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:], uint16(20+len(payload)))
	ip[8] = 64
	ip[9] = proto
	copy(ip[12:16], src[:])
	copy(ip[16:20], dst[:])
	binary.BigEndian.PutUint16(ip[10:], csumFold(csumAdd(0, ip[:20])))
	copy(ip[20:], payload)
	return padFrame(f)
}

// Builds a UDP datagram (header + payload) with a valid checksum.
func buildUDP(src, dst [4]byte, sport, dport uint16, payload []byte) []byte {
	u := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint16(u[0:], sport)
	binary.BigEndian.PutUint16(u[2:], dport)
	binary.BigEndian.PutUint16(u[4:], uint16(len(u)))
	copy(u[8:], payload)
	sum := csumAdd(0, src[:])
	sum = csumAdd(sum, dst[:])
	sum += protoUDP + uint32(len(u))
	c := csumFold(csumAdd(sum, u))
	if c == 0 {
		c = 0xffff
	}
	binary.BigEndian.PutUint16(u[6:], c)
	return u
}

// An ARP reply from gwMAC: "senderIP is at gwMAC", addressed to target.
func arpReply(senderIP [4]byte, targetMAC [6]byte, targetIP [4]byte) []byte {
	f := make([]byte, 60)
	copy(f[0:6], targetMAC[:])
	copy(f[6:12], gwMAC[:])
	binary.BigEndian.PutUint16(f[12:], etherARP)
	a := f[ethHdrLen:]
	binary.BigEndian.PutUint16(a[0:], 1)
	binary.BigEndian.PutUint16(a[2:], etherIPv4)
	a[4], a[5] = 6, 4
	binary.BigEndian.PutUint16(a[6:], 2)
	copy(a[8:14], gwMAC[:])
	copy(a[14:18], senderIP[:])
	copy(a[18:24], targetMAC[:])
	copy(a[24:28], targetIP[:])
	return f
}

// An ICMP echo reply to an echo request already checked by the caller. The
// request's identifier, sequence and data are copied; nothing else is.
func icmpEchoReply(dstMAC [6]byte, h ip4Hdr) []byte {
	p := append([]byte(nil), h.l4...)
	p[0], p[1] = 0, 0
	p[2], p[3] = 0, 0
	binary.BigEndian.PutUint16(p[2:], csumFold(csumAdd(0, p)))
	return buildIPv4(dstMAC, h.dst, h.src, protoICMP, p)
}

// Pads a frame to the 60-byte Ethernet minimum.
func padFrame(f []byte) []byte {
	if len(f) < 60 {
		f = append(f, make([]byte, 60-len(f))...)
	}
	return f
}
