package labnet

// labnet's DHCP server. There is no pool: every VM has one fixed address in
// the policy, and the lease is chosen by the port the request arrived on,
// never by anything in the packet. Requests that try to speak for another
// client, or that come through a relay, are ignored.

import "encoding/binary"

const (
	dhcpDiscover = 1
	dhcpOffer    = 2
	dhcpRequest  = 3
	dhcpAck      = 5
	dhcpNak      = 6
	dhcpInform   = 8

	optPad         = 0
	optSubnetMask  = 1
	optRouter      = 3
	optDNS         = 6
	optMTU         = 26
	optRequestedIP = 50
	optLeaseTime   = 51
	optMsgType     = 53
	optServerID    = 54
	optRelayAgent  = 82
	optEnd         = 255

	leaseSeconds = 12 * 60 * 60 // as dnsmasq had it
	bootpMinLen  = 300
)

var dhcpMagic = [4]byte{99, 130, 83, 99}

type dhcpReq struct {
	msgType            uint8
	xid                [4]byte
	flags              uint16
	ciaddr, requested  [4]byte
	serverID           [4]byte
	hasServerID, relay bool
}

// Parses a BOOTREQUEST. ok is false for anything that is not a well-formed
// request from an Ethernet client with no relay agent in the path.
func parseDHCP(b []byte) (r dhcpReq, chaddr [6]byte, ok bool) {
	if len(b) < 240 || b[0] != 1 || b[1] != 1 || b[2] != 6 || [4]byte(b[236:240]) != dhcpMagic {
		return r, chaddr, false
	}
	if [4]byte(b[24:28]) != zeroIP { // giaddr: labnet is never behind a relay
		return r, chaddr, false
	}
	copy(r.xid[:], b[4:8])
	r.flags = be16(b[10:])
	copy(r.ciaddr[:], b[12:16])
	copy(chaddr[:], b[28:34])
	opts := b[240:]
	for len(opts) > 0 {
		code := opts[0]
		if code == optEnd {
			break
		}
		if code == optPad {
			opts = opts[1:]
			continue
		}
		if len(opts) < 2 || len(opts) < 2+int(opts[1]) {
			return r, chaddr, false
		}
		val := opts[2 : 2+int(opts[1])]
		switch code {
		case optMsgType:
			if len(val) != 1 {
				return r, chaddr, false
			}
			r.msgType = val[0]
		case optRequestedIP:
			if len(val) != 4 {
				return r, chaddr, false
			}
			copy(r.requested[:], val)
		case optServerID:
			if len(val) != 4 {
				return r, chaddr, false
			}
			copy(r.serverID[:], val)
			r.hasServerID = true
		case optRelayAgent:
			r.relay = true
		}
		opts = opts[2+int(opts[1]):]
	}
	return r, chaddr, r.msgType != 0 && !r.relay
}

// Returns the complete Ethernet frame answering a DHCP request from vm, or
// nil if the request is ignored.
func dhcpReply(vm *VM, payload []byte) []byte {
	req, chaddr, ok := parseDHCP(payload)
	if !ok || chaddr != vm.MAC {
		return nil
	}
	gw := vm.Group.Gateway
	var msgType uint8
	switch req.msgType {
	case dhcpDiscover:
		msgType = dhcpOffer
	case dhcpRequest:
		if req.hasServerID && req.serverID != gw {
			return nil // the client chose another server's offer
		}
		want := req.requested
		if want == zeroIP {
			want = req.ciaddr
		}
		msgType = dhcpAck
		if want != vm.IP {
			msgType = dhcpNak
		}
	case dhcpInform:
		if req.ciaddr != vm.IP {
			return nil
		}
		msgType = dhcpAck
	default:
		return nil // release, decline: nothing to do without a pool
	}

	b := make([]byte, 240, bootpMinLen)
	b[0], b[1], b[2] = 2, 1, 6
	copy(b[4:8], req.xid[:])
	binary.BigEndian.PutUint16(b[10:], req.flags)
	if req.msgType == dhcpInform {
		copy(b[12:16], req.ciaddr[:])
	} else if msgType != dhcpNak {
		copy(b[16:20], vm.IP[:])
	}
	copy(b[28:34], vm.MAC[:])
	copy(b[236:240], dhcpMagic[:])
	b = append(b, optMsgType, 1, msgType, optServerID, 4)
	b = append(b, gw[:]...)
	if msgType != dhcpNak {
		if req.msgType != dhcpInform {
			b = append(b, optLeaseTime, 4)
			b = binary.BigEndian.AppendUint32(b, leaseSeconds)
		}
		b = append(b, optSubnetMask, 4, 255, 255, 255, 0, optRouter, 4)
		b = append(b, gw[:]...)
		b = append(b, optDNS, 4)
		b = append(b, gw[:]...)
		b = append(b, optMTU, 2)
		b = binary.BigEndian.AppendUint16(b, 1500)
	}
	b = append(b, optEnd)
	if len(b) < bootpMinLen {
		b = append(b, make([]byte, bootpMinLen-len(b))...)
	}

	// RFC 2131 4.1: a NAK is broadcast; otherwise unicast to ciaddr if the
	// client has one, broadcast if it asked for it, else to the new address.
	dst := vm.IP
	switch {
	case msgType == dhcpNak:
		dst = broadcastIP
	case req.ciaddr != zeroIP:
		dst = req.ciaddr
	case req.flags&0x8000 != 0:
		dst = broadcastIP
	}
	return buildIPv4(vm.MAC, gw, dst, protoUDP, buildUDP(gw, dst, 67, 68, b))
}
