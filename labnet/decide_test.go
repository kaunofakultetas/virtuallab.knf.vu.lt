package labnet

// Table tests for decide(): one row per isolation-matrix row that a single
// frame can show, plus parser and virtio header edge cases. The namespace
// suite in nstest/ proves the same rows end to end with real sockets.

import (
	"bytes"
	"encoding/binary"
	"testing"

	ft "virtuallab.knf.vu.lt/labnet/internal/frametest"
)

// Group 1 (slot 5): same-group on, spoofing off.
// Group 2 (slot 6): same-group off.
// Group 3 (slot 7): same-group on, spoofing on.
// Group 4 (slot 8): a single VM, peered with groups 1 and 3.
const fixture = `{"version":1,"generation":7,"groups":[
 {"id":1,"slot":5,"allow_same_group":true,"allow_spoofing":false,"vms":[
  {"id":10,"tap":"lnt-a","mac":"10:66:6a:00:05:0a","ipv4":"10.200.5.10","session_ports":[3389]},
  {"id":11,"tap":"lnt-b","mac":"10:66:6a:00:05:0b","ipv4":"10.200.5.11","session_ports":[22]}]},
 {"id":2,"slot":6,"allow_same_group":false,"allow_spoofing":false,"vms":[
  {"id":12,"tap":"lnt-c","mac":"10:66:6a:00:06:0c","ipv4":"10.200.6.12","session_ports":[3389]},
  {"id":13,"tap":"lnt-d","mac":"10:66:6a:00:06:0d","ipv4":"10.200.6.13","session_ports":[3389]}]},
 {"id":3,"slot":7,"allow_same_group":true,"allow_spoofing":true,"vms":[
  {"id":14,"tap":"lnt-e","mac":"10:66:6a:00:07:0e","ipv4":"10.200.7.14","session_ports":[22]},
  {"id":15,"tap":"lnt-f","mac":"10:66:6a:00:07:0f","ipv4":"10.200.7.15","session_ports":[22]}]},
 {"id":4,"slot":8,"allow_same_group":true,"allow_spoofing":false,"vms":[
  {"id":16,"tap":"lnt-g","mac":"10:66:6a:00:08:10","ipv4":"10.200.8.16","session_ports":[22]}]}],
 "peerings":[{"group_a_id":1,"group_b_id":4},{"group_a_id":3,"group_b_id":4}]}`

func fixturePolicy(t testing.TB) *Policy {
	p, err := parsePolicy([]byte(fixture))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

var (
	macA, macB = ft.MAC("10:66:6a:00:05:0a"), ft.MAC("10:66:6a:00:05:0b")
	macC, macD = ft.MAC("10:66:6a:00:06:0c"), ft.MAC("10:66:6a:00:06:0d")
	macE, macF = ft.MAC("10:66:6a:00:07:0e"), ft.MAC("10:66:6a:00:07:0f")
	macG       = ft.MAC("10:66:6a:00:08:10")
	ipA, ipB   = ft.IP("10.200.5.10"), ft.IP("10.200.5.11")
	ipC, ipD   = ft.IP("10.200.6.12"), ft.IP("10.200.6.13")
	ipE, ipF   = ft.IP("10.200.7.14"), ft.IP("10.200.7.15")
	ipG        = ft.IP("10.200.8.16")
	gw5, gw7   = ft.IP("10.200.5.1"), ft.IP("10.200.7.1")
	hostMAC    = ft.MAC("02:aa:bb:cc:dd:ee")
	noHdr      = make([]byte, vnetHdrLen)
)

func ipFrame(dst, src [6]byte, sip, dip [4]byte, proto uint8, l4 []byte) []byte {
	return ft.Eth(dst, src, ft.EtherIPv4, ft.IPv4(sip, dip, proto, l4))
}

func tcpFrame(dst, src [6]byte, sip, dip [4]byte, sport, dport uint16, flags uint8) []byte {
	return ipFrame(dst, src, sip, dip, ft.ProtoTCP, ft.TCP(sport, dport, flags, nil))
}

func arpFrame(dst, src [6]byte, op uint16, sha [6]byte, spa [4]byte, tpa [4]byte) []byte {
	return ft.Eth(dst, src, ft.EtherARP, ft.ARP(op, sha, spa, [6]byte{}, tpa))
}

// A 3000-byte TCP GSO super-frame from a to b with a matching header.
func gsoFrame() (hdr, f []byte) {
	f = ipFrame(macB, macA, ipA, ipB, ft.ProtoTCP, ft.TCP(40000, 22, ft.ACK, make([]byte, 3000)))
	return ft.VnetHdr(vnetNeedsCsum, gsoTCPv4, 54, 1448, 34, 16), f
}

type decideCase struct {
	name string
	from string
	hdr  []byte // nil means a zero header
	f    []byte
	want Reason
	// Checks on a forwarded action, by kind.
	to       string // tap of the unicast target
	flood    int64  // group id of a flood
	toAccess bool
	reply    bool
	dns      bool // to the DNS forwarder
	proxy    bool // to the egress proxy's stack
	cost     int  // 0 means not checked
}

func decideCases() []decideCase {
	gsoHdr, gso := gsoFrame()
	ipv6 := ft.Eth(macB, macA, ft.EtherIPv6, make([]byte, 40))
	vlan := ft.Eth(macB, macA, ft.EtherVLAN, make([]byte, 40))
	llc := ft.Eth(macB, macA, 0x0026, make([]byte, 40))
	badIHL := tcpFrame(macB, macA, ipA, ipB, 1, 2, ft.ACK)
	badIHL[14] = 0x44
	longTotal := tcpFrame(macB, macA, ipA, ipB, 1, 2, ft.ACK)
	binary.BigEndian.PutUint16(longTotal[16:], 900)
	frag := ft.Eth(gwMAC, macA, ft.EtherIPv4, ft.IPv4Opts(ipA, accessIP, ft.ProtoTCP, nil, 0x2000, ft.TCP(3389, 5000, ft.ACK, nil)))
	opts := ft.Eth(gwMAC, macA, ft.EtherIPv4, ft.IPv4Opts(ipA, accessIP, ft.ProtoTCP, []byte{1, 1, 1, 0}, 0, ft.TCP(3389, 5000, ft.ACK, nil)))
	gsoZeroLen := append([]byte(nil), gso...)
	binary.BigEndian.PutUint16(gsoZeroLen[16:], 0)
	jumbo := ipFrame(macB, macA, ipA, ipB, ft.ProtoUDP, ft.UDP(1, 2, make([]byte, 1600)))
	discover := ft.DHCP(dhcpDiscover, macA, zeroIP, zeroIP)
	badUDPLen := ipFrame(gwMAC, macA, ipA, gw5, ft.ProtoUDP, ft.UDP(5353, 53, []byte("query")))
	binary.BigEndian.PutUint16(badUDPLen[14+20+4:], 200)
	dhcp := func(src [6]byte, payload []byte) []byte {
		return ipFrame(ft.Broadcast, src, zeroIP, broadcastIP, ft.ProtoUDP, ft.UDP(68, 67, payload))
	}

	return []decideCase{
		// Same group, allow_same_group on.
		{name: "same group tcp", from: "lnt-a", f: tcpFrame(macB, macA, ipA, ipB, 40000, 22, ft.SYN), to: "lnt-b", cost: 1},
		{name: "same group udp", from: "lnt-a", f: ipFrame(macB, macA, ipA, ipB, ft.ProtoUDP, ft.UDP(5000, 5001, []byte("x"))), to: "lnt-b"},
		{name: "same group icmp", from: "lnt-a", f: ipFrame(macB, macA, ipA, ipB, ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)), to: "lnt-b"},
		{name: "same group arp broadcast floods the group", from: "lnt-a", f: arpFrame(ft.Broadcast, macA, 1, macA, ipA, ipB), flood: 1, cost: 1},
		{name: "same group ip broadcast floods the group", from: "lnt-a", f: ipFrame(ft.Broadcast, macA, ipA, ft.IP("10.200.5.255"), ft.ProtoUDP, ft.UDP(1, 2, nil)), flood: 1},
		{name: "unicast to own mac", from: "lnt-a", f: tcpFrame(macA, macA, ipA, ipA, 1, 2, ft.SYN), want: UnknownDst},
		{name: "group of one has nobody to flood", from: "lnt-g", f: arpFrame(ft.Broadcast, macG, 1, macG, ft.IP("10.200.8.16"), ft.IP("10.200.8.99")), want: UnknownDst},

		// Same group, allow_same_group off.
		{name: "same group off tcp", from: "lnt-c", f: tcpFrame(macD, macC, ipC, ipD, 1, 3389, ft.SYN), want: SameGroupDenied},
		{name: "same group off arp", from: "lnt-c", f: arpFrame(ft.Broadcast, macC, 1, macC, ipC, ipD), want: SameGroupDenied},

		// Across groups.
		{name: "cross group via gateway", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ipC, 1, 3389, ft.SYN), want: CrossGroupDenied},
		{name: "cross group by mac", from: "lnt-a", f: tcpFrame(macC, macA, ipA, ipC, 1, 3389, ft.SYN), want: UnknownDst},
		{name: "another group's gateway", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, ft.IP("10.200.6.1"), ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)), want: CrossGroupDenied},

		// Peered groups (1-4 and 3-4): routed both ways, any protocol.
		{name: "peered tcp", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ipG, 1, 8080, ft.SYN), to: "lnt-g", cost: 1},
		{name: "peered back", from: "lnt-g", f: ipFrame(gwMAC, macG, ipG, ipA, ft.ProtoUDP, ft.UDP(1, 2, nil)), to: "lnt-a"},
		{name: "peered icmp", from: "lnt-e", f: ipFrame(gwMAC, macE, ipE, ipG, ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)), to: "lnt-g"},
		{name: "peer's gateway", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, ft.IP("10.200.8.1"), ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)), want: CrossGroupDenied},
		{name: "peer's unassigned address", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ft.IP("10.200.8.99"), 1, 22, ft.SYN), want: CrossGroupDenied},
		{name: "peering is not transitive", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ipE, 1, 22, ft.SYN), want: CrossGroupDenied},
		{name: "spoofed source to a peer", from: "lnt-e", f: tcpFrame(gwMAC, macE, ft.IP("10.200.7.99"), ipG, 1, 22, ft.SYN), want: SpoofIP},
		{name: "peered gso", from: "lnt-a", hdr: ft.VnetHdr(vnetNeedsCsum, gsoTCPv4, 54, 1448, 34, 16), f: ipFrame(gwMAC, macA, ipA, ipG, ft.ProtoTCP, ft.TCP(40000, 22, ft.ACK, make([]byte, 3000))), to: "lnt-g", cost: 3},

		// Own gateway: ping and DNS, nothing else.
		{name: "dns udp to own gateway", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, gw5, ft.ProtoUDP, ft.UDP(5353, 53, []byte("query"))), dns: true, cost: 1},
		{name: "dns tcp to own gateway", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, gw5, 40000, 53, ft.SYN), proxy: true},
		{name: "dns udp with a bad length", from: "lnt-a", f: badUDPLen, want: Malformed},
		{name: "dns fragment to own gateway", from: "lnt-a", f: ft.Eth(gwMAC, macA, ft.EtherIPv4, ft.IPv4Opts(ipA, gw5, ft.ProtoUDP, nil, 0x2000, ft.UDP(5353, 53, nil))), want: Fragment},
		{name: "dns spoofed source", from: "lnt-e", f: ipFrame(gwMAC, macE, ft.IP("10.200.7.99"), gw7, ft.ProtoUDP, ft.UDP(5353, 53, nil)), want: SpoofIP},
		{name: "tcp 80 to own gateway", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, gw5, 40000, 80, ft.SYN), want: GatewayDenied},
		{name: "ntp to own gateway", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, gw5, ft.ProtoUDP, ft.UDP(5000, 123, nil)), want: GatewayDenied},
		{name: "dns to another group's gateway", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, ft.IP("10.200.6.1"), ft.ProtoUDP, ft.UDP(5353, 53, nil)), want: CrossGroupDenied},

		// Off the lab, in the V1 Gateway's order.
		{name: "https out", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ft.IP("8.8.8.8"), 40000, 443, ft.SYN), proxy: true, cost: 1},
		{name: "http out", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ft.IP("93.184.215.14"), 40000, 80, ft.ACK), proxy: true},
		{name: "https out gso", from: "lnt-a", hdr: ft.VnetHdr(vnetNeedsCsum, gsoTCPv4, 54, 1448, 34, 16), f: ipFrame(gwMAC, macA, ipA, ft.IP("8.8.8.8"), ft.ProtoTCP, ft.TCP(40000, 443, ft.ACK, make([]byte, 3000))), proxy: true, cost: 3},
		{name: "https spoofed source", from: "lnt-e", f: tcpFrame(gwMAC, macE, ft.IP("10.200.7.99"), ft.IP("8.8.8.8"), 1, 443, ft.SYN), want: SpoofIP},
		{name: "https fragment", from: "lnt-a", f: ft.Eth(gwMAC, macA, ft.EtherIPv4, ft.IPv4Opts(ipA, ft.IP("8.8.8.8"), ft.ProtoTCP, nil, 0x2000, ft.TCP(1, 443, ft.SYN, nil))), want: Fragment},
		{name: "quic", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, ft.IP("8.8.8.8"), ft.ProtoUDP, ft.UDP(5000, 443, nil)), want: QUICDenied},
		{name: "outside resolver udp", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, ft.IP("8.8.8.8"), ft.ProtoUDP, ft.UDP(5000, 53, nil)), want: ExternalDNSDenied},
		{name: "outside resolver tcp", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ft.IP("8.8.8.8"), 1, 53, ft.SYN), want: ExternalDNSDenied},
		{name: "dns over tls", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ft.IP("1.1.1.1"), 1, 853, ft.SYN), want: ExternalDNSDenied},
		{name: "https to campus", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ft.IP("172.16.0.1"), 1, 443, ft.SYN), want: ProxyBypassDenied},
		{name: "https to management", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ft.IP("10.10.10.1"), 1, 443, ft.SYN), want: ProxyBypassDenied},
		{name: "http to loopback", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ft.IP("127.0.0.1"), 1, 80, ft.SYN), want: ProxyBypassDenied},
		{name: "http to metadata", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ft.IP("169.254.169.254"), 1, 80, ft.SYN), want: ProxyBypassDenied},
		{name: "ssh out", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ft.IP("8.8.8.8"), 1, 22, ft.SYN), want: LabEgressDenied},
		{name: "ssh to management", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, ft.IP("10.10.10.1"), 1, 22, ft.SYN), want: LabEgressDenied},
		{name: "ntp out", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, ft.IP("8.8.8.8"), ft.ProtoUDP, ft.UDP(123, 123, nil)), want: LabEgressDenied},
		{name: "ping out", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, ft.IP("8.8.8.8"), ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)), want: LabEgressDenied},
		{name: "truncated tcp out", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, ft.IP("8.8.8.8"), ft.ProtoTCP, make([]byte, 10)), want: Malformed},

		// Spoofing, profile spoofing off.
		{name: "spoofed source mac", from: "lnt-a", f: tcpFrame(macB, macB, ipB, ipA, 1, 2, ft.SYN), want: SpoofMAC},
		{name: "neighbour address switched", from: "lnt-a", f: tcpFrame(macB, macA, ft.IP("10.200.5.99"), ipB, 1, 2, ft.SYN), want: SpoofIP},
		{name: "neighbour address routed", from: "lnt-a", f: ipFrame(gwMAC, macA, ft.IP("10.200.5.99"), gw5, ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)), want: SpoofIP},
		{name: "address outside subnet", from: "lnt-a", f: tcpFrame(macB, macA, ipC, ipB, 1, 2, ft.SYN), want: SpoofIP},
		{name: "gateway as source", from: "lnt-a", f: tcpFrame(macB, macA, gw5, ipB, 1, 2, ft.SYN), want: SpoofIP},
		{name: "access as source", from: "lnt-a", f: tcpFrame(macB, macA, accessIP, ipB, 1, 2, ft.SYN), want: SpoofIP},
		{name: "arp poisoning the gateway", from: "lnt-a", f: arpFrame(ft.Broadcast, macA, 2, macA, gw5, gw5), want: SpoofARP},
		{name: "arp claiming the gateway to a neighbour", from: "lnt-a", f: arpFrame(macB, macA, 2, macA, gw5, ipB), want: SpoofARP},
		{name: "arp claiming a neighbour", from: "lnt-a", f: arpFrame(macB, macA, 2, macA, ipB, ipB), want: SpoofARP},
		{name: "arp sender mac differs", from: "lnt-a", f: arpFrame(ft.Broadcast, macA, 1, macB, ipA, ipB), want: SpoofARP},
		{name: "arp probe is switched", from: "lnt-a", f: arpFrame(ft.Broadcast, macA, 1, macA, zeroIP, ipA), flood: 1},

		// Spoofing, profile spoofing on: anything within the group's /24,
		// nothing that leaves it, never the gateway.
		{name: "spoofing on: other address switched", from: "lnt-e", f: tcpFrame(macF, macE, ft.IP("10.200.7.99"), ipF, 1, 22, ft.SYN), to: "lnt-f"},
		{name: "spoofing on: arp claiming a sibling", from: "lnt-e", f: arpFrame(ft.Broadcast, macE, 2, macE, ipF, ipF), flood: 3},
		{name: "spoofing on: arp claiming the gateway", from: "lnt-e", f: arpFrame(ft.Broadcast, macE, 2, macE, gw7, gw7), want: SpoofARP},
		{name: "spoofing on: gateway as source", from: "lnt-e", f: tcpFrame(macF, macE, gw7, ipF, 1, 22, ft.SYN), want: SpoofIP},
		{name: "spoofing on: broadcast as source", from: "lnt-e", f: tcpFrame(macF, macE, ft.IP("10.200.7.255"), ipF, 1, 22, ft.SYN), want: SpoofIP},
		{name: "spoofing on: other subnet as source", from: "lnt-e", f: tcpFrame(macF, macE, ipA, ipF, 1, 22, ft.SYN), want: SpoofIP},
		{name: "spoofing on: routed needs own address", from: "lnt-e", f: ipFrame(gwMAC, macE, ft.IP("10.200.7.99"), gw7, ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)), want: SpoofIP},
		{name: "spoofing on: access needs own address", from: "lnt-e", f: tcpFrame(gwMAC, macE, ipF, accessIP, 22, 5000, ft.ACK), want: SpoofIP},

		// Gateway services.
		{name: "arp for the gateway", from: "lnt-a", f: arpFrame(ft.Broadcast, macA, 1, macA, ipA, gw5), reply: true},
		{name: "arp for the gateway from another address", from: "lnt-a", f: arpFrame(ft.Broadcast, macA, 1, macA, ipB, gw5), want: SpoofARP},
		{name: "ping the gateway", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, gw5, ft.ProtoICMP, ft.ICMPEcho(8, 7, 9, []byte("hello"))), reply: true},
		{name: "tcp to the gateway", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, gw5, 1, 22, ft.SYN), want: GatewayDenied},
		{name: "dhcp discover", from: "lnt-a", f: dhcp(macA, discover), reply: true},
		{name: "dhcp for another mac", from: "lnt-a", f: dhcp(macA, ft.DHCP(dhcpDiscover, macB, zeroIP, zeroIP)), want: DHCPIgnored},
		{name: "dhcp through a relay", from: "lnt-a", f: dhcp(macA, ft.DHCP(dhcpDiscover, macA, zeroIP, ft.IP("10.0.0.1"))), want: DHCPIgnored},
		{name: "rogue dhcp server", from: "lnt-a", f: ipFrame(ft.Broadcast, macA, ipA, broadcastIP, ft.ProtoUDP, ft.UDP(67, 68, discover)), want: DHCPServerDenied},
		{name: "dhcp reply to a neighbour", from: "lnt-a", f: ipFrame(macB, macA, ipA, ipB, ft.ProtoUDP, ft.UDP(67, 68, discover)), want: DHCPServerDenied},

		// Not IPv4.
		{name: "ipv6", from: "lnt-a", f: ipv6, want: NotIPv4},
		{name: "802.1Q", from: "lnt-a", f: vlan, want: NotIPv4},
		{name: "llc", from: "lnt-a", f: llc, want: NotIPv4},

		// Access to a VM.
		{name: "access to session port", from: accessName, f: tcpFrame(gwMAC, hostMAC, accessIP, ipA, 50000, 3389, ft.SYN), to: "lnt-a"},
		{name: "access to another port", from: accessName, f: tcpFrame(gwMAC, hostMAC, accessIP, ipA, 50000, 22, ft.SYN), want: AccessDenied},
		{name: "access to b's port 22", from: accessName, f: tcpFrame(gwMAC, hostMAC, accessIP, ipB, 50000, 22, ft.SYN), to: "lnt-b"},
		{name: "access udp to session port", from: accessName, f: ipFrame(gwMAC, hostMAC, accessIP, ipA, ft.ProtoUDP, ft.UDP(1, 3389, nil)), want: AccessDenied},
		{name: "access ping", from: accessName, f: ipFrame(gwMAC, hostMAC, accessIP, ipA, ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)), to: "lnt-a"},
		{name: "access from another source", from: accessName, f: tcpFrame(gwMAC, hostMAC, ft.IP("172.18.0.5"), ipA, 50000, 3389, ft.SYN), want: AccessDenied},
		{name: "access not to the router mac", from: accessName, f: tcpFrame(macA, hostMAC, accessIP, ipA, 50000, 3389, ft.SYN), want: AccessDenied},
		{name: "access to an unknown address", from: accessName, f: tcpFrame(gwMAC, hostMAC, accessIP, ft.IP("10.200.5.99"), 50000, 3389, ft.SYN), want: AccessDenied},
		{name: "access arp for the router", from: accessName, f: arpFrame(ft.Broadcast, hostMAC, 1, hostMAC, accessIP, routerIP), reply: true},
		{name: "access arp for a vm", from: accessName, f: arpFrame(ft.Broadcast, hostMAC, 1, hostMAC, accessIP, ipA), want: AccessDenied},

		// A VM to Access: only replies.
		{name: "vm reply to access", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, accessIP, 3389, 50000, ft.ACK|ft.PSH), toAccess: true},
		{name: "vm syn-ack to access", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, accessIP, 3389, 50000, ft.SYN|ft.ACK), toAccess: true},
		{name: "vm syn from session port to access", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, accessIP, 3389, 22, ft.SYN), want: AccessDenied},
		{name: "vm from another port to access", from: "lnt-a", f: tcpFrame(gwMAC, macA, ipA, accessIP, 22, 50000, ft.ACK), want: AccessDenied},
		{name: "vm udp to access", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, accessIP, ft.ProtoUDP, ft.UDP(3389, 53, nil)), want: AccessDenied},
		{name: "vm echo reply to access", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, accessIP, ft.ProtoICMP, ft.ICMPEcho(0, 1, 1, nil)), toAccess: true},
		{name: "vm echo request to access", from: "lnt-a", f: ipFrame(gwMAC, macA, ipA, accessIP, ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)), want: AccessDenied},
		{name: "vm fragment to access", from: "lnt-a", f: frag, want: Fragment},
		{name: "vm ip options to access", from: "lnt-a", f: opts, want: IPOptions},

		// Parser edge cases.
		{name: "no policy port", from: "lnt-zz", f: tcpFrame(macB, macA, ipA, ipB, 1, 2, ft.SYN), want: UnknownPort},
		{name: "short frame", from: "lnt-a", f: []byte{1, 2, 3}, want: Malformed},
		{name: "ihl below 5", from: "lnt-a", f: badIHL, want: Malformed},
		{name: "total length beyond frame", from: "lnt-a", f: longTotal, want: Malformed},
		{name: "short arp", from: "lnt-a", f: ft.Eth(ft.Broadcast, macA, ft.EtherARP, nil)[:20], want: Malformed},

		// virtio_net_hdr.
		{name: "gso tcp super-frame", from: "lnt-a", hdr: gsoHdr, f: gso, to: "lnt-b", cost: 3},
		{name: "gso with zero total length", from: "lnt-a", hdr: gsoHdr, f: gsoZeroLen, to: "lnt-b", cost: 3},
		{name: "gso udp (ufo)", from: "lnt-a", hdr: ft.VnetHdr(vnetNeedsCsum, 3, 42, 1448, 34, 6), f: gso, want: BadVnetHdr},
		{name: "gso tcpv6", from: "lnt-a", hdr: ft.VnetHdr(vnetNeedsCsum, 4, 54, 1448, 34, 16), f: gso, want: BadVnetHdr},
		{name: "gso tiny segment size", from: "lnt-a", hdr: ft.VnetHdr(vnetNeedsCsum, gsoTCPv4, 54, 8, 34, 16), f: gso, want: BadVnetHdr},
		{name: "gso without checksum offload", from: "lnt-a", hdr: ft.VnetHdr(0, gsoTCPv4, 54, 1448, 0, 0), f: gso, want: BadVnetHdr},
		{name: "csum start points elsewhere", from: "lnt-a", hdr: ft.VnetHdr(vnetNeedsCsum, 0, 0, 0, 20, 16), f: tcpFrame(macB, macA, ipA, ipB, 1, 2, ft.ACK), want: BadVnetHdr},
		{name: "csum offset wrong for tcp", from: "lnt-a", hdr: ft.VnetHdr(vnetNeedsCsum, 0, 0, 0, 34, 6), f: tcpFrame(macB, macA, ipA, ipB, 1, 2, ft.ACK), want: BadVnetHdr},
		{name: "csum offload on arp", from: "lnt-a", hdr: ft.VnetHdr(vnetNeedsCsum, 0, 0, 0, 34, 16), f: arpFrame(ft.Broadcast, macA, 1, macA, ipA, ipB), want: BadVnetHdr},
		{name: "partial checksum tcp", from: "lnt-a", hdr: ft.VnetHdr(vnetNeedsCsum, 0, 0, 0, 34, 16), f: tcpFrame(macB, macA, ipA, ipB, 1, 2, ft.ACK), to: "lnt-b"},
		{name: "frame above mtu without gso", from: "lnt-a", f: jumbo, want: BadVnetHdr},
	}
}

func TestDecide(t *testing.T) {
	p := fixturePolicy(t)
	for _, c := range decideCases() {
		t.Run(c.name, func(t *testing.T) {
			hdr := c.hdr
			if hdr == nil {
				hdr = noHdr
			}
			a := decide(p, c.from, hdr, c.f)
			if a.Drop != c.want {
				t.Fatalf("got %v, want %v", a.Drop, c.want)
			}
			if c.want != Forward {
				return
			}
			switch {
			case c.to != "":
				if a.To == nil || a.To.Tap != c.to {
					t.Fatalf("got target %+v, want %s", a.To, c.to)
				}
			case c.flood != 0:
				if a.Flood == nil || a.Flood.ID != c.flood {
					t.Fatalf("got flood %+v, want group %d", a.Flood, c.flood)
				}
			case c.toAccess:
				if !a.ToAccess || !a.Routed {
					t.Fatalf("got %+v, want routed to access", a)
				}
			case c.reply:
				if a.Reply == nil {
					t.Fatalf("got %+v, want a reply", a)
				}
			case c.dns:
				if a.DNS == nil || a.Proxy || a.To != nil {
					t.Fatalf("got %+v, want DNS", a)
				}
			case c.proxy:
				if !a.Proxy || a.DNS != nil || a.To != nil {
					t.Fatalf("got %+v, want proxy", a)
				}
			default:
				t.Fatal("case checks nothing")
			}
			if c.cost != 0 && a.Cost != c.cost {
				t.Fatalf("cost %d, want %d", a.Cost, c.cost)
			}
		})
	}
}

func TestDecideNoPolicy(t *testing.T) {
	if a := decide(nil, "lnt-a", noHdr, tcpFrame(macB, macA, ipA, ipB, 1, 2, ft.SYN)); a.Drop != NoPolicy {
		t.Fatalf("got %v", a.Drop)
	}
}

func TestRebuiltHeader(t *testing.T) {
	hdr, f := gsoFrame()
	// Fields labnet does not use must not survive: set them all.
	hdr[0] |= 0x02 | 0x04 // DATA_VALID, RSC_INFO
	a := decide(fixturePolicy(t), "lnt-a", hdr, f)
	want := vnetHdr{flags: vnetNeedsCsum, gsoType: gsoTCPv4, hdrLen: 54, gsoSize: 1448, csumStart: 34, csumOffset: 16}
	if a.Drop != Forward || a.Hdr != want {
		t.Fatalf("got %v %+v, want %+v", a.Drop, a.Hdr, want)
	}
}

func TestGatewayARPReply(t *testing.T) {
	a := decide(fixturePolicy(t), "lnt-a", noHdr, arpFrame(ft.Broadcast, macA, 1, macA, ipA, gw5))
	want := ft.Eth(macA, gwMAC, ft.EtherARP, ft.ARP(2, gwMAC, gw5, macA, ipA))
	if !bytes.Equal(a.Reply, want) {
		t.Fatalf("reply\n got %x\nwant %x", a.Reply, want)
	}
}

func TestGatewayEchoReply(t *testing.T) {
	req := ft.ICMPEcho(8, 7, 9, []byte("hello"))
	a := decide(fixturePolicy(t), "lnt-a", noHdr, ipFrame(gwMAC, macA, ipA, gw5, ft.ProtoICMP, req))
	want := ft.Eth(macA, gwMAC, ft.EtherIPv4, ft.IPv4(gw5, ipA, ft.ProtoICMP, ft.ICMPEcho(0, 7, 9, []byte("hello"))))
	if !bytes.Equal(a.Reply, want) {
		t.Fatalf("reply\n got %x\nwant %x", a.Reply, want)
	}
}

// Whatever the input, decide never panics, and a VM port never gets a frame
// forwarded whose source MAC is not its own.
func FuzzDecide(f *testing.F) {
	for _, c := range decideCases() {
		hdr := c.hdr
		if hdr == nil {
			hdr = noHdr
		}
		f.Add(c.from == accessName, hdr, c.f)
	}
	p := fixturePolicy(f)
	f.Fuzz(func(t *testing.T, fromAccess bool, hdr, frame []byte) {
		if len(hdr) != vnetHdrLen {
			return
		}
		from := "lnt-a"
		if fromAccess {
			from = accessName
		}
		a := decide(p, from, hdr, frame)
		forwards := a.To != nil || a.Flood != nil || a.ToAccess || a.DNS != nil || a.Proxy
		if forwards && !fromAccess && !bytes.Equal(frame[6:12], macA[:]) {
			t.Fatalf("forwarded a frame with source %x from lnt-a", frame[6:12])
		}
		if a.DNS != nil || a.Proxy {
			// Only ever the VM's own address, to its own gateway's port 53
			// or to web ports off the lab.
			h, ok := parseIPv4(frame, true)
			if !ok || h.src != ipA {
				t.Fatalf("DNS/proxy action for a frame not from a's address: %+v", a)
			}
			dport := be16(h.l4[2:])
			toGW := h.dst == gw5 && dport == 53
			web := h.proto == protoTCP && (dport == 80 || dport == 443) && !blocked(h.dst) && h.dst[0] != 10
			if a.DNS != nil && !(toGW && h.proto == protoUDP) || a.Proxy && !(toGW && h.proto == protoTCP || web) {
				t.Fatalf("DNS/proxy action for %v:%d proto %d", h.dst, dport, h.proto)
			}
		}
		if src := p.ByTap["lnt-a"].Group; !fromAccess && a.To != nil && a.To.Group != src && !src.Peers[a.To.Group.ID] {
			t.Fatalf("forwarded from group %d to unpeered group %d", src.ID, a.To.Group.ID)
		}
		if a.Reply != nil && len(a.Reply) > maxFrame {
			t.Fatalf("generated a %d-byte reply", len(a.Reply))
		}
	})
}
