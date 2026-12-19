package labnet

import (
	"encoding/binary"
	"testing"

	ft "virtuallab.knf.vu.lt/labnet/internal/frametest"
)

// The parts of a DHCP reply frame a client relies on.
type dhcpOut struct {
	ethDst          [6]byte
	ipSrc, ipDst    [4]byte
	yiaddr, ciaddr  [4]byte
	msgType         uint8
	opts            map[uint8][]byte
	udpChecksumGood bool
}

func readReply(t *testing.T, f []byte) dhcpOut {
	t.Helper()
	var o dhcpOut
	copy(o.ethDst[:], f[0:6])
	ip := f[14:]
	if ft.Checksum(ip[:20]) != 0 {
		t.Fatal("bad IPv4 header checksum")
	}
	copy(o.ipSrc[:], ip[12:16])
	copy(o.ipDst[:], ip[16:20])
	total := int(binary.BigEndian.Uint16(ip[2:]))
	udp := ip[20:total]
	if binary.BigEndian.Uint16(udp[0:]) != 67 || binary.BigEndian.Uint16(udp[2:]) != 68 {
		t.Fatalf("ports %d -> %d", binary.BigEndian.Uint16(udp[0:]), binary.BigEndian.Uint16(udp[2:]))
	}
	pseudo := append(append(append([]byte{}, o.ipSrc[:]...), o.ipDst[:]...), 0, protoUDP, byte(len(udp)>>8), byte(len(udp)))
	o.udpChecksumGood = ft.Checksum(append(pseudo, udp...)) == 0
	b := udp[8:]
	if b[0] != 2 || len(b) < bootpMinLen {
		t.Fatalf("op %d, length %d", b[0], len(b))
	}
	copy(o.ciaddr[:], b[12:16])
	copy(o.yiaddr[:], b[16:20])
	o.opts = map[uint8][]byte{}
	for opts := b[240:]; len(opts) > 0 && opts[0] != optEnd; {
		o.opts[opts[0]] = opts[2 : 2+opts[1]]
		opts = opts[2+opts[1]:]
	}
	o.msgType = o.opts[optMsgType][0]
	return o
}

func requested(ip [4]byte) []byte { return append([]byte{optRequestedIP, 4}, ip[:]...) }
func serverID(ip [4]byte) []byte  { return append([]byte{optServerID, 4}, ip[:]...) }
func vmA(t *testing.T) *VM        { return fixturePolicy(t).ByTap["lnt-a"] }
func be32(b []byte) uint32        { return binary.BigEndian.Uint32(b) }
func ip4(b []byte) (ip [4]byte)   { copy(ip[:], b); return ip }

func TestDHCPOffer(t *testing.T) {
	o := readReply(t, dhcpReply(vmA(t), ft.DHCP(dhcpDiscover, macA, zeroIP, zeroIP)))
	switch {
	case o.msgType != dhcpOffer:
		t.Fatalf("type %d", o.msgType)
	case o.ethDst != macA || o.ipSrc != gw5 || o.ipDst != ipA || o.yiaddr != ipA:
		t.Fatalf("addresses %+v", o)
	case !o.udpChecksumGood:
		t.Fatal("bad UDP checksum")
	case ip4(o.opts[optRouter]) != gw5 || ip4(o.opts[optDNS]) != gw5 || ip4(o.opts[optServerID]) != gw5:
		t.Fatalf("options %v", o.opts)
	case ip4(o.opts[optSubnetMask]) != [4]byte{255, 255, 255, 0} || be32(o.opts[optLeaseTime]) != leaseSeconds:
		t.Fatalf("options %v", o.opts)
	case binary.BigEndian.Uint16(o.opts[optMTU]) != 1500:
		t.Fatalf("mtu %v", o.opts[optMTU])
	}
}

func TestDHCPRequestAck(t *testing.T) {
	o := readReply(t, dhcpReply(vmA(t), ft.DHCP(dhcpRequest, macA, zeroIP, zeroIP, requested(ipA), serverID(gw5))))
	if o.msgType != dhcpAck || o.yiaddr != ipA {
		t.Fatalf("got type %d yiaddr %v", o.msgType, o.yiaddr)
	}
}

func TestDHCPRenewUnicast(t *testing.T) {
	o := readReply(t, dhcpReply(vmA(t), ft.DHCP(dhcpRequest, macA, ipA, zeroIP)))
	if o.msgType != dhcpAck || o.ipDst != ipA {
		t.Fatalf("got type %d to %v", o.msgType, o.ipDst)
	}
}

func TestDHCPRequestOtherAddressNak(t *testing.T) {
	o := readReply(t, dhcpReply(vmA(t), ft.DHCP(dhcpRequest, macA, zeroIP, zeroIP, requested(ipB))))
	if o.msgType != dhcpNak || o.ipDst != broadcastIP || o.yiaddr != zeroIP {
		t.Fatalf("got type %d to %v yiaddr %v", o.msgType, o.ipDst, o.yiaddr)
	}
	if _, ok := o.opts[optRouter]; ok {
		t.Fatal("a NAK carries configuration")
	}
}

func TestDHCPInform(t *testing.T) {
	o := readReply(t, dhcpReply(vmA(t), ft.DHCP(dhcpInform, macA, ipA, zeroIP)))
	if o.msgType != dhcpAck || o.yiaddr != zeroIP || o.ciaddr != ipA {
		t.Fatalf("got %+v", o)
	}
	if _, ok := o.opts[optLeaseTime]; ok {
		t.Fatal("an INFORM reply carries a lease time")
	}
}

func TestDHCPIgnored(t *testing.T) {
	for name, payload := range map[string][]byte{
		"other server chosen": ft.DHCP(dhcpRequest, macA, zeroIP, zeroIP, requested(ipA), serverID(ft.IP("10.0.0.9"))),
		"chaddr of another":   ft.DHCP(dhcpDiscover, macB, zeroIP, zeroIP),
		"relayed":             ft.DHCP(dhcpDiscover, macA, zeroIP, ft.IP("10.0.0.1")),
		"relay agent option":  ft.DHCP(dhcpDiscover, macA, zeroIP, zeroIP, []byte{optRelayAgent, 2, 1, 0}),
		"release":             ft.DHCP(7, macA, ipA, zeroIP),
		"inform from other":   ft.DHCP(dhcpInform, macA, ipB, zeroIP),
		"truncated option":    ft.DHCP(dhcpDiscover, macA, zeroIP, zeroIP, []byte{optRequestedIP, 40, 1}),
		"bad requested ip":    ft.DHCP(dhcpDiscover, macA, zeroIP, zeroIP, []byte{optRequestedIP, 3, 1, 2, 3}),
		"short":               make([]byte, 100),
		"no message type":     ft.DHCP(0, macA, zeroIP, zeroIP),
	} {
		t.Run(name, func(t *testing.T) {
			if r := dhcpReply(vmA(t), payload); r != nil {
				t.Fatalf("got a %d-byte reply", len(r))
			}
		})
	}
}
