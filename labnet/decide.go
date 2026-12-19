package labnet

// The one decision function every frame goes through. It is pure: it reads
// the policy and the frame and returns what to do, and the port layer does
// it. Everything not explicitly allowed below is dropped with a reason.
//
// Two kinds of traffic leave a VM:
//   - switched: within its own group, by destination MAC, only when the
//     profile allows same-group traffic;
//   - routed: addressed to the gateway MAC, for the gateway itself, for
//     Access, or (from stage 2) for peers and the egress proxy.
// Routed traffic always needs the VM's exact address. Only switched traffic
// may use another address in the group's /24, and only when the profile
// allows spoofing, so ARP and MITM exercises stay inside the group.

import "net/netip"

const accessName = "labnet-access"

// Addresses no lab traffic may reach off the lab, the V1 Gateway's
// non_routable set: private, loopback, link-local, CGNAT, multicast and
// reserved. The management network and campus fall inside it.
var blockedRanges = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func blocked(ip [4]byte) bool {
	a := netip.AddrFrom4(ip)
	for _, r := range blockedRanges {
		if r.Contains(a) {
			return true
		}
	}
	return false
}

type Reason uint8

const (
	Forward Reason = iota
	NoPolicy
	UnknownPort
	Malformed
	Truncated
	NotIPv4
	VLANTagged
	BadVnetHdr
	SpoofMAC
	SpoofIP
	SpoofARP
	Fragment
	IPOptions
	DHCPIgnored
	DHCPServerDenied
	SameGroupDenied
	UnknownDst
	GatewayDenied
	CrossGroupDenied
	LabEgressDenied
	AccessDenied
	QUICDenied
	ExternalDNSDenied
	ProxyBypassDenied
	DomainDenied
	NoServerName
	PrivateAddress
	UpstreamFailed
	DNSDenied
	OverLimit
	RateLimited
	TxError
	Internal
	nReasons
)

// Stable names: they become counter labels and appear in the admin UI. The
// ones that existed on the Gateway keep their old names.
var reasonNames = [nReasons]string{
	Forward:           "forward",
	NoPolicy:          "no-policy",
	UnknownPort:       "unknown-port",
	Malformed:         "malformed",
	Truncated:         "truncated",
	NotIPv4:           "not-ipv4",
	VLANTagged:        "vlan-tagged",
	BadVnetHdr:        "bad-vnet-hdr",
	SpoofMAC:          "spoof-mac",
	SpoofIP:           "spoof-ip",
	SpoofARP:          "spoof-arp",
	Fragment:          "fragment",
	IPOptions:         "ip-options",
	DHCPIgnored:       "dhcp-ignored",
	DHCPServerDenied:  "dhcp-server-denied",
	SameGroupDenied:   "same-group-denied",
	UnknownDst:        "unknown-dst",
	GatewayDenied:     "gateway-denied",
	CrossGroupDenied:  "cross-group-denied",
	LabEgressDenied:   "lab-egress-denied",
	AccessDenied:      "access-denied",
	QUICDenied:        "quic-denied",
	ExternalDNSDenied: "external-dns-denied",
	ProxyBypassDenied: "proxy-bypass-denied",
	DomainDenied:      "domain-denied",
	NoServerName:      "no-server-name",
	PrivateAddress:    "private-address",
	UpstreamFailed:    "upstream-failed",
	DNSDenied:         "dns-denied",
	OverLimit:         "over-limit",
	RateLimited:       "rate-limited",
	TxError:           "tx-error",
	Internal:          "internal",
}

func (r Reason) String() string { return reasonNames[r] }

// What to do with one frame. Exactly one of Drop, Reply, To, Flood,
// ToAccess, DNS or Proxy applies.
type Action struct {
	Drop     Reason
	Reply    []byte // a generated frame for the ingress port, without vnet header
	DNS      []byte // a UDP datagram (header and payload) for the DNS forwarder
	Proxy    bool   // the IPv4 packet goes to the egress proxy's TCP stack
	To       *VM    // unicast to this VM's port
	Flood    *Group // every other port of this group
	ToAccess bool   // out of labnet-access
	Routed   bool   // rewrite the MACs: from gwMAC, to the VM or the Access host
	Hdr      vnetHdr
	Cost     int // rate-limit tokens: segments times copies
}

func drop(r Reason) Action { return Action{Drop: r} }

// hdr is the frame's 10-byte virtio_net_hdr, f the Ethernet frame after it.
func decide(p *Policy, from string, hdr, f []byte) Action {
	if p == nil {
		return drop(NoPolicy)
	}
	e, ok := parseEth(f)
	if !ok || len(hdr) != vnetHdrLen {
		return drop(Malformed)
	}
	in := parseVnet(hdr)
	if from == accessName {
		return fromAccess(p, in, e, f)
	}
	vm := p.ByTap[from]
	if vm == nil {
		return drop(UnknownPort)
	}
	if e.src != vm.MAC {
		return drop(SpoofMAC)
	}
	switch e.typ {
	case etherARP:
		return arpFromVM(vm, in, e, f)
	case etherIPv4:
		return ipFromVM(p, vm, in, e, f)
	}
	return drop(NotIPv4)
}

func arpFromVM(vm *VM, in vnetHdr, e ethHdr, f []byte) Action {
	if _, _, ok := rebuildVnet(in, f, nil); !ok {
		return drop(BadVnetHdr)
	}
	a, ok := parseARP(f)
	if !ok {
		return drop(Malformed)
	}
	g := vm.Group
	if a.sha != vm.MAC {
		return drop(SpoofARP)
	}
	if a.tpa == g.Gateway {
		if a.op != 1 || a.spa != vm.IP {
			return drop(SpoofARP)
		}
		return Action{Reply: arpReply(g.Gateway, vm.MAC, vm.IP), Cost: 1}
	}
	probe := a.op == 1 && a.spa == zeroIP // RFC 5227 address probe
	if !probe && !srcOK(vm, a.spa, true) {
		return drop(SpoofARP)
	}
	if !g.AllowSameGroup {
		return drop(SameGroupDenied)
	}
	return switchFrame(vm, e, vnetHdr{}, 1)
}

func ipFromVM(p *Policy, vm *VM, in vnetHdr, e ethHdr, f []byte) Action {
	h, ok := parseIPv4(f, in.gso() != gsoNone)
	if !ok {
		return drop(Malformed)
	}
	out, segs, ok := rebuildVnet(in, f, &h)
	if !ok {
		return drop(BadVnetHdr)
	}
	g := vm.Group
	if h.proto == protoUDP {
		sport, dport, payload, ok := parseUDP(h.l4)
		if ok && !h.frag && sport == 68 && dport == 67 && (h.src == zeroIP || h.src == vm.IP) {
			r := dhcpReply(vm, payload)
			if r == nil {
				return drop(DHCPIgnored)
			}
			return Action{Reply: r, Cost: 1}
		}
		if ok && (sport == 67 || dport == 68) {
			return drop(DHCPServerDenied)
		}
	}
	if e.dst == gwMAC {
		return routeFromVM(p, vm, h, out, segs)
	}
	if !g.AllowSameGroup {
		return drop(SameGroupDenied)
	}
	if !srcOK(vm, h.src, true) {
		return drop(SpoofIP)
	}
	return switchFrame(vm, e, out, segs)
}

func routeFromVM(p *Policy, vm *VM, h ip4Hdr, out vnetHdr, segs int) Action {
	g := vm.Group
	switch {
	case !srcOK(vm, h.src, false):
		return drop(SpoofIP)
	case h.frag:
		return drop(Fragment)
	case h.ihl != 20:
		return drop(IPOptions)
	}
	switch {
	case h.dst == g.Gateway:
		return toGateway(vm, h, out, segs)
	case h.dst == accessIP:
		if toAccessOK(vm, h, segs) {
			return Action{ToAccess: true, Routed: true, Hdr: out, Cost: segs}
		}
		return drop(AccessDenied)
	case h.dst[0] == 10 && h.dst[1] == 200:
		// Another group: routed only while the two groups are peered. The
		// check runs on every packet, so removing a peering cuts open flows.
		// A peer's gateway address is not a VM, so it stays unreachable.
		if dst := p.ByIP[h.dst]; dst != nil && g.Peers[dst.Group.ID] {
			return Action{To: dst, Routed: true, Hdr: out, Cost: segs}
		}
		return drop(CrossGroupDenied)
	}
	return offLab(h, out, segs)
}

// The gateway answers ping and DNS (UDP to the forwarder, TCP through the
// proxy's stack to the upstream). Nothing else listens there.
func toGateway(vm *VM, h ip4Hdr, out vnetHdr, segs int) Action {
	switch h.proto {
	case protoICMP:
		if segs == 1 && len(h.l4) >= 8 && h.l4[0] == 8 && h.l4[1] == 0 {
			return Action{Reply: icmpEchoReply(vm.MAC, h), Cost: 1}
		}
	case protoUDP:
		if _, dport, _, ok := parseUDP(h.l4); ok && dport == 53 && segs == 1 {
			if int(be16(h.l4[4:])) != len(h.l4) {
				return drop(Malformed)
			}
			return Action{DNS: h.l4, Cost: 1}
		}
	case protoTCP:
		if _, dport, _, _, ok := parseTCP(h.l4); ok && dport == 53 {
			return Action{Proxy: true, Hdr: out, Cost: segs}
		}
	}
	return drop(GatewayDenied)
}

// Traffic leaving the lab, classified like the V1 Gateway's forward chain:
// web traffic goes to the egress proxy, which dials the allowlisted name
// itself; QUIC, outside resolvers and everything else are dropped.
func offLab(h ip4Hdr, out vnetHdr, segs int) Action {
	var dport uint16
	switch h.proto {
	case protoTCP:
		_, p, _, _, ok := parseTCP(h.l4)
		if !ok {
			return drop(Malformed)
		}
		dport = p
	case protoUDP:
		_, p, _, ok := parseUDP(h.l4)
		if !ok {
			return drop(Malformed)
		}
		dport = p
	}
	tcp, udp := h.proto == protoTCP, h.proto == protoUDP
	switch {
	case udp && dport == 443:
		return drop(QUICDenied)
	case udp && dport == 53, tcp && (dport == 53 || dport == 853):
		return drop(ExternalDNSDenied)
	case tcp && (dport == 80 || dport == 443):
		if blocked(h.dst) {
			return drop(ProxyBypassDenied)
		}
		return Action{Proxy: true, Hdr: out, Cost: segs}
	}
	return drop(LabEgressDenied)
}

// A VM may only answer Access: TCP from one of its session ports with ACK set
// (a bare SYN would open a connection, even from the session port), or an
// echo reply. The host's conntrack guard is what makes this airtight; this
// rule keeps the surface small.
func toAccessOK(vm *VM, h ip4Hdr, segs int) bool {
	switch h.proto {
	case protoTCP:
		sport, _, flags, _, ok := parseTCP(h.l4)
		return ok && vm.hasPort(sport) && flags&tcpACK != 0
	case protoICMP:
		return segs == 1 && len(h.l4) >= 8 && h.l4[0] == 0 && h.l4[1] == 0
	}
	return false
}

// Switches a frame within the VM's group by destination MAC. MACs come from
// the policy and sources are enforced, so the table is static: no learning,
// and unknown unicast is dropped instead of flooded.
func switchFrame(vm *VM, e ethHdr, out vnetHdr, segs int) Action {
	g := vm.Group
	if e.dst[0]&1 != 0 { // broadcast or multicast
		copies := len(g.VMs) - 1
		if copies == 0 {
			return drop(UnknownDst)
		}
		return Action{Flood: g, Hdr: out, Cost: segs * copies}
	}
	dst := g.ByMAC[e.dst]
	if dst == nil || dst == vm {
		return drop(UnknownDst)
	}
	return Action{To: dst, Hdr: out, Cost: segs}
}

// Whether a VM may use ip as its source. Routed traffic always needs the
// exact address. Switched traffic may use any host address of the group's
// /24 (never .0, .1 or .255) when the profile allows spoofing.
func srcOK(vm *VM, ip [4]byte, switched bool) bool {
	if ip == vm.IP {
		return true
	}
	g := vm.Group
	return switched && g.AllowSpoofing &&
		ip[0] == 10 && ip[1] == 200 && ip[2] == g.Slot && ip[3] >= 2 && ip[3] <= 254
}

// Access (the host, masqueraded) may reach a VM only on a session port or
// with an echo request, and only through the router address.
func fromAccess(p *Policy, in vnetHdr, e ethHdr, f []byte) Action {
	switch e.typ {
	case etherARP:
		a, ok := parseARP(f)
		if ok && a.op == 1 && a.tpa == routerIP && a.spa == accessIP && a.sha == e.src {
			return Action{Reply: arpReply(routerIP, a.sha, a.spa), Cost: 1}
		}
		return drop(AccessDenied)
	case etherIPv4:
	default:
		return drop(NotIPv4)
	}
	if e.dst != gwMAC {
		return drop(AccessDenied)
	}
	h, ok := parseIPv4(f, in.gso() != gsoNone)
	if !ok {
		return drop(Malformed)
	}
	out, segs, ok := rebuildVnet(in, f, &h)
	switch {
	case !ok:
		return drop(BadVnetHdr)
	case h.frag:
		return drop(Fragment)
	case h.ihl != 20:
		return drop(IPOptions)
	case h.src != accessIP:
		return drop(AccessDenied)
	}
	vm := p.ByIP[h.dst]
	if vm == nil {
		return drop(AccessDenied)
	}
	switch h.proto {
	case protoTCP:
		if _, dport, _, _, ok := parseTCP(h.l4); ok && vm.hasPort(dport) {
			return Action{To: vm, Routed: true, Hdr: out, Cost: segs}
		}
	case protoICMP:
		if segs == 1 && len(h.l4) >= 8 && h.l4[0] == 8 && h.l4[1] == 0 {
			return Action{To: vm, Routed: true, Hdr: out, Cost: segs}
		}
	}
	return drop(AccessDenied)
}
