package labnet

// Keeps the set of attached VM ports in line with the policy and the host's
// interfaces: every second, and at once after a policy change. A tap is only
// used if it is what the policy says it is: a TAP (not a host interface, not
// in a bridge), with a tc filter that drops everything at its ingress so the
// host kernel never processes a frame from it. AF_PACKET sees frames before
// tc, so labnet itself is unaffected.
//
// Every other TAP on the host gets the same drop, in the policy or not. On the
// lab host every TAP is a VM NIC, and the lab project lets the backend's
// certificate create NICs labnet would not recognise: a p2p NIC with another
// name, or a routed one (stage 3a). Their frames must not reach the host
// kernel either; such a VM simply has no network.
//
// ponytail: polls instead of subscribing to netlink link events; a poll is
// the resync path either way, and one second is well within a VM's boot time.

import (
	"context"
	"fmt"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func (d *daemon) attachLoop(ctx context.Context) {
	t := time.NewTicker(d.cfg.PollInterval)
	defer t.Stop()
	for {
		d.sync()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-d.kick:
		}
	}
}

func (d *daemon) sync() {
	links, err := netlink.LinkList()
	if err != nil {
		d.log.Error("listing interfaces failed", "err", err)
		return
	}
	byName := map[string]netlink.Link{}
	for _, l := range links {
		byName[l.Attrs().Name] = l
	}
	pol := d.store.cur.Load()
	d.sealTaps(links)
	old := *d.ports.Load()
	next := make(map[string]*port, len(old))

	// Keep a port only while it is in the policy, alive, and still the same
	// interface: incus restart recreates a tap under the same name.
	for name, p := range old {
		l := byName[name]
		if pol == nil || pol.ByTap[name] == nil || p.dead.Load() || l == nil || l.Attrs().Index != p.ifindex {
			p.close()
			d.log.Info("detached", "port", name)
			continue
		}
		next[name] = p
	}
	if pol != nil {
		for name := range pol.ByTap {
			l := byName[name]
			if next[name] != nil || l == nil {
				continue
			}
			p, err := d.attach(l)
			if err != nil {
				if d.refused[name] != l.Attrs().Index {
					d.log.Error("not attaching", "port", name, "err", err)
					d.refused[name] = l.Attrs().Index
				}
				continue
			}
			delete(d.refused, name)
			next[name] = p
			d.wg.Add(1)
			go d.serve(p)
			d.log.Info("attached", "port", name, "ifindex", p.ifindex)
		}
	}
	d.ports.Store(&next)
}

// Puts the ingress drop on every TAP except labnet-access, once per
// interface (an interface that is recreated gets a new ifindex).
func (d *daemon) sealTaps(links []netlink.Link) {
	sealed := make(map[int]bool, len(d.sealed))
	for _, l := range links {
		t, ok := l.(*netlink.Tuntap)
		a := l.Attrs()
		if !ok || t.Mode != netlink.TUNTAP_MODE_TAP || a.Index == d.access.ifindex {
			continue
		}
		if !d.sealed[a.Index] {
			if err := ingressDrop(l); err != nil {
				d.log.Error("cannot close a TAP to the host", "interface", a.Name, "err", err)
				continue
			}
			if pol := d.store.cur.Load(); pol == nil || pol.ByTap[a.Name] == nil {
				d.log.Warn("dropping everything from a TAP that is not in the policy", "interface", a.Name)
			}
		}
		sealed[a.Index] = true
	}
	d.sealed = sealed
}

func (d *daemon) attach(l netlink.Link) (*port, error) {
	a := l.Attrs()
	switch t := l.(type) {
	case *netlink.Tuntap:
		if t.Mode != netlink.TUNTAP_MODE_TAP {
			return nil, fmt.Errorf("a TUN, not a TAP")
		}
	case *netlink.Veth:
		if !d.cfg.AllowVeth {
			return nil, fmt.Errorf("a veth, not a TAP")
		}
	default:
		return nil, fmt.Errorf("a %s, not a TAP", l.Type())
	}
	if a.MasterIndex != 0 {
		return nil, fmt.Errorf("enslaved to ifindex %d", a.MasterIndex)
	}
	if err := ingressDrop(l); err != nil {
		return nil, fmt.Errorf("installing the ingress drop: %w", err)
	}
	p, err := openPacket(a.Name, a.Index)
	if err != nil {
		return nil, err
	}
	p.bucket = newBucket(d.cfg.RatePPS)
	return p, nil
}

// Installs clsact on the interface and a matchall filter on its ingress that
// drops everything. Idempotent. A matchall filter cannot be replaced in
// place, so one already dropping everything at our priority is kept: after a
// labnet restart it is the one left on the tap, which kept the host protected
// while labnet was down. Anything else at that priority is removed first.
func ingressDrop(l netlink.Link) error {
	ifindex := l.Attrs().Index
	qdisc := &netlink.GenericQdisc{
		QdiscAttrs: netlink.QdiscAttrs{LinkIndex: ifindex, Handle: netlink.MakeHandle(0xffff, 0), Parent: netlink.HANDLE_CLSACT},
		QdiscType:  "clsact",
	}
	if err := netlink.QdiscReplace(qdisc); err != nil {
		return fmt.Errorf("clsact: %w", err)
	}
	existing, err := netlink.FilterList(l, netlink.HANDLE_MIN_INGRESS)
	if err != nil {
		return fmt.Errorf("listing ingress filters: %w", err)
	}
	for _, f := range existing {
		if f.Attrs().Priority != ingressDropPrio {
			continue
		}
		if dropsAll(f) {
			return nil
		}
		if err := netlink.FilterDel(f); err != nil {
			return fmt.Errorf("removing a foreign ingress filter: %w", err)
		}
	}
	filter := &netlink.MatchAll{
		FilterAttrs: netlink.FilterAttrs{
			LinkIndex: ifindex,
			Parent:    netlink.HANDLE_MIN_INGRESS,
			Priority:  ingressDropPrio,
			Protocol:  unix.ETH_P_ALL,
		},
		Actions: []netlink.Action{&netlink.GenericAction{ActionAttrs: netlink.ActionAttrs{Action: netlink.TC_ACT_SHOT}}},
	}
	if err := netlink.FilterAdd(filter); err != nil {
		return fmt.Errorf("matchall drop: %w", err)
	}
	return nil
}

const ingressDropPrio = 1

func dropsAll(f netlink.Filter) bool {
	m, ok := f.(*netlink.MatchAll)
	if !ok || len(m.Actions) != 1 {
		return false
	}
	g, ok := m.Actions[0].(*netlink.GenericAction)
	return ok && g.Attrs().Action == netlink.TC_ACT_SHOT
}
