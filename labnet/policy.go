package labnet

// The policy snapshot: the whole lab network as the backend sees it, pushed
// in full on every change. It is validated completely before it replaces the
// live one, saved to disk before it goes live, and swapped atomically, so the
// forwarding goroutines only ever see one complete policy.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	policyVersion   = 1
	maxPolicyBytes  = 4 << 20
	maxSessionPorts = 4
	accessSlot      = 255
	maxDomains      = 500
)

var (
	tapName  = regexp.MustCompile(`^lnt-[a-z0-9]{1,11}$`)
	dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Wire format, version 1. Unknown fields are rejected so a misspelt flag can
// never be read silently as false.
type wirePolicy struct {
	Version    int           `json:"version"`
	Generation int64         `json:"generation"`
	Groups     []wireGroup   `json:"groups"`
	Peerings   []wirePeering `json:"peerings"` // undirected; missing means none
}

type wirePeering struct {
	A int64 `json:"group_a_id"`
	B int64 `json:"group_b_id"`
}

type wireGroup struct {
	ID             int64        `json:"id"`
	Slot           int          `json:"slot"`
	AllowSameGroup bool         `json:"allow_same_group"`
	AllowSpoofing  bool         `json:"allow_spoofing"`
	AllowedDomains []wireDomain `json:"allowed_domains"` // missing means no web access
	VMs            []wireVM     `json:"vms"`
}

type wireDomain struct {
	Domain            string `json:"domain"`
	IncludeSubdomains bool   `json:"include_subdomains"`
}

type wireVM struct {
	ID           int64  `json:"id"`
	Tap          string `json:"tap"`
	MAC          string `json:"mac"`
	IPv4         string `json:"ipv4"`
	SessionPorts []int  `json:"session_ports"`
}

// A validated policy. Nothing in it changes after parsePolicy returns.
type Policy struct {
	Generation int64
	Revision   string // hex SHA-256 of Raw
	Raw        []byte
	Groups     []*Group
	ByTap      map[string]*VM
	ByIP       map[[4]byte]*VM
}

type Group struct {
	ID             int64
	Slot           uint8
	Gateway        [4]byte
	AllowSameGroup bool
	AllowSpoofing  bool
	Domains        map[string]bool // allowlisted name -> subdomains included
	Peers          map[int64]bool  // group IDs this group may route to
	VMs            []*VM
	ByMAC          map[[6]byte]*VM
}

type VM struct {
	ID    int64
	Tap   string
	MAC   [6]byte
	IP    [4]byte
	Ports []uint16
	Group *Group
}

func parsePolicy(raw []byte) (*Policy, error) {
	var w wirePolicy
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&w); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if dec.More() {
		return nil, errors.New("decode: trailing data after the policy")
	}
	if w.Version != policyVersion {
		return nil, fmt.Errorf("version %d, want %d", w.Version, policyVersion)
	}
	if w.Generation < 0 {
		return nil, errors.New("generation is negative")
	}
	sum := sha256.Sum256(raw)
	p := &Policy{
		Generation: w.Generation,
		Revision:   hex.EncodeToString(sum[:]),
		Raw:        raw,
		ByTap:      map[string]*VM{},
		ByIP:       map[[4]byte]*VM{},
	}
	groupIDs, slots, macs := map[int64]bool{}, map[int]bool{}, map[[6]byte]bool{}
	for gi, wg := range w.Groups {
		where := fmt.Sprintf("groups[%d]", gi)
		if groupIDs[wg.ID] {
			return nil, fmt.Errorf("%s: duplicate id %d", where, wg.ID)
		}
		if wg.Slot < 0 || wg.Slot >= accessSlot || slots[wg.Slot] {
			return nil, fmt.Errorf("%s: slot %d is out of range 0..254 or used twice", where, wg.Slot)
		}
		groupIDs[wg.ID], slots[wg.Slot] = true, true
		g := &Group{
			ID:             wg.ID,
			Slot:           uint8(wg.Slot),
			Gateway:        [4]byte{10, 200, uint8(wg.Slot), 1},
			AllowSameGroup: wg.AllowSameGroup,
			AllowSpoofing:  wg.AllowSpoofing,
			Domains:        map[string]bool{},
			Peers:          map[int64]bool{},
			ByMAC:          map[[6]byte]*VM{},
		}
		if len(wg.AllowedDomains) > maxDomains {
			return nil, fmt.Errorf("%s: %d allowed domains, at most %d", where, len(wg.AllowedDomains), maxDomains)
		}
		for di, d := range wg.AllowedDomains {
			if !validName(d.Domain) {
				return nil, fmt.Errorf("%s.allowed_domains[%d]: %q is not a lower-case host name", where, di, d.Domain)
			}
			if _, dup := g.Domains[d.Domain]; dup {
				return nil, fmt.Errorf("%s.allowed_domains[%d]: %s listed twice", where, di, d.Domain)
			}
			g.Domains[d.Domain] = d.IncludeSubdomains
		}
		for vi, wv := range wg.VMs {
			vm, err := parseVM(g, wv)
			if err != nil {
				return nil, fmt.Errorf("%s.vms[%d]: %w", where, vi, err)
			}
			switch {
			case p.ByTap[vm.Tap] != nil:
				return nil, fmt.Errorf("%s.vms[%d]: tap %s used twice", where, vi, vm.Tap)
			case macs[vm.MAC]:
				return nil, fmt.Errorf("%s.vms[%d]: mac %s used twice", where, vi, wv.MAC)
			case p.ByIP[vm.IP] != nil:
				return nil, fmt.Errorf("%s.vms[%d]: ipv4 %s used twice", where, vi, wv.IPv4)
			}
			macs[vm.MAC] = true
			p.ByTap[vm.Tap], p.ByIP[vm.IP], g.ByMAC[vm.MAC] = vm, vm, vm
			g.VMs = append(g.VMs, vm)
		}
		p.Groups = append(p.Groups, g)
	}
	byID := map[int64]*Group{}
	for _, g := range p.Groups {
		byID[g.ID] = g
	}
	for i, wp := range w.Peerings {
		a, b := byID[wp.A], byID[wp.B]
		switch {
		case a == nil || b == nil:
			return nil, fmt.Errorf("peerings[%d]: unknown group", i)
		case a == b:
			return nil, fmt.Errorf("peerings[%d]: group %d peered with itself", i, wp.A)
		case a.Peers[b.ID]:
			return nil, fmt.Errorf("peerings[%d]: groups %d and %d peered twice", i, wp.A, wp.B)
		}
		a.Peers[b.ID], b.Peers[a.ID] = true, true
	}
	return p, nil
}

// A host name as the allowlist stores it, and the only kind the proxy will
// look up: lower case, at least two labels, letters, digits and inner
// hyphens, and a last label that is not all digits (so never an IPv4
// address). The same rules as the backend's allowlist validation.
func validName(s string) bool {
	if len(s) > 253 {
		return false
	}
	labels := strings.Split(s, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !dnsLabel.MatchString(l) {
			return false
		}
	}
	return strings.Trim(labels[len(labels)-1], "0123456789") != ""
}

// Whether the group's allowlist covers name, like Squid's dstdomain: an
// entry matches itself, and with subdomains also every name ending in
// "."+entry. Matching walks dot boundaries, so evilexample.com never matches
// example.com.
func (g *Group) allows(name string) bool {
	if _, ok := g.Domains[name]; ok {
		return true
	}
	for i := strings.IndexByte(name, '.'); i >= 0; i = strings.IndexByte(name, '.') {
		name = name[i+1:]
		if g.Domains[name] {
			return true
		}
	}
	return false
}

func parseVM(g *Group, w wireVM) (*VM, error) {
	vm := &VM{ID: w.ID, Tap: w.Tap, Group: g}
	if !tapName.MatchString(w.Tap) {
		return nil, fmt.Errorf("tap %q does not match %s", w.Tap, tapName)
	}
	hw, err := net.ParseMAC(w.MAC)
	if err != nil || len(hw) != 6 {
		return nil, fmt.Errorf("mac %q is not an Ethernet address", w.MAC)
	}
	copy(vm.MAC[:], hw)
	if vm.MAC[0]&1 != 0 || vm.MAC == [6]byte{} || vm.MAC == gwMAC {
		return nil, fmt.Errorf("mac %s is multicast, zero or the gateway's", w.MAC)
	}
	ip, err := netip.ParseAddr(w.IPv4)
	if err != nil || !ip.Is4() {
		return nil, fmt.Errorf("ipv4 %q is not an IPv4 address", w.IPv4)
	}
	vm.IP = ip.As4()
	if vm.IP[0] != 10 || vm.IP[1] != 200 || vm.IP[2] != g.Slot || vm.IP[3] < 2 || vm.IP[3] > 254 {
		return nil, fmt.Errorf("ipv4 %s is not a host address in 10.200.%d.2-254", w.IPv4, g.Slot)
	}
	if len(w.SessionPorts) > maxSessionPorts {
		return nil, fmt.Errorf("%d session ports, at most %d", len(w.SessionPorts), maxSessionPorts)
	}
	for _, port := range w.SessionPorts {
		if port < 1 || port > 65535 {
			return nil, fmt.Errorf("session port %d is out of range", port)
		}
		vm.Ports = append(vm.Ports, uint16(port))
	}
	return vm, nil
}

// The VM with this address, or nil; safe on a nil policy.
func (p *Policy) vmAt(ip [4]byte) *VM {
	if p == nil {
		return nil
	}
	return p.ByIP[ip]
}

func (vm *VM) hasPort(port uint16) bool {
	for _, p := range vm.Ports {
		if p == port {
			return true
		}
	}
	return false
}

// Holds the live policy and its saved copy. A nil policy forwards nothing.
type store struct {
	path string
	mu   sync.Mutex // serialises put
	cur  atomic.Pointer[Policy]
}

var (
	errStale   = errors.New("generation is older than the live policy")
	errInvalid = errors.New("invalid policy")
)

// Replaces the live policy. The new one is saved before it goes live, so a
// restart can never fall back behind a policy that was acknowledged.
func (s *store) put(raw []byte) (*Policy, error) {
	p, err := parsePolicy(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalid, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur := s.cur.Load(); cur != nil {
		if cur.Revision == p.Revision {
			return cur, nil
		}
		if p.Generation <= cur.Generation {
			return nil, fmt.Errorf("%w: %d <= %d", errStale, p.Generation, cur.Generation)
		}
	}
	if err := writeFileSync(s.path, raw); err != nil {
		return nil, err
	}
	s.cur.Store(p)
	return p, nil
}

// Loads the saved policy, if any. A missing file is not an error; an invalid
// one is, and leaves labnet forwarding nothing until the backend pushes.
func (s *store) load() error {
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	p, err := parsePolicy(raw)
	if err != nil {
		return fmt.Errorf("saved policy %s: %w", s.path, err)
	}
	s.cur.Store(p)
	return nil
}

// Writes a file so that after a crash it holds either the old or the new
// contents: temp file, fsync, rename, fsync of the directory.
func writeFileSync(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".policy-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
