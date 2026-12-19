// Package nstest proves labnet's isolation rows end to end: real sockets,
// real kernels, one network namespace per simulated VM, no root.
//
// TestMain re-runs the test binary in a new user and network namespace. That
// namespace plays the host: labnet runs there in-process, host-guard.nft is
// loaded there, and every VM is a further namespace joined to it by a veth
// pair whose host end is named lnt-<vm>, the way Incus names taps. Access is
// one more namespace standing in for the lab-access Docker network: its host
// end is named br-lab-access, so the guard's forward and masquerade rules
// carry its traffic exactly as in production.
//
//	go test ./nstest/            runs the suite (needs unprivileged user namespaces and nft)
//	go test -short ./...         skips it
//	LABNET_REQUIRE_NETNS=1       turns a skip into a failure (CI)
package nstest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"virtuallab.knf.vu.lt/labnet"
)

const childEnv = "LABNET_NSTEST_CHILD"

var skipReason string

func TestMain(m *testing.M) {
	flag.Parse()
	switch {
	case testing.Short():
		skipReason = "-short"
	case os.Getenv(childEnv) == "1":
		skipReason = setupHost()
	default:
		cmd := exec.Command(os.Args[0], os.Args[1:]...)
		cmd.Env = append(os.Environ(), childEnv+"=1")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		}
		err := cmd.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.ExitCode())
		}
		if err == nil {
			os.Exit(0)
		}
		skipReason = "user namespaces unavailable: " + err.Error() +
			" (Ubuntu: sysctl kernel.apparmor_restrict_unprivileged_userns=0)"
	}
	if skipReason != "" && skipReason != "-short" && os.Getenv("LABNET_REQUIRE_NETNS") == "1" {
		fmt.Fprintln(os.Stderr, "LABNET_REQUIRE_NETNS=1, but the namespace suite cannot run:", skipReason)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// Prepares the host namespace once. A non-empty result is the skip reason.
func setupHost() string {
	if _, err := exec.LookPath("nft"); err != nil {
		return "nft not found: the suite loads host-guard.nft"
	}
	lo, err := netlink.LinkByName("lo")
	if err != nil {
		return err.Error()
	}
	if err := netlink.LinkSetUp(lo); err != nil {
		return "cannot configure the namespace: " + err.Error()
	}
	for path, value := range map[string]string{
		"/proc/sys/net/ipv4/ip_forward":                  "1",
		"/proc/sys/net/ipv6/conf/all/disable_ipv6":       "1",
		"/proc/sys/net/ipv6/conf/default/disable_ipv6":   "1",
		"/proc/sys/net/ipv4/conf/all/arp_ignore":         "1",
		"/proc/sys/net/ipv4/conf/all/arp_announce":       "2",
		"/proc/sys/net/netfilter/nf_conntrack_tcp_loose": "1",
	} {
		if err := os.WriteFile(path, []byte(value), 0); err != nil && !strings.Contains(path, "conntrack") {
			return "sysctl " + path + ": " + err.Error()
		}
	}
	if out, err := exec.Command("nft", "-f", "../host-guard.nft").CombinedOutput(); err != nil {
		return "loading host-guard.nft: " + err.Error() + ": " + string(out)
	}
	// As the installer will: lab addresses never take any other route.
	unreachable := &netlink.Route{Dst: mustCIDR("10.200.0.0/16"), Type: unix.RTN_UNREACHABLE, Priority: 4000}
	if err := netlink.RouteAdd(unreachable); err != nil {
		return "unreachable route: " + err.Error()
	}
	return ""
}

func mustCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

// ---- topology --------------------------------------------------------------

type groupSpec struct {
	id, slot            int
	sameGroup, spoofing bool
	vms                 []string
	peers               []int           // group ids this group is peered with
	domains             map[string]bool // allowlist: name -> include subdomains
}

func group(id, slot int, sameGroup, spoofing bool, vms ...string) groupSpec {
	return groupSpec{id: id, slot: slot, sameGroup: sameGroup, spoofing: spoofing, vms: vms}
}

// A simulated VM: its own network namespace, eth0 inside, lnt-<name> outside.
// VM i of a group in slot s is 10.200.s.(10+i), MAC 10:66:6a:00:s:i, and its
// session port is 3389.
type VM struct {
	Name string
	Tap  string
	MAC  net.HardwareAddr
	IP   net.IP
	GW   net.IP
	ns   netns.NsHandle
}

const sessionPort = 3389

var accessIP = net.IPv4(10, 200, 255, 2).To4()

func vmAddr(slot, i int) (net.HardwareAddr, net.IP) {
	return net.HardwareAddr{0x10, 0x66, 0x6a, 0x00, byte(slot), byte(i)}, net.IPv4(10, 200, byte(slot), byte(10+i)).To4()
}

// Creates a namespace without leaving the calling thread in it.
func newNS() (netns.NsHandle, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	orig, err := netns.Get()
	if err != nil {
		return 0, err
	}
	defer orig.Close()
	ns, err := netns.New()
	if err != nil {
		return 0, err
	}
	// While still inside: no IPv6 on anything created in this namespace.
	os.WriteFile("/proc/sys/net/ipv6/conf/default/disable_ipv6", []byte("1"), 0)
	os.WriteFile("/proc/sys/net/ipv6/conf/all/disable_ipv6", []byte("1"), 0)
	if err := netns.Set(orig); err != nil {
		return 0, err
	}
	return ns, nil
}

// Runs fn with the calling goroutine's thread inside the namespace. Sockets
// created in fn keep the namespace afterwards. fn must use IP literals only.
func inNS(ns netns.NsHandle, fn func() error) error {
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		orig, err := netns.Get()
		if err != nil {
			errc <- err
			return
		}
		defer orig.Close()
		if err := netns.Set(ns); err != nil {
			errc <- err
			return
		}
		errc <- fn()
		if netns.Set(orig) == nil {
			runtime.UnlockOSThread()
		} // otherwise the thread stays locked and the runtime discards it
	}()
	return <-errc
}

func (vm *VM) Do(fn func() error) error { return inNS(vm.ns, fn) }

// Creates the namespace and veth pair for one VM, eth0 up with its address
// and a default route through the gateway.
func newVM(name string, mac net.HardwareAddr, ip, gw net.IP) (*VM, error) {
	ns, err := newNS()
	if err != nil {
		return nil, err
	}
	vm := &VM{Name: name, Tap: "lnt-" + name, MAC: mac, IP: ip, GW: gw, ns: ns}
	veth := &netlink.Veth{
		LinkAttrs:        netlink.LinkAttrs{Name: vm.Tap, MTU: 1500},
		PeerName:         "eth0",
		PeerHardwareAddr: mac,
		PeerNamespace:    netlink.NsFd(ns),
	}
	if err := netlink.LinkAdd(veth); err != nil {
		ns.Close()
		return nil, fmt.Errorf("veth %s: %w", vm.Tap, err)
	}
	host, err := netlink.LinkByName(vm.Tap)
	if err == nil {
		err = netlink.LinkSetUp(host)
	}
	if err == nil {
		err = vm.configure(ip != nil)
	}
	if err != nil {
		vm.destroy()
		return nil, err
	}
	return vm, nil
}

func (vm *VM) configure(withAddress bool) error {
	h, err := netlink.NewHandleAt(vm.ns)
	if err != nil {
		return err
	}
	defer h.Close()
	for _, name := range []string{"lo", "eth0"} {
		l, err := h.LinkByName(name)
		if err != nil {
			return err
		}
		if err := h.LinkSetUp(l); err != nil {
			return err
		}
	}
	if !withAddress {
		return nil
	}
	eth0, _ := h.LinkByName("eth0")
	if err := h.AddrAdd(eth0, &netlink.Addr{IPNet: &net.IPNet{IP: vm.IP, Mask: net.CIDRMask(24, 32)}}); err != nil {
		return err
	}
	return h.RouteAdd(&netlink.Route{LinkIndex: eth0.Attrs().Index, Gw: vm.GW})
}

func (vm *VM) destroy() {
	if l, err := netlink.LinkByName(vm.Tap); err == nil {
		netlink.LinkDel(l) // synchronous: the name is free for the next test
	}
	vm.ns.Close()
}

// Adds an address to eth0, as a student would with `ip addr add`.
func (vm *VM) addAddr(t *testing.T, cidr string) {
	t.Helper()
	h, err := netlink.NewHandleAt(vm.ns)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	ip, n, _ := net.ParseCIDR(cidr)
	eth0, _ := h.LinkByName("eth0")
	if err := h.AddrAdd(eth0, &netlink.Addr{IPNet: &net.IPNet{IP: ip, Mask: n.Mask}}); err != nil {
		t.Fatal(err)
	}
}

// Pins a neighbour entry, so a probe exercises the IP rule and not ARP.
func (vm *VM) neigh(t *testing.T, ip net.IP, mac net.HardwareAddr) {
	t.Helper()
	h, err := netlink.NewHandleAt(vm.ns)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	eth0, _ := h.LinkByName("eth0")
	if err := h.NeighSet(&netlink.Neigh{LinkIndex: eth0.Attrs().Index, IP: ip, HardwareAddr: mac, State: netlink.NUD_PERMANENT}); err != nil {
		t.Fatal(err)
	}
}

// ---- the environment ---------------------------------------------------------

type options struct {
	ratePPS int
	noPut   bool // start labnet without pushing a policy
}

type Env struct {
	t      *testing.T
	dir    string
	opts   options
	groups []groupSpec
	gen    int64
	vms    map[string]*VM
	Access *VM
	Inet   *VM // a stand-in for the internet, behind the host's uplink0
	client *http.Client
	stop   func()
	logs   *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func start(t *testing.T, opts options, groups ...groupSpec) *Env {
	t.Helper()
	if skipReason != "" {
		t.Skip(skipReason)
	}
	// Unix socket paths are limited to 108 bytes; t.TempDir can be longer.
	dir, err := os.MkdirTemp("", "ln")
	if err != nil {
		t.Fatal(err)
	}
	e := &Env{t: t, dir: dir, opts: opts, groups: groups, vms: map[string]*VM{}, logs: &syncBuffer{}}
	t.Cleanup(func() {
		e.stopLabnet()
		for _, vm := range e.vms {
			vm.destroy()
		}
		for _, peer := range []*VM{e.Access, e.Inet} {
			if peer != nil {
				peer.destroy()
			}
		}
		os.RemoveAll(dir)
		if t.Failed() {
			t.Logf("labnet log:\n%s", e.logs.String())
		}
	})
	e.client = &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", e.dir+"/api.sock")
		}},
	}
	for _, g := range groups {
		gw := net.IPv4(10, 200, byte(g.slot), 1).To4()
		for i, name := range g.vms {
			mac, ip := vmAddr(g.slot, i)
			vm, err := newVM(name, mac, ip, gw)
			if err != nil {
				t.Fatal(err)
			}
			e.vms[name] = vm
		}
	}
	e.Access = e.hostPeer("access", "br-lab-access", "172.30.0")
	e.Inet = e.hostPeer("inet", "uplink0", "198.51.100") // TEST-NET-2: public as far as labnet knows
	e.startLabnet()
	if !opts.noPut {
		if code := e.put(groups...); code != http.StatusOK {
			t.Fatalf("PUT /policy: %d", code)
		}
		e.waitAttached(e.taps()...)
	}
	return e
}

// A namespace at <net>.2 behind a host interface at <net>.1: the Access
// stand-in behind br-lab-access, and the internet behind uplink0.
func (e *Env) hostPeer(name, hostIf, prefix string) *VM {
	e.t.Helper()
	ns, err := newNS()
	if err != nil {
		e.t.Fatal(err)
	}
	acc := &VM{Name: name, Tap: hostIf, IP: net.ParseIP(prefix + ".2").To4(), GW: net.ParseIP(prefix + ".1").To4(), ns: ns}
	veth := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: acc.Tap}, PeerName: "eth0", PeerNamespace: netlink.NsFd(ns)}
	if err := netlink.LinkAdd(veth); err != nil {
		e.t.Fatal(err)
	}
	host, _ := netlink.LinkByName(acc.Tap)
	if err := netlink.AddrAdd(host, &netlink.Addr{IPNet: &net.IPNet{IP: acc.GW, Mask: net.CIDRMask(24, 32)}}); err != nil {
		e.t.Fatal(err)
	}
	if err := netlink.LinkSetUp(host); err != nil {
		e.t.Fatal(err)
	}
	if err := acc.configure(true); err != nil {
		e.t.Fatal(err)
	}
	return acc
}

func (e *Env) startLabnet() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	cfg := labnet.Config{
		Socket:       e.dir + "/api.sock",
		State:        e.dir + "/policy.json",
		RatePPS:      e.opts.ratePPS,
		PollInterval: 50 * time.Millisecond,
		AllowVeth:    true,
		UpstreamDNS:  netip.MustParseAddrPort("198.51.100.2:53"),
		Log:          slog.New(slog.NewTextHandler(e.logs, nil)),
	}
	go func() { done <- labnet.Run(ctx, cfg) }()
	e.stop = func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				e.t.Errorf("labnet.Run: %v", err)
			}
		case <-time.After(5 * time.Second):
			e.t.Error("labnet.Run did not return within 5 s of cancellation")
		}
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		if resp, err := e.client.Get("http://labnet/status"); err == nil {
			resp.Body.Close()
			return
		}
		select {
		case err := <-done:
			e.t.Fatalf("labnet.Run exited: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			e.t.Fatal("labnet's API did not come up")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *Env) stopLabnet() {
	if e.stop != nil {
		e.stop()
		e.stop = nil
	}
}

func (e *Env) restart() {
	e.stopLabnet()
	e.startLabnet()
}

func (e *Env) VM(name string) *VM { return e.vms[name] }

func (e *Env) taps() []string {
	var taps []string
	for _, g := range e.groups {
		for _, name := range g.vms {
			taps = append(taps, "lnt-"+name)
		}
	}
	return taps
}

// Pushes a policy built from groups with the next generation number.
func (e *Env) put(groups ...groupSpec) int {
	e.gen++
	return e.putRaw(snapshot(e.gen, groups))
}

func (e *Env) putRaw(body []byte) int {
	req, _ := http.NewRequest(http.MethodPut, "http://labnet/policy", bytes.NewReader(body))
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func snapshot(gen int64, groups []groupSpec) []byte {
	type vm struct {
		ID           int    `json:"id"`
		Tap          string `json:"tap"`
		MAC          string `json:"mac"`
		IPv4         string `json:"ipv4"`
		SessionPorts []int  `json:"session_ports"`
	}
	type domain struct {
		Domain            string `json:"domain"`
		IncludeSubdomains bool   `json:"include_subdomains"`
	}
	type grp struct {
		ID             int      `json:"id"`
		Slot           int      `json:"slot"`
		AllowSameGroup bool     `json:"allow_same_group"`
		AllowSpoofing  bool     `json:"allow_spoofing"`
		AllowedDomains []domain `json:"allowed_domains"`
		VMs            []vm     `json:"vms"`
	}
	type peering struct {
		A int `json:"group_a_id"`
		B int `json:"group_b_id"`
	}
	doc := struct {
		Version    int       `json:"version"`
		Generation int64     `json:"generation"`
		Groups     []grp     `json:"groups"`
		Peerings   []peering `json:"peerings"`
	}{Version: 1, Generation: gen, Groups: []grp{}, Peerings: []peering{}}
	id := 100
	for _, g := range groups {
		out := grp{ID: g.id, Slot: g.slot, AllowSameGroup: g.sameGroup, AllowSpoofing: g.spoofing, AllowedDomains: []domain{}, VMs: []vm{}}
		for name, sub := range g.domains {
			out.AllowedDomains = append(out.AllowedDomains, domain{name, sub})
		}
		for _, p := range g.peers {
			if g.id < p { // each pair once
				doc.Peerings = append(doc.Peerings, peering{g.id, p})
			}
		}
		for i, name := range g.vms {
			mac, ip := vmAddr(g.slot, i)
			id++
			out.VMs = append(out.VMs, vm{ID: id, Tap: "lnt-" + name, MAC: mac.String(), IPv4: ip.String(), SessionPorts: []int{sessionPort}})
		}
		doc.Groups = append(doc.Groups, out)
	}
	b, _ := json.Marshal(doc)
	return b
}

func (e *Env) status() labnet.Status {
	e.t.Helper()
	resp, err := e.client.Get("http://labnet/status")
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var s labnet.Status
	if err := json.NewDecoder(resp.Body).Decode(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *Env) drops(port, reason string) uint64 { return e.status().Ports[port].Drops[reason] }

// Waits until every tap is attached; never sleeps a fixed time.
func (e *Env) waitAttached(taps ...string) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s := e.status()
		missing := ""
		for _, tap := range taps {
			if _, ok := s.Ports[tap]; !ok {
				missing = tap
			}
		}
		if missing == "" {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s was not attached within 5 s", missing)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ---- assertions --------------------------------------------------------------

// A probe that succeeded must have; a blocked probe must fail AND the drop
// counter for the expected reason must rise, so a pass always proves that
// the rule under test did the blocking.
func (e *Env) expectReach(t *testing.T, what string, probe func(timeout time.Duration) error) {
	t.Helper()
	if err := probe(2 * time.Second); err != nil {
		t.Fatalf("%s: want reachable, got %v", what, err)
	}
}

func (e *Env) expectBlocked(t *testing.T, what, port, reason string, probe func(timeout time.Duration) error) {
	t.Helper()
	before := e.drops(port, reason)
	if err := probe(500 * time.Millisecond); err == nil {
		t.Fatalf("%s: want blocked, but it got through", what)
	}
	if after := e.drops(port, reason); after <= before {
		t.Fatalf("%s: blocked, but %s on %s did not rise (%d -> %d); status %+v", what, reason, port, before, after, e.status().Ports[port])
	}
}
