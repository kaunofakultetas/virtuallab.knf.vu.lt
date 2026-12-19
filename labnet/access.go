package labnet

// labnet-access: the one host interface into the lab. labnet creates it as a
// non-persistent TAP, so it disappears with the process, together with its
// address and route. The host side holds the Access address 10.200.255.2/30
// and reaches every group through labnet's router address 10.200.255.1. The
// host's own nftables guard (host-guard.nft) decides what the host accepts
// from it; labnet decides what reaches the VMs.

import (
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

var labNet = &net.IPNet{IP: net.IPv4(10, 200, 0, 0).To4(), Mask: net.CIDRMask(16, 32)}

func openAccess() (*port, error) {
	// A leftover or squatting interface with our name is removed: labnet only
	// ever uses an interface it created itself.
	if old, err := netlink.LinkByName(accessName); err == nil {
		if err := netlink.LinkDel(old); err != nil {
			return nil, fmt.Errorf("%s: remove existing interface: %w", accessName, err)
		}
	}
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open /dev/net/tun: %w", err)
	}
	ifr, err := unix.NewIfreq(accessName)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("%s: TUNSETIFF: %w", accessName, err)
	}
	p, err := newPort(accessName, 0, fd, true)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	if err := configureAccess(p); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

func configureAccess(p *port) error {
	link, err := netlink.LinkByName(accessName)
	if err != nil {
		return err
	}
	p.ifindex = link.Attrs().Index
	p.setPeer(link.Attrs().HardwareAddr) // until the host's first frame says otherwise
	// IPv6 has no place here; an IPv4-only host has no such sysctl.
	if err := os.WriteFile("/proc/sys/net/ipv6/conf/"+accessName+"/disable_ipv6", []byte("1"), 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s: disable IPv6: %w", accessName, err)
	}
	addr := &netlink.Addr{IPNet: &net.IPNet{IP: net.IP(accessIP[:]), Mask: net.CIDRMask(30, 32)}}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return fmt.Errorf("%s: address: %w", accessName, err)
	}
	if err := netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("%s: up: %w", accessName, err)
	}
	route := &netlink.Route{LinkIndex: p.ifindex, Dst: labNet, Gw: net.IP(routerIP[:])}
	if err := netlink.RouteReplace(route); err != nil {
		return fmt.Errorf("%s: route to %s: %w", accessName, labNet, err)
	}
	return nil
}
