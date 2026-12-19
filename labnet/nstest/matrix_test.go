package nstest

// One test per row of the isolation matrix (docs/content/operations/
// production-rebuild.md and the "What a VM can reach" table), plus the
// lifecycle rows labnet adds. The tests run one at a time, each with a fresh
// labnet and topology.

import (
	"context"
	"crypto/sha256"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4/nclient4"
	"github.com/vishvananda/netlink"

	ft "virtuallab.knf.vu.lt/labnet/internal/frametest"
)

// Slot 5: same-group on, spoofing off. Slot 6: same-group off.
// Slot 7: same-group on, spoofing on.
func standardGroups() []groupSpec {
	return []groupSpec{
		group(1, 5, true, false, "a", "b"),
		group(2, 6, false, false, "c", "d"),
		group(3, 7, true, true, "e", "f"),
	}
}

var gwMAC = net.HardwareAddr{0x02, 0x00, 0x0a, 0xc8, 0xff, 0x01}

func ip(s string) net.IP { return net.ParseIP(s).To4() }

func mac6(m net.HardwareAddr) [6]byte { return [6]byte(m) }
func ip4(i net.IP) [4]byte            { return [4]byte(i.To4()) }

// ---- same group --------------------------------------------------------------

func TestSameGroupOn(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a, b := e.VM("a"), e.VM("b")
	e.expectReach(t, "tcp a->b (dynamic ARP)", tcpProbe(a, b, b.IP, 8080, 0))
	e.expectReach(t, "tcp b->a on 22", tcpProbe(b, a, a.IP, 22, 0))
	e.expectReach(t, "udp a->b", udpProbe(a, b, 5353))
	e.expectReach(t, "icmp a->b", pingProbe(a, b.IP, nil))
}

func TestSameGroupOff(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	c, d := e.VM("c"), e.VM("d")
	e.expectBlocked(t, "tcp c->d", "lnt-c", "same-group-denied", tcpProbe(c, d, d.IP, 8080, 0))
	c.neigh(t, d.IP, d.MAC) // past ARP: the IP rule itself
	e.expectBlocked(t, "tcp c->d, static ARP", "lnt-c", "same-group-denied", tcpProbe(c, d, d.IP, 8080, 0))
	e.expectBlocked(t, "icmp c->d", "lnt-c", "same-group-denied", pingProbe(c, d.IP, nil))
}

// Turning the flag off cuts a live connection on its next packet: no
// connection state outlives a policy change.
func TestSameGroupTurnedOff(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a, b := e.VM("a"), e.VM("b")
	ln, err := listenTCP(b, 9000)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := dialTCP(a, b.IP, 9000, 0, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := echo(c, []byte("before"), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	off := standardGroups()
	off[0].sameGroup = false
	if code := e.put(off...); code != http.StatusOK {
		t.Fatalf("PUT: %d", code)
	}
	before := e.drops("lnt-a", "same-group-denied")
	if err := echo(c, []byte("after"), 700*time.Millisecond); err == nil {
		t.Fatal("the established connection survived the policy change")
	}
	if e.drops("lnt-a", "same-group-denied") <= before {
		t.Fatal("same-group-denied did not rise")
	}
}

// Bulk TCP through labnet arrives intact: veth hands labnet 64 KB GSO
// super-frames, which it validates, rebuilds the header for, and forwards.
func TestSameGroupBulkGSO(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a, b := e.VM("a"), e.VM("b")
	payload := make([]byte, 8<<20)
	for i := range payload {
		payload[i] = byte(i * 7)
	}
	want := sha256.Sum256(payload)
	var ln net.Listener
	if err := b.Do(func() (err error) { ln, err = net.Listen("tcp4", "0.0.0.0:9001"); return }); err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan [32]byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- [32]byte{}
			return
		}
		defer c.Close()
		h := sha256.New()
		io.Copy(h, c)
		got <- [32]byte(h.Sum(nil))
	}()
	c, err := dialTCP(a, b.IP, 9001, 0, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := c.Write(payload); err != nil {
		t.Fatal(err)
	}
	c.Close()
	select {
	case h := <-got:
		if h != want {
			t.Fatal("8 MiB transfer arrived corrupted")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("8 MiB transfer did not finish")
	}
	if s := e.status().Ports["lnt-a"]; s.Drops["bad-vnet-hdr"] != 0 {
		t.Fatalf("bad-vnet-hdr drops on a clean transfer: %+v", s)
	}
}

// ---- across groups -----------------------------------------------------------

func TestCrossGroup(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a, c := e.VM("a"), e.VM("c")
	e.expectBlocked(t, "tcp a->c (other group)", "lnt-a", "cross-group-denied", tcpProbe(a, c, c.IP, 3389, 0))
	e.expectBlocked(t, "ping another group's gateway", "lnt-a", "cross-group-denied", pingProbe(a, ip("10.200.6.1"), nil))
	e.expectBlocked(t, "ping a lab address nobody has", "lnt-a", "cross-group-denied", pingProbe(a, ip("10.200.9.9"), nil))
	e.expectBlocked(t, "the internet", "lnt-a", "lab-egress-denied", pingProbe(a, ip("1.1.1.1"), nil))
}

// ---- peering -------------------------------------------------------------------

// Groups 1 and 2 peered: routed both ways, any protocol, regardless of
// allow_same_group; nothing else opens.
func peeredGroups() []groupSpec {
	g := standardGroups()
	g[0].peers, g[1].peers = []int{2}, []int{1}
	return g
}

func TestPeering(t *testing.T) {
	e := start(t, options{}, peeredGroups()...)
	a, c, d, e3 := e.VM("a"), e.VM("c"), e.VM("d"), e.VM("e")
	e.expectReach(t, "tcp a->c", tcpProbe(a, c, c.IP, 8080, 0))
	e.expectReach(t, "tcp c->a", tcpProbe(c, a, a.IP, 8080, 0))
	e.expectReach(t, "udp a->c", udpProbe(a, c, 5353))
	e.expectReach(t, "icmp c->a", pingProbe(c, a.IP, nil))
	e.expectBlocked(t, "c->d: same-group off still holds", "lnt-c", "same-group-denied", tcpProbe(c, d, d.IP, 8080, 0))
	e.expectBlocked(t, "a->peer's gateway", "lnt-a", "cross-group-denied", pingProbe(a, ip("10.200.6.1"), nil))
	e.expectBlocked(t, "a->unpeered group", "lnt-a", "cross-group-denied", tcpProbe(a, e3, e3.IP, 8080, 0))
	e.expectBlocked(t, "unpeered group->a", "lnt-e", "cross-group-denied", tcpProbe(e3, a, a.IP, 8080, 0))
}

// Removing a peering cuts an established connection on its next packet.
func TestPeeringRemoved(t *testing.T) {
	e := start(t, options{}, peeredGroups()...)
	a, c := e.VM("a"), e.VM("c")
	ln, err := listenTCP(c, 9000)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	conn, err := dialTCP(a, c.IP, 9000, 0, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := echo(conn, []byte("before"), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if code := e.put(standardGroups()...); code != http.StatusOK {
		t.Fatalf("PUT: %d", code)
	}
	before := e.drops("lnt-a", "cross-group-denied")
	if err := echo(conn, []byte("after"), 700*time.Millisecond); err == nil {
		t.Fatal("the established connection survived removing the peering")
	}
	if e.drops("lnt-a", "cross-group-denied") <= before {
		t.Fatal("cross-group-denied did not rise")
	}
}

// ---- spoofing, profile flag off ----------------------------------------------

func TestSpoofingOff(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a, b := e.VM("a"), e.VM("b")
	a.neigh(t, b.IP, b.MAC)
	a.neigh(t, a.GW, gwMAC)

	a.addAddr(t, "10.200.5.99/24")
	e.expectBlocked(t, "neighbour address switched", "lnt-a", "spoof-ip", pingProbe(a, b.IP, ip("10.200.5.99")))
	e.expectBlocked(t, "neighbour address routed", "lnt-a", "spoof-ip", pingProbe(a, a.GW, ip("10.200.5.99")))

	a.addAddr(t, "10.200.6.50/24")
	e.expectBlocked(t, "address outside the subnet", "lnt-a", "spoof-ip", pingProbe(a, b.IP, ip("10.200.6.50")))

	frame := func(src [4]byte) []byte {
		return ft.Eth(mac6(b.MAC), mac6(a.MAC), ft.EtherIPv4, ft.IPv4(src, ip4(b.IP), ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)))
	}
	reply := isIPv4From(b.IP)
	e.expectBlocked(t, "the gateway as source", "lnt-a", "spoof-ip", rawProbe(a, reply, frame(ip4(a.GW))))
	e.expectBlocked(t, "the Access address as source", "lnt-a", "spoof-ip", rawProbe(a, reply, frame(ip4(accessIP))))

	wrongMAC := ft.Eth(mac6(b.MAC), ft.MAC("10:66:6a:99:99:99"), ft.EtherIPv4, ft.IPv4(ip4(a.IP), ip4(b.IP), ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)))
	e.expectBlocked(t, "another source MAC", "lnt-a", "spoof-mac", rawProbe(a, reply, wrongMAC))

	poison := ft.Eth(ft.Broadcast, mac6(a.MAC), ft.EtherARP, ft.ARP(2, mac6(a.MAC), ip4(a.GW), ft.Broadcast, ip4(a.GW)))
	e.expectBlocked(t, "ARP poisoning the gateway", "lnt-a", "spoof-arp", func(d time.Duration) error {
		ok, err := sendAndWatchFrom(a, b, d, isARPClaim(a.GW, a.MAC), poison)
		if err != nil {
			return err
		}
		if !ok {
			return errBlocked
		}
		return nil
	})
}

var errBlocked = &net.OpError{Op: "probe", Err: io.EOF}

// ---- spoofing, profile flag on -----------------------------------------------

func TestSpoofingOn(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	ev, f := e.VM("e"), e.VM("f")

	// e takes a second address in its group's /24 and reaches f from it,
	// with ARP for that address answered by e: a classic MITM building block.
	ev.addAddr(t, "10.200.7.99/24")
	e.expectReach(t, "another address of the /24, switched", pingProbe(ev, f.IP, ip("10.200.7.99")))
	e.expectReach(t, "tcp from that address", func(d time.Duration) error {
		ln, err := listenTCP(f, 7000)
		if err != nil {
			return err
		}
		defer ln.Close()
		var c net.Conn
		err = ev.Do(func() (err error) {
			c, err = (&net.Dialer{Timeout: d, LocalAddr: &net.TCPAddr{IP: ip("10.200.7.99")}}).Dial("tcp4", net.JoinHostPort(f.IP.String(), "7000"))
			return err
		})
		if err != nil {
			return err
		}
		defer c.Close()
		return echo(c, []byte("mitm"), d)
	})

	// A gratuitous ARP claiming f's address reaches f's segment.
	claim := ft.Eth(ft.Broadcast, mac6(ev.MAC), ft.EtherARP, ft.ARP(2, mac6(ev.MAC), ip4(f.IP), ft.Broadcast, ip4(f.IP)))
	e.expectReach(t, "ARP claiming a sibling's address", func(d time.Duration) error {
		ok, err := sendAndWatchFrom(ev, f, d, isARPClaim(f.IP, ev.MAC), claim)
		if err != nil {
			return err
		}
		if !ok {
			return errBlocked
		}
		return nil
	})

	// But nothing that leaves the group, and never the gateway.
	ev.neigh(t, ev.GW, gwMAC)
	e.expectBlocked(t, "routed from the extra address", "lnt-e", "spoof-ip", pingProbe(ev, ev.GW, ip("10.200.7.99")))
	gwClaim := ft.Eth(ft.Broadcast, mac6(ev.MAC), ft.EtherARP, ft.ARP(2, mac6(ev.MAC), ip4(ev.GW), ft.Broadcast, ip4(ev.GW)))
	e.expectBlocked(t, "ARP claiming the gateway", "lnt-e", "spoof-arp", func(d time.Duration) error {
		ok, err := sendAndWatchFrom(ev, f, d, isARPClaim(ev.GW, ev.MAC), gwClaim)
		if err != nil {
			return err
		}
		if !ok {
			return errBlocked
		}
		return nil
	})
}

func isARPClaim(addr net.IP, by net.HardwareAddr) func([]byte) bool {
	return func(fr []byte) bool {
		return len(fr) >= 42 && fr[12] == 0x08 && fr[13] == 0x06 &&
			net.HardwareAddr(fr[22:28]).String() == by.String() && net.IP(fr[28:32]).Equal(addr)
	}
}

// Sends from one VM and watches another.
func sendAndWatchFrom(sender, watcher *VM, d time.Duration, match func([]byte) bool, frames ...[]byte) (bool, error) {
	got := make(chan bool, 1)
	errc := make(chan error, 1)
	go func() {
		ok, err := captureRaw(watcher, d, match)
		errc <- err
		got <- ok
	}()
	time.Sleep(50 * time.Millisecond) // let the capture socket bind
	if err := sendRaw(sender, frames...); err != nil {
		return false, err
	}
	if err := <-errc; err != nil {
		return false, err
	}
	return <-got, nil
}

// ---- gateway services --------------------------------------------------------

func TestGateway(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a := e.VM("a")
	arp := ft.Eth(ft.Broadcast, mac6(a.MAC), ft.EtherARP, ft.ARP(1, mac6(a.MAC), ip4(a.IP), [6]byte{}, ip4(a.GW)))
	e.expectReach(t, "ARP for the gateway", rawProbe(a, isARPReplyFrom(a.GW), arp))
	e.expectReach(t, "ping the gateway", pingProbe(a, a.GW, nil))
	e.expectBlocked(t, "tcp to the gateway", "lnt-a", "gateway-denied", tcpProbe(a, a, a.GW, 22, 0))
}

func TestDHCP(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a := e.VM("a")
	h, err := netlink.NewHandleAt(a.ns)
	if err != nil {
		t.Fatal(err)
	}
	eth0, _ := h.LinkByName("eth0")
	addrs, _ := h.AddrList(eth0, netlink.FAMILY_V4)
	for _, addr := range addrs {
		h.AddrDel(eth0, &addr)
	}
	h.Close()

	var lease *nclient4.Lease
	started := time.Now()
	err = a.Do(func() error {
		c, err := nclient4.New("eth0", nclient4.WithTimeout(2*time.Second), nclient4.WithRetry(3))
		if err != nil {
			return err
		}
		defer c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		lease, err = c.Request(ctx)
		return err
	})
	if err != nil {
		t.Fatalf("no lease: %v", err)
	}
	ack := lease.ACK
	switch {
	case !ack.YourIPAddr.Equal(a.IP):
		t.Fatalf("leased %v, want %v", ack.YourIPAddr, a.IP)
	case len(ack.Router()) != 1 || !ack.Router()[0].Equal(a.GW):
		t.Fatalf("router %v", ack.Router())
	case len(ack.DNS()) != 1 || !ack.DNS()[0].Equal(a.GW):
		t.Fatalf("dns %v", ack.DNS())
	case time.Since(started) > 15*time.Second:
		t.Fatalf("lease took %v", time.Since(started))
	}
}

func TestRogueDHCPServer(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a, b := e.VM("a"), e.VM("b")
	offer := ft.Eth(ft.Broadcast, mac6(b.MAC), ft.EtherIPv4, ft.IPv4(ip4(b.IP), [4]byte{255, 255, 255, 255}, ft.ProtoUDP, ft.UDP(67, 68, make([]byte, 300))))
	e.expectBlocked(t, "a VM answering DHCP", "lnt-b", "dhcp-server-denied", func(d time.Duration) error {
		ok, err := sendAndWatchFrom(b, a, d, isIPv4From(b.IP), offer)
		if err != nil {
			return err
		}
		if !ok {
			return errBlocked
		}
		return nil
	})
}

func TestNotIPv4(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a, b := e.VM("a"), e.VM("b")
	for _, c := range []struct {
		name, reason string
		frame        []byte
	}{
		{"ipv6", "not-ipv4", ft.Eth(mac6(b.MAC), mac6(a.MAC), ft.EtherIPv6, make([]byte, 40))},
		{"other ethertype", "not-ipv4", ft.Eth(mac6(b.MAC), mac6(a.MAC), 0x88b5, make([]byte, 40))},
		// The kernel strips the tag before AF_PACKET sees it; labnet reads it
		// from PACKET_AUXDATA.
		{"802.1Q", "vlan-tagged", ft.Eth(mac6(b.MAC), mac6(a.MAC), ft.EtherVLAN, append([]byte{0, 5, 0x08, 0x00}, ft.IPv4(ip4(a.IP), ip4(b.IP), ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil))...))},
	} {
		t.Run(c.name, func(t *testing.T) {
			e.expectBlocked(t, c.name, "lnt-a", c.reason, func(d time.Duration) error {
				ok, err := sendAndWatchFrom(a, b, d, func(f []byte) bool { return len(f) > 6 && net.HardwareAddr(f[6:12]).String() == a.MAC.String() }, c.frame)
				if err != nil {
					return err
				}
				if !ok {
					return errBlocked
				}
				return nil
			})
		})
	}
}

// ---- Access ------------------------------------------------------------------

func TestAccessToVM(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a := e.VM("a")
	e.expectReach(t, "access -> a on the session port", tcpProbe(e.Access, a, a.IP, sessionPort, 0))
	e.expectReach(t, "access pings a", pingProbe(e.Access, a.IP, nil))
	e.expectBlocked(t, "access -> a on 22", accessPort, "access-denied", tcpProbe(e.Access, a, a.IP, 22, 0))
	e.expectBlocked(t, "access -> a udp on the session port", accessPort, "access-denied", udpProbe(e.Access, a, sessionPort))
	e.expectBlocked(t, "access -> an address nobody has", accessPort, "access-denied", tcpProbe(e.Access, a, ip("10.200.5.99"), sessionPort, 0))
}

const accessPort = "labnet-access"

func TestVMToAccess(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a := e.VM("a")
	e.expectBlocked(t, "a -> access on 22", "lnt-a", "access-denied", tcpProbe(a, e.Access, accessIP, 22, 0))
	e.expectBlocked(t, "a -> access from the session port", "lnt-a", "access-denied", tcpProbe(a, e.Access, accessIP, 22, sessionPort))

	// An ACK from the session port passes labnet's stateless rule. The host's
	// conntrack guard must still refuse it: nothing answers.
	ln, err := net.Listen("tcp4", "0.0.0.0:2222") // the test runs in the host namespace
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	a.neigh(t, a.GW, gwMAC)
	ack := ft.Eth(gwMAC6, mac6(a.MAC), ft.EtherIPv4, ft.IPv4(ip4(a.IP), ip4(accessIP), ft.ProtoTCP, ft.TCP(sessionPort, 2222, ft.ACK, nil)))
	syn := ft.Eth(gwMAC6, mac6(a.MAC), ft.EtherIPv4, ft.IPv4(ip4(a.IP), ip4(accessIP), ft.ProtoTCP, ft.TCP(sessionPort, 2222, ft.SYN, nil)))
	answered, err := sendAndWatch(a, 700*time.Millisecond, isIPv4From(accessIP), ack, syn)
	if err != nil {
		t.Fatal(err)
	}
	if answered {
		t.Fatal("the host answered an ACK/SYN from a VM's session port")
	}
}

var gwMAC6 = [6]byte(gwMAC)

// The containers on lab-access (ssh-bridge, vm-web-proxy) reach the VMs'
// session ports and nothing else: not the internet, not a socket on the host.
// The guard does this, not labnet, so the same probes run again without it
// to show they would otherwise get through.
func TestAccessContained(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a := e.VM("a")
	ln, err := net.Listen("tcp4", "0.0.0.0:2223") // the test runs in the host namespace
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	toHost := func(timeout time.Duration) error {
		c, err := dialTCP(e.Access, ip("172.30.0.1"), 2223, 0, timeout)
		if err != nil {
			return err
		}
		defer c.Close()
		return echo(c, []byte("labnet"), timeout)
	}
	toInet := tcpProbe(e.Access, e.Inet, e.Inet.IP, 443, 0)

	e.expectReach(t, "access -> a on the session port", tcpProbe(e.Access, a, a.IP, sessionPort, 0))
	if toInet(500*time.Millisecond) == nil {
		t.Fatal("access reached the internet")
	}
	if toHost(500*time.Millisecond) == nil {
		t.Fatal("access reached a socket on the host")
	}

	if out, err := exec.Command("nft", "delete", "table", "inet", "labnet_guard").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Cleanup(func() { exec.Command("nft", "-f", "../host-guard.nft").Run() })
	e.expectReach(t, "access -> the internet, without the guard", toInet)
	e.expectReach(t, "access -> the host, without the guard", toHost)
}

// ---- the host ----------------------------------------------------------------

// Nothing from a VM reaches the host's own stack: not ARP, not IPv4 to the
// host's addresses. Checked with the nft guard, then with only labnet's tc
// drop. The host is set up to answer if anything did reach it: arp_ignore 0,
// and pings counted in its own ICMP statistics.
func TestHostUnreachable(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a := e.VM("a")
	tap, err := netlink.LinkByName(a.Tap)
	if err != nil {
		t.Fatal(err)
	}
	setSysctl(t, "/proc/sys/net/ipv4/conf/all/arp_ignore", "0", "1")
	setSysctl(t, "/proc/sys/net/ipv4/conf/"+a.Tap+"/arp_ignore", "0", "0")
	hostIP := ip("172.30.0.1")
	hostMAC := [6]byte(tap.Attrs().HardwareAddr)
	arpHost := ft.Eth(ft.Broadcast, mac6(a.MAC), ft.EtherARP, ft.ARP(1, mac6(a.MAC), ip4(a.IP), [6]byte{}, ip4(hostIP)))
	pingHost := ft.Eth(hostMAC, mac6(a.MAC), ft.EtherIPv4, ft.IPv4(ip4(a.IP), ip4(hostIP), ft.ProtoICMP, ft.ICMPEcho(8, 1, 1, nil)))
	check := func(name string) {
		t.Helper()
		before := icmpInEchos(t)
		if ok, err := sendAndWatch(a, 500*time.Millisecond, isARPReplyFrom(hostIP), arpHost); err != nil || ok {
			t.Fatalf("%s: the host answered ARP (%v)", name, err)
		}
		if err := sendRaw(a, pingHost, pingHost, pingHost); err != nil {
			t.Fatal(err)
		}
		time.Sleep(200 * time.Millisecond)
		if after := icmpInEchos(t); after != before {
			t.Fatalf("%s: the host received %d pings from a VM", name, after-before)
		}
	}
	check("with the guard")

	filters, err := netlink.FilterList(tap, netlink.HANDLE_MIN_INGRESS)
	if err != nil || len(filters) == 0 {
		t.Fatalf("no ingress filter on %s: %v", a.Tap, err)
	}
	for _, table := range [][]string{{"arp", "labnet_guard"}, {"inet", "labnet_guard"}} {
		if out, err := exec.Command("nft", "delete", "table", table[0], table[1]).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	t.Cleanup(func() { exec.Command("nft", "-f", "../host-guard.nft").Run() })
	check("with only the tc drop")
}

func setSysctl(t *testing.T, path, value, restore string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.WriteFile(path, []byte(restore), 0) })
}

// The host namespace's Icmp InEchos counter from /proc/net/snmp.
func icmpInEchos(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile("/proc/net/snmp")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "Icmp:" {
			continue
		}
		if names == nil {
			names = f
			continue
		}
		for i, n := range names {
			if n == "InEchos" {
				v, _ := strconv.Atoi(f[i])
				return v
			}
		}
	}
	t.Fatal("no Icmp InEchos in /proc/net/snmp")
	return 0
}

// ---- lifecycle ---------------------------------------------------------------

func TestUnknownTap(t *testing.T) {
	e := start(t, options{}, group(1, 5, true, false, "a"))
	mac, addr := vmAddr(5, 1)
	z, err := newVM("z", mac, addr, ip("10.200.5.1"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(z.destroy)
	time.Sleep(200 * time.Millisecond) // several attach polls
	if _, ok := e.status().Ports["lnt-z"]; ok {
		t.Fatal("a tap not in the policy was attached")
	}
	if err := pingProbe(z, z.GW, nil)(500 * time.Millisecond); err == nil {
		t.Fatal("a tap not in the policy got network")
	}
	if code := e.put(group(1, 5, true, false, "a", "z")); code != http.StatusOK {
		t.Fatalf("PUT: %d", code)
	}
	e.waitAttached("lnt-z")
	e.expectReach(t, "after the PUT", pingProbe(z, z.GW, nil))
}

// incus restart deletes and recreates a tap under the same name.
func TestTapRecreated(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a := e.VM("a")
	old := e.status().Ports["lnt-a"].Ifindex
	a.destroy()
	na, err := newVM("a", a.MAC, a.IP, a.GW)
	if err != nil {
		t.Fatal(err)
	}
	e.vms["a"] = na
	deadline := time.Now().Add(3 * time.Second)
	for e.status().Ports["lnt-a"].Ifindex == old || e.status().Ports["lnt-a"].Ifindex == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the recreated tap was not re-attached")
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.expectReach(t, "after re-attach", pingProbe(na, na.GW, nil))
}

func TestNoPolicyForwardsNothing(t *testing.T) {
	e := start(t, options{noPut: true}, standardGroups()...)
	if s := e.status(); s.Revision != "" || len(s.Ports) != 1 {
		t.Fatalf("status without a policy: %+v", s)
	}
	a, b := e.VM("a"), e.VM("b")
	if err := pingProbe(a, b.IP, nil)(500 * time.Millisecond); err == nil {
		t.Fatal("forwarded without a policy")
	}
}

func TestBadPolicyKeepsTheOld(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a, b := e.VM("a"), e.VM("b")
	rev := e.status().Revision
	for name, body := range map[string][]byte{
		"malformed":       []byte(`{"version":1,`),
		"ip outside slot": []byte(`{"version":1,"generation":99,"groups":[{"id":1,"slot":5,"allow_same_group":true,"allow_spoofing":false,"vms":[{"id":1,"tap":"lnt-a","mac":"10:66:6a:00:05:00","ipv4":"10.200.6.10","session_ports":[]}]}]}`),
		"host interface":  []byte(`{"version":1,"generation":99,"groups":[{"id":1,"slot":5,"allow_same_group":true,"allow_spoofing":false,"vms":[{"id":1,"tap":"eth0","mac":"10:66:6a:00:05:00","ipv4":"10.200.5.10","session_ports":[]}]}]}`),
	} {
		if code := e.putRaw(body); code != http.StatusBadRequest {
			t.Fatalf("%s: got %d, want 400", name, code)
		}
	}
	if code := e.putRaw(snapshot(e.gen-1, standardGroups())); code != http.StatusConflict {
		t.Fatalf("older generation: got %d, want 409", code)
	}
	if got := e.status().Revision; got != rev {
		t.Fatalf("revision changed from %s to %s", rev, got)
	}
	e.expectReach(t, "the old policy still forwards", pingProbe(a, b.IP, nil))
}

func TestRestartLoadsSavedPolicy(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	rev := e.status().Revision
	e.restart()
	if got := e.status().Revision; got != rev {
		t.Fatalf("after restart: revision %q, want %q", got, rev)
	}
	e.waitAttached(e.taps()...)
	a, b := e.VM("a"), e.VM("b")
	e.expectReach(t, "after restart, without a PUT", pingProbe(a, b.IP, nil))
	e.expectReach(t, "access after restart", tcpProbe(e.Access, a, a.IP, sessionPort, 0))
}

func TestRateLimit(t *testing.T) {
	e := start(t, options{ratePPS: 500}, standardGroups()...)
	a, b := e.VM("a"), e.VM("b")
	ev, f := e.VM("e"), e.VM("f")
	flood := make([][]byte, 20000)
	frame := ft.Eth(mac6(b.MAC), mac6(a.MAC), ft.EtherIPv4, ft.IPv4(ip4(a.IP), ip4(b.IP), ft.ProtoUDP, ft.UDP(9, 9, make([]byte, 32))))
	for i := range flood {
		flood[i] = frame
	}
	done := make(chan error, 1)
	go func() { done <- sendRaw(a, flood...) }()
	e.expectReach(t, "another port during the flood", pingProbe(ev, f.IP, nil))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if e.drops("lnt-a", "rate-limited") == 0 {
		t.Fatal("a 20000-frame flood was not rate limited")
	}
}

// With labnet stopped, labnet-access and its route are gone and the
// unreachable route stops anything to 10.200/16 from leaving another way.
func TestStoppedLabnetLeaksNothing(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a := e.VM("a")
	e.stopLabnet()
	if _, err := netlink.LinkByName(accessPort); err == nil {
		t.Fatal("labnet-access survived labnet")
	}
	if err := tcpProbe(e.Access, a, a.IP, sessionPort, 0)(500 * time.Millisecond); err == nil {
		t.Fatal("access reached a VM with labnet stopped")
	}
	routes, err := netlink.RouteGet(a.IP)
	if err == nil && len(routes) > 0 && routes[0].LinkIndex != 0 {
		t.Fatalf("10.200/16 routes through ifindex %d with labnet stopped", routes[0].LinkIndex)
	}
}

// systemd-udevd (MACAddressPolicy=persistent) replaces a new interface's MAC
// moments after labnet creates labnet-access. Replies must follow the host's
// current MAC, not the one labnet saw at creation.
func TestAccessHostMACChanges(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	a := e.VM("a")
	e.expectReach(t, "access -> a before the change", tcpProbe(e.Access, a, a.IP, sessionPort, 0))
	l, err := netlink.LinkByName(accessPort)
	if err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetHardwareAddr(l, net.HardwareAddr{0x02, 0x42, 0x13, 0x37, 0x00, 0x01}); err != nil {
		t.Fatal(err)
	}
	e.expectReach(t, "access -> a after the host's MAC changed", tcpProbe(e.Access, a, a.IP, sessionPort, 0))
	e.expectReach(t, "access pings a after the change", pingProbe(e.Access, a.IP, nil))
}

// A TAP labnet does not switch (another name, not in the policy) is still
// closed to the host: Incus lets the lab project's certificate create a p2p
// NIC with any name, or a routed one. A TUN device is not a VM NIC and is
// left alone.
func TestForeignTapSealed(t *testing.T) {
	e := start(t, options{}, standardGroups()...)
	add := func(name string, mode netlink.TuntapMode) netlink.Link {
		t.Helper()
		l := &netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: name}, Mode: mode}
		if err := netlink.LinkAdd(l); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { netlink.LinkDel(l) })
		link, err := netlink.LinkByName(name)
		if err != nil {
			t.Fatal(err)
		}
		return link
	}
	sealed := func(l netlink.Link) bool {
		filters, _ := netlink.FilterList(l, netlink.HANDLE_MIN_INGRESS)
		for _, f := range filters {
			if m, ok := f.(*netlink.MatchAll); ok && f.Attrs().Priority == 1 && len(m.Actions) == 1 {
				if g, ok := m.Actions[0].(*netlink.GenericAction); ok && g.Attrs().Action == netlink.TC_ACT_SHOT {
					return true
				}
			}
		}
		return false
	}
	tap := add("eth9", netlink.TUNTAP_MODE_TAP)
	tun := add("tun9", netlink.TUNTAP_MODE_TUN)
	for deadline := time.Now().Add(2 * time.Second); !sealed(tap); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a TAP outside the policy did not get the ingress drop")
		}
	}
	time.Sleep(200 * time.Millisecond) // several attach rounds
	if sealed(tun) {
		t.Fatal("a TUN device got the ingress drop")
	}
	if _, ok := e.status().Ports["eth9"]; ok {
		t.Fatal("labnet attached to a TAP that is not in the policy")
	}
}
