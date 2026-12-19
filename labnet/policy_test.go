package labnet

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The snapshot contract with the backend: backend/test/labnet-snapshot.test.ts
// builds this exact document from database rows.
func TestGoldenSnapshot(t *testing.T) {
	raw, err := os.ReadFile("testdata/snapshot.json")
	if err != nil {
		t.Fatal(err)
	}
	p, err := parsePolicy(raw)
	if err != nil {
		t.Fatal(err)
	}
	vm := p.ByTap["lnt-8d"]
	if p.Generation != 4711 || vm == nil || vm.IP != [4]byte{10, 200, 5, 25} || !vm.hasPort(22) || vm.Group.Gateway != [4]byte{10, 200, 5, 1} {
		t.Fatalf("parsed %+v", p)
	}
	g := vm.Group
	if !g.allows("deb.debian.org") || g.allows("security.deb.debian.org") || !g.allows("http.kali.org") || !g.Peers[13] || !p.Groups[1].Peers[12] {
		t.Fatalf("allowlist or peering not parsed: %+v %+v", g.Domains, g.Peers)
	}
}

func TestAllows(t *testing.T) {
	g := &Group{Domains: map[string]bool{"example.com": true, "exact.org": false}}
	for name, want := range map[string]bool{
		"example.com":      true,
		"a.example.com":    true,
		"a.b.example.com":  true,
		"evilexample.com":  false,
		"example.com.evil": false,
		"com":              false,
		"exact.org":        true,
		"www.exact.org":    false,
		"other.test":       false,
		"":                 false,
	} {
		if g.allows(name) != want {
			t.Errorf("allows(%q) = %v", name, !want)
		}
	}
}

func TestValidName(t *testing.T) {
	for name, want := range map[string]bool{
		"example.com":                    true,
		"a-b.c0.io":                      true,
		"xn--bcher-kva.example":          true,
		"Example.com":                    false,
		"example":                        false,
		"1.2.3.4":                        false,
		"a.123":                          false,
		".example.com":                   false,
		"example.com.":                   false,
		"a..b":                           false,
		"*.example.com":                  false,
		"-a.com":                         false,
		"a-.com":                         false,
		"a_b.com":                        false,
		"a b.com":                        false,
		"a.com:443":                      false,
		strings.Repeat("a", 64) + ".com": false,
		strings.Repeat(strings.Repeat("a", 63)+".", 4) + "c": false, // 257 bytes
	} {
		if validName(name) != want {
			t.Errorf("validName(%q) = %v", name, !want)
		}
	}
}

func TestPolicyRejects(t *testing.T) {
	vm := func(fields string) string {
		return `{"version":1,"generation":1,"groups":[{"id":1,"slot":5,"allow_same_group":true,"allow_spoofing":false,"vms":[` + fields + `]}]}`
	}
	ok := `{"id":1,"tap":"lnt-a","mac":"10:66:6a:00:05:0a","ipv4":"10.200.5.10","session_ports":[22]}`
	if _, err := parsePolicy([]byte(vm(ok))); err != nil {
		t.Fatalf("the base case is rejected: %v", err)
	}
	with := func(old, new string) string { return vm(strings.Replace(ok, old, new, 1)) }
	domains := func(list string) string {
		return strings.Replace(vm(ok), `"allow_spoofing":false,`, `"allow_spoofing":false,"allowed_domains":[`+list+`],`, 1)
	}
	twoGroups := `{"version":1,"generation":1,"groups":[{"id":1,"slot":5,"allow_same_group":true,"allow_spoofing":false,"vms":[]},{"id":2,"slot":6,"allow_same_group":true,"allow_spoofing":false,"vms":[]}]`
	peerings := func(list string) string { return twoGroups + `,"peerings":[` + list + `]}` }
	if _, err := parsePolicy([]byte(peerings(`{"group_a_id":1,"group_b_id":2}`))); err != nil {
		t.Fatalf("a valid peering is rejected: %v", err)
	}
	if _, err := parsePolicy([]byte(domains(`{"domain":"a.com","include_subdomains":true}`))); err != nil {
		t.Fatalf("a valid domain is rejected: %v", err)
	}
	for name, doc := range map[string]string{
		"not json":            `{"version":1,`,
		"trailing data":       vm(ok) + `{}`,
		"unknown field":       vm(strings.Replace(ok, `"id":1`, `"id":1,"allow_same_grup":true`, 1)),
		"version 2":           strings.Replace(vm(ok), `"version":1`, `"version":2`, 1),
		"negative generation": strings.Replace(vm(ok), `"generation":1`, `"generation":-1`, 1),
		"slot 255":            strings.Replace(vm(ok), `"slot":5`, `"slot":255`, 1),
		"slot -1":             strings.Replace(vm(ok), `"slot":5`, `"slot":-1`, 1),
		"host interface":      with(`lnt-a`, `eth0`),
		"labnet-access":       with(`lnt-a`, `labnet-access`),
		"tap too long":        with(`lnt-a`, `lnt-abcdefghijkl`),
		"tap upper case":      with(`lnt-a`, `lnt-A`),
		"multicast mac":       with(`10:66:6a`, `11:66:6a`),
		"zero mac":            with(`10:66:6a:00:05:0a`, `00:00:00:00:00:00`),
		"gateway mac":         with(`10:66:6a:00:05:0a`, `02:00:0a:c8:ff:01`),
		"short mac":           with(`10:66:6a:00:05:0a`, `10:66:6a:00:05`),
		"ip outside slot":     with(`10.200.5.10`, `10.200.6.10`),
		"gateway ip":          with(`10.200.5.10`, `10.200.5.1`),
		"network ip":          with(`10.200.5.10`, `10.200.5.0`),
		"broadcast ip":        with(`10.200.5.10`, `10.200.5.255`),
		"ipv6":                with(`10.200.5.10`, `fe80::1`),
		"port 0":              with(`[22]`, `[0]`),
		"port 65536":          with(`[22]`, `[65536]`),
		"five ports":          with(`[22]`, `[1,2,3,4,5]`),
		"duplicate tap":       vm(ok + `,` + strings.NewReplacer(`10:66:6a:00:05:0a`, `10:66:6a:00:05:0b`, `.10"`, `.11"`).Replace(ok)),
		"duplicate mac":       vm(ok + `,` + strings.NewReplacer(`lnt-a`, `lnt-b`, `.10"`, `.11"`).Replace(ok)),
		"duplicate ip":        vm(ok + `,` + strings.NewReplacer(`lnt-a`, `lnt-b`, `05:0a`, `05:0b`).Replace(ok)),
		"duplicate group":     `{"version":1,"generation":1,"groups":[{"id":1,"slot":5,"allow_same_group":true,"allow_spoofing":false,"vms":[]},{"id":1,"slot":6,"allow_same_group":true,"allow_spoofing":false,"vms":[]}]}`,
		"duplicate slot":      `{"version":1,"generation":1,"groups":[{"id":1,"slot":5,"allow_same_group":true,"allow_spoofing":false,"vms":[]},{"id":2,"slot":5,"allow_same_group":true,"allow_spoofing":false,"vms":[]}]}`,
		"domain upper case":   domains(`{"domain":"Example.com","include_subdomains":true}`),
		"domain ip":           domains(`{"domain":"1.2.3.4","include_subdomains":false}`),
		"domain wildcard":     domains(`{"domain":"*.example.com","include_subdomains":false}`),
		"domain leading dot":  domains(`{"domain":".example.com","include_subdomains":true}`),
		"domain one label":    domains(`{"domain":"localhost","include_subdomains":false}`),
		"domain twice":        domains(`{"domain":"a.com","include_subdomains":true},{"domain":"a.com","include_subdomains":false}`),
		"domain unknown key":  domains(`{"domain":"a.com","include_subdomains":true,"port":443}`),
		"501 domains":         domains(strings.Repeat(`{"domain":"a.com","include_subdomains":true},`, 500) + `{"domain":"b.com","include_subdomains":true}`),
		"peer unknown group":  peerings(`{"group_a_id":1,"group_b_id":9}`),
		"peer itself":         peerings(`{"group_a_id":1,"group_b_id":1}`),
		"peer twice":          peerings(`{"group_a_id":1,"group_b_id":2},{"group_a_id":1,"group_b_id":2}`),
		"peer twice reversed": peerings(`{"group_a_id":1,"group_b_id":2},{"group_a_id":2,"group_b_id":1}`),
		"peer extra field":    peerings(`{"group_a_id":1,"group_b_id":2,"ports":[22]}`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parsePolicy([]byte(doc)); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestStore(t *testing.T) {
	dir := t.TempDir()
	s := &store{path: filepath.Join(dir, "policy.json")}
	gen := func(n string) []byte { return []byte(strings.Replace(fixture, `"generation":7`, `"generation":`+n, 1)) }

	if err := s.load(); err != nil || s.cur.Load() != nil {
		t.Fatalf("empty load: %v %v", err, s.cur.Load())
	}
	p7, err := s.put(gen("7"))
	if err != nil {
		t.Fatal(err)
	}
	if again, err := s.put(gen("7")); err != nil || again != p7 {
		t.Fatalf("same bytes again: %v", err)
	}
	if _, err := s.put(gen("6")); !errors.Is(err, errStale) {
		t.Fatalf("older generation: %v", err)
	}
	if _, err := s.put([]byte(`{"version":1,"generation":9,"groups":[{"id":1,"slot":300}]}`)); !errors.Is(err, errInvalid) {
		t.Fatalf("invalid: %v", err)
	}
	if s.cur.Load() != p7 {
		t.Fatal("a rejected policy replaced the live one")
	}
	p8, err := s.put(gen("8"))
	if err != nil {
		t.Fatal(err)
	}

	// A restart loads exactly what was last accepted.
	restarted := &store{path: s.path}
	if err := restarted.load(); err != nil {
		t.Fatal(err)
	}
	if got := restarted.cur.Load(); got == nil || got.Revision != p8.Revision {
		t.Fatalf("restart loaded %+v", got)
	}
	if info, err := os.Stat(s.path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("saved file: %v %v", info.Mode(), err)
	}

	// A corrupt saved file is an error and leaves nothing live.
	os.WriteFile(s.path, []byte("{"), 0o600)
	broken := &store{path: s.path}
	if err := broken.load(); err == nil || broken.cur.Load() != nil {
		t.Fatalf("corrupt load: %v", err)
	}
}
