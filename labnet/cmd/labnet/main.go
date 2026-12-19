// Command labnet runs the lab network. It needs CAP_NET_ADMIN and
// CAP_NET_RAW in the host network namespace, and /dev/net/tun.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/netip"
	"os"
	"os/signal"
	"syscall"

	"virtuallab.knf.vu.lt/labnet"
)

func main() {
	cfg := labnet.Config{}
	flag.StringVar(&cfg.Socket, "api", "/run/labnet/api.sock", "policy API Unix socket")
	flag.StringVar(&cfg.State, "state", "/var/lib/labnet/policy.json", "saved policy file")
	flag.IntVar(&cfg.RatePPS, "pps", 50000, "packets per second per VM port, 0 disables")
	dns := flag.String("dns", "", "upstream DNS resolver, ip:port (required)")
	flag.Parse()
	cfg.Log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	if up, err := netip.ParseAddrPort(*dns); err == nil && up.Addr().Is4() {
		cfg.UpstreamDNS = up
	} else {
		cfg.Log.Error("-dns needs an IPv4 ip:port", "value", *dns)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := labnet.Run(ctx, cfg); err != nil {
		cfg.Log.Error("labnet stopped", "err", err)
		os.Exit(1)
	}
}
