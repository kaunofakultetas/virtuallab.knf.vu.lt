// Package labnet is the lab network: every student VM's NIC is a tap that
// only labnet reads and writes, and all policy lives in its memory. See
// docs/content/architecture/labnet-proposal.md.
package labnet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

type Config struct {
	Socket string // policy API Unix socket
	State  string // saved policy file
	// Packets per second per VM port, with a one-second burst. 0 disables.
	RatePPS int
	// How often to look for taps that appeared or changed. Default 1 s.
	PollInterval time.Duration
	// Accept veth interfaces as VM ports. Only the namespace test suite
	// sets this; in production a port must be a TAP.
	AllowVeth bool
	// The resolver every VM's DNS goes to, and the egress proxy's own
	// lookups. Required.
	UpstreamDNS netip.AddrPort
	Log         *slog.Logger
}

type daemon struct {
	cfg    Config
	log    *slog.Logger
	store  store
	access *port
	ports  atomic.Pointer[map[string]*port] // VM ports by tap name; copy-on-write
	kick   chan struct{}
	wg     sync.WaitGroup // readers
	// Taps that failed verification, by name and ifindex, so a refusal is
	// logged once rather than every poll.
	refused     map[string]int
	sealed      map[int]bool // ifindexes of TAPs with the ingress drop (attach loop only)
	dnsInflight atomic.Int32

	ctx        context.Context // cancelled when labnet stops
	stack      *netstack       // the egress proxy's TCP stack
	resolver   *net.Resolver   // the proxy's own lookups, through UpstreamDNS
	proxyConns atomic.Int32
}

// Runs labnet until ctx is cancelled. The order matters: the saved policy is
// loaded before any port is attached, and the API socket appears last, so a
// reachable socket means labnet is forwarding.
func Run(ctx context.Context, cfg Config) error {
	if cfg.PollInterval == 0 {
		cfg.PollInterval = time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if !cfg.UpstreamDNS.IsValid() {
		return errors.New("no upstream DNS resolver configured")
	}
	d := &daemon{cfg: cfg, log: cfg.Log, store: store{path: cfg.State}, kick: make(chan struct{}, 1), refused: map[string]int{}}
	d.ports.Store(&map[string]*port{})
	d.ctx = ctx
	up := cfg.UpstreamDNS.String()
	d.resolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dl net.Dialer
		return dl.DialContext(ctx, network, up)
	}}
	stack, err := newNetstack(d.accept)
	if err != nil {
		return err
	}
	d.stack = stack
	d.wg.Add(1)
	go d.deliverLoop(ctx)
	if err := d.store.load(); err != nil {
		d.log.Error("saved policy rejected, forwarding nothing until the backend pushes one", "err", err)
	} else if p := d.store.cur.Load(); p != nil {
		d.log.Info("loaded saved policy", "revision", p.Revision, "generation", p.Generation, "vms", len(p.ByTap))
	}

	access, err := openAccess()
	if err != nil {
		stack.close()
		d.wg.Wait()
		return err
	}
	d.access = access
	d.wg.Add(1)
	go d.serve(access)

	ln, err := listenUnix(cfg.Socket)
	if err != nil {
		access.close()
		stack.close()
		d.wg.Wait()
		return err
	}
	srv := &http.Server{Handler: d.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second}
	attachDone := make(chan struct{})
	go func() { d.attachLoop(ctx); close(attachDone) }()
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	d.log.Info("labnet running", "socket", cfg.Socket, "access", accessName)

	select {
	case <-ctx.Done():
	case err = <-serveErr:
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	srv.Shutdown(shutdownCtx)
	<-attachDone
	for _, p := range *d.ports.Load() {
		p.close()
	}
	access.close() // removes labnet-access and its route
	stack.close()
	d.wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

func listenUnix(path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o660); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// Reads one port until it is closed. A reboot inside the guest takes the tap
// down for a few seconds (ENETDOWN): wait it out. Any other error marks the
// port dead, and the attach loop reopens it.
func (d *daemon) serve(p *port) {
	defer d.wg.Done()
	buf := make([]byte, 128<<10)
	oob := make([]byte, unix.CmsgSpace(32))
	for {
		n, vlan, err := p.recv(buf, oob)
		switch {
		case p.closing.Load():
			return
		case err == nil:
		case errors.Is(err, unix.ENETDOWN):
			time.Sleep(100 * time.Millisecond)
			continue
		default:
			d.log.Warn("port read failed", "port", p.name, "err", err)
			p.dead.Store(true)
			d.kickAttach()
			return
		}
		p.rx.Add(1)
		d.handle(p, buf, n, vlan)
	}
}

// Decides one frame and carries the decision out. A panic anywhere in the
// parse or the reply builders costs this frame, never the process.
func (d *daemon) handle(p *port, buf []byte, n int, vlan bool) {
	defer func() {
		if r := recover(); r != nil {
			p.count(Internal)
			d.log.Error("panic handling a frame", "port", p.name, "panic", fmt.Sprint(r))
		}
	}()
	switch {
	case n > len(buf):
		p.drop(Truncated, nil)
		return
	case n < vnetHdrLen+ethHdrLen:
		p.drop(Malformed, nil)
		return
	case vlan:
		p.drop(VLANTagged, nil)
		return
	}
	frame := buf[vnetHdrLen:n]
	if p.tun {
		p.setPeer(frame[6:12])
	}
	pol := d.store.cur.Load()
	a := decide(pol, p.name, buf[:vnetHdrLen], frame)
	if a.Drop != Forward {
		p.drop(a.Drop, frame)
		return
	}
	if !p.tun {
		now := time.Now()
		if !p.bucket.take(a.Cost, now) {
			p.drop(RateLimited, frame)
			return
		}
		p.log.flow(frame, now)
	}
	if a.Reply != nil {
		p.writeReply(a.Reply)
		return
	}
	if a.DNS != nil {
		d.dnsQuery(p, pol.ByTap[p.name], append([]byte(nil), a.DNS...))
		return
	}
	if a.Proxy {
		d.stack.inject(frame[ethHdrLen:])
		return
	}
	a.Hdr.put(buf[:vnetHdrLen]) // the rebuilt header, never the guest's
	if a.Routed {
		copy(frame[6:12], gwMAC[:])
	}
	ports := *d.ports.Load()
	switch {
	case a.ToAccess:
		mac := d.access.peerMAC()
		copy(frame[0:6], mac[:])
		d.access.write(buf[:n])
	case a.To != nil:
		if a.Routed {
			copy(frame[0:6], a.To.MAC[:])
		}
		if out := ports[a.To.Tap]; out != nil {
			if p.tun {
				out.fromAccess.Add(1)
			}
			out.write(buf[:n])
		}
	case a.Flood != nil:
		for _, vm := range a.Flood.VMs {
			if out := ports[vm.Tap]; out != nil && out != p {
				out.write(buf[:n])
			}
		}
	}
}

func (d *daemon) kickAttach() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}
