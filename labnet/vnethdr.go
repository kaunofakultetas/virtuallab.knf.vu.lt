package labnet

// The 10-byte virtio_net_hdr that travels with every frame on a tap and on
// labnet-access. It is never copied from one port to another: a guest chooses
// its fields, and a kernel that segments or checksums with bad values is a
// known crash path (CVE-2024-43897). labnet checks each field against its own
// parse of the frame and writes a header it built itself.

import "encoding/binary"

const (
	vnetHdrLen    = 10
	vnetNeedsCsum = 0x01

	gsoNone  = 0
	gsoTCPv4 = 1
	gsoECN   = 0x80

	// The smallest TCP segment size labnet passes on. Below it, one frame
	// would fan out into hundreds of segments in the receiving kernel.
	minGSOSize = 536
)

type vnetHdr struct {
	flags, gsoType                         uint8
	hdrLen, gsoSize, csumStart, csumOffset uint16
}

// ponytail: virtio_net_hdr fields are little-endian on the little-endian
// hosts labnet runs on (amd64); a big-endian host would need virtio16 rules.
func parseVnet(b []byte) vnetHdr {
	return vnetHdr{
		flags:      b[0],
		gsoType:    b[1],
		hdrLen:     binary.LittleEndian.Uint16(b[2:]),
		gsoSize:    binary.LittleEndian.Uint16(b[4:]),
		csumStart:  binary.LittleEndian.Uint16(b[6:]),
		csumOffset: binary.LittleEndian.Uint16(b[8:]),
	}
}

func (v vnetHdr) put(b []byte) {
	b[0], b[1] = v.flags, v.gsoType
	binary.LittleEndian.PutUint16(b[2:], v.hdrLen)
	binary.LittleEndian.PutUint16(b[4:], v.gsoSize)
	binary.LittleEndian.PutUint16(b[6:], v.csumStart)
	binary.LittleEndian.PutUint16(b[8:], v.csumOffset)
}

func (v vnetHdr) gso() uint8 { return v.gsoType &^ gsoECN }

// Checks an incoming header against the frame and returns the header to
// write with it, plus the number of segments the frame becomes. h is nil for
// a frame that is not IPv4 (ARP), which may carry no offload at all.
func rebuildVnet(in vnetHdr, f []byte, h *ip4Hdr) (out vnetHdr, segs int, ok bool) {
	gso := in.gso()
	csum := in.flags&vnetNeedsCsum != 0
	if gso != gsoNone && gso != gsoTCPv4 {
		return out, 0, false // UDP fragmentation offload, IPv6, USO: never
	}
	if h == nil {
		return out, 1, gso == gsoNone && !csum && len(f) <= maxFrame
	}
	if csum {
		start := uint16(ethHdrLen + h.ihl)
		if h.frag || in.csumStart != start {
			return out, 0, false
		}
		switch {
		case h.proto == protoTCP && in.csumOffset == 16 && len(h.l4) >= 18:
		case h.proto == protoUDP && in.csumOffset == 6 && len(h.l4) >= 8:
		default:
			return out, 0, false
		}
		out.flags = vnetNeedsCsum
		out.csumStart, out.csumOffset = start, in.csumOffset
	}
	if gso == gsoNone {
		return out, 1, len(f) <= maxFrame
	}
	// TCP segmentation: needs a whole TCP header, a checksum to fill in
	// per segment, and a sane segment size.
	_, _, _, tcpLen, tcpOK := parseTCP(h.l4)
	if !tcpOK || h.proto != protoTCP || h.frag || !csum || in.gsoSize < minGSOSize || len(f) > 0xffff+ethHdrLen {
		return out, 0, false
	}
	hdrLen := ethHdrLen + h.ihl + tcpLen
	if len(f) <= hdrLen {
		return out, 0, false
	}
	out.gsoType = in.gsoType & (gsoTCPv4 | gsoECN)
	out.hdrLen = uint16(hdrLen)
	out.gsoSize = in.gsoSize
	segs = (len(f) - hdrLen + int(in.gsoSize) - 1) / int(in.gsoSize)
	return out, segs, true
}
