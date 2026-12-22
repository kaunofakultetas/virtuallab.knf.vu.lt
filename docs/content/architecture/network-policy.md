---
slug: /architecture/network-policy
title: Where policy is enforced
sidebar_position: 3
description: labnet, the one enforcement point for lab traffic, and the host nftables guard behind it. How a frame is decided, the egress proxy, DNS, Access, rate limits, counters and logs, and how the isolation is tested.
---

# Where policy is enforced

Lab network policy is enforced in one place: `labnet`, a Go daemon on the host
(`labnet/`). Every frame a VM sends reaches `labnet`, including frames to VMs in
its own group, because a VM's tap is in no bridge and has no address or route.
Behind `labnet` sits a second layer, a static nftables ruleset on the host, which
decides what the host kernel itself accepts from the lab.

[The lab network](/architecture/lab-network) lists what a VM can reach. This page
is how that is enforced. The design reasons are in
[the proposal](/architecture/labnet-proposal#inside-labnet).

```mermaid
flowchart LR
    vm(["Student VM"])
    tap["tap lnt-*<br/>tc ingress drop"]
    ln["labnet<br/>decide()"]
    peer(["VM in the group<br/>or a peered group"])
    gw["Gateway services<br/>ARP, DHCP, DNS, ping"]
    proxy["Egress proxy<br/>gVisor netstack"]
    acc["labnet-access"]
    guard["host-guard.nft"]
    docker["lab-access network<br/>ssh-bridge, vm-web-proxy"]
    net(["Internet"])

    vm --> tap -->|"AF_PACKET"| ln
    ln --> peer
    ln --> gw
    ln --> proxy -->|"marked dial,<br/>allowlisted name only"| guard --> net
    ln <--> acc <--> guard <--> docker
```

| Layer | What it decides |
| --- | --- |
| `labnet` | Every frame from a VM and every frame into a VM: switching, routing, the gateway's services, egress, Access |
| tc drop on each tap | The host kernel never processes a frame from a VM. Installed by `labnet` before it reads a tap, on every TAP on the host, and kept while `labnet` restarts |
| `labnet/host-guard.nft` | What the host accepts from the lab, which host interfaces may send into it, and where the proxy's own connections may go |
| `deploy/host.nft` | Who reaches the Incus API and the Compose stack's external network. Not lab policy, but loaded by the same unit |

`labnet` holds the policy in memory. The backend builds it from the database and
pushes it as one snapshot; that is described on
[the control plane](/architecture/control-plane) page.

## How a frame is decided

All forwarding goes through one pure function, `decide()` in
`labnet/decide.go`. It reads the live policy and the frame and returns what to
do. Anything it does not explicitly allow is dropped with a reason. Two kinds of
traffic leave a VM:

- **Switched:** to another VM in the group, by destination MAC.
- **Routed:** addressed to the gateway MAC, for the gateway, Access, a peer or
  the internet. Routed traffic always needs the VM's exact address.

The checks run in this order. The first one that fails decides.

1. **Before `decide()`:** a frame larger than the buffer is `truncated`, one too
   short is `malformed`, and one that carried an 802.1Q tag is `vlan-tagged`.
2. **The policy:** with no snapshot loaded, everything is `no-policy`.
3. **The port:** a frame from `labnet-access` goes to the
   [Access rules](#access). A tap not in the policy is `unknown-port`.
4. **The source MAC** must be the port's, always: `spoof-mac`.
5. **ARP:** the sender MAC must be the VM's (`spoof-arp`). A request for the
   gateway address must come from the VM's own address, and is answered. Any
   other ARP needs a permitted sender address (an address probe from `0.0.0.0`
   is allowed) and `allow_same_group` (`same-group-denied`), and is then
   switched.
6. **Anything else that is not IPv4** is `not-ipv4`. IPv6 has no path at all.
7. **The virtio header** a guest sent is checked against the frame and rebuilt,
   never copied: `bad-vnet-hdr`. Only no GSO or TCPv4 GSO is accepted.
8. **DHCP:** a client request (UDP 68 to 67) is answered from the policy, or
   ignored (`dhcp-ignored`) if it speaks for another MAC or came through a
   relay. Any UDP from port 67 or to port 68 is `dhcp-server-denied`.
9. **Switched** (destination MAC is not the gateway's): needs
   `allow_same_group` (`same-group-denied`) and a permitted source address
   (`spoof-ip`). Unicast goes to the VM with that MAC, broadcast and multicast
   to every other VM in the group. An unknown MAC is `unknown-dst`, never
   flooded.
10. **Routed** (destination MAC is the gateway's): the source must be the VM's
    exact address (`spoof-ip`). Fragments (`fragment`) and IP options
    (`ip-options`) are dropped. Then, by destination:

    | Destination | Allowed | Otherwise |
    | --- | --- | --- |
    | The VM's own gateway | ICMP echo, UDP 53 to the DNS forwarder, TCP 53 through the proxy's stack | `gateway-denied` |
    | The Access address `10.200.255.2` | TCP from a session port with ACK set, or an echo reply | `access-denied` |
    | Anything else in `10.200.0.0/16` | A VM in a peered group | `cross-group-denied` |
    | UDP 443 | Nothing | `quic-denied` |
    | UDP 53, TCP 53 or 853 | Nothing | `external-dns-denied` |
    | TCP 80 or 443 | The egress proxy, unless the address is private | `proxy-bypass-denied` |
    | Anything else | Nothing | `lab-egress-denied` |

"Private" is the V1 Gateway's non-routable set: `0.0.0.0/8`, `10.0.0.0/8`,
`100.64.0.0/10`, `127.0.0.0/8`, `169.254.0.0/16`, `172.16.0.0/12`,
`192.168.0.0/16`, `224.0.0.0/4` and `240.0.0.0/4`.

After `decide()` allows a frame, the VM's [rate limit](#rate-limits) is charged,
and the frame is noted in the port's flow summary.

**Forwarding is stateless.** `labnet` keeps no connection state for switched or
routed traffic, so a new policy applies to the next packet: turning off
`allow_same_group` or removing a peering cuts open connections too. It also
means a `labnet` restart is about a second of loss that TCP retransmits through.
Only proxied connections, which `labnet` terminates itself, are cut. A panic
while handling a frame costs that frame (`internal`), never the process.

## Gateway services

`labnet` answers for each group's gateway address, `10.200.<slot>.1`, and each
VM only ever sees its own.

- **ARP** for the gateway address.
- **DHCP** with one fixed lease per VM, chosen by the tap the request arrived
  on, never by the packet. There is no pool. The lease is 12 hours, with the
  gateway as router and resolver, a `/24` mask and MTU 1500.
- **DNS**, forwarded to one upstream resolver (`labnet -dns`; `install.sh`
  takes it from the host's `/etc/resolv.conf` unless given `--dns`). Any name
  resolves. Zone transfers, `ANY`, `HTTPS` and `SVCB` queries are refused
  (`dns-denied`): the last two carry ECH keys, which would hide the TLS server
  name from the proxy. Each query goes over a fresh socket, and a reply that
  does not match its query is never passed on. The EDNS buffer is capped at 1232 bytes,
  so an answer fits one frame; a bigger one is truncated and the client retries
  over TCP, which the proxy's stack splices to the upstream. An upstream that
  does not answer within 3 seconds gets the VM a `SERVFAIL`
  (`upstream-failed`). At most 32 queries per VM and 1024 in total are in
  flight (`over-limit`).
- **ICMP echo** to the gateway address, for diagnostics.

## Egress proxy

TCP 80 and 443 to a public address end inside `labnet`, in gVisor's userspace
TCP/IP stack (`labnet/proxy.go`). The host kernel never sees those packets;
`labnet` opens its own connection to the origin. Lab traffic is never forwarded
at the IP layer.

1. **Find the name.** HTTPS: the server name from the TLS ClientHello, parsed by
   `crypto/tls` and stopped right after the hello. Nothing is decrypted and no
   certificate is presented. HTTP: the `Host` of an origin-form request.
   Absolute-form requests, `CONNECT`, the HTTP/2 preface, duplicate `Host`
   headers, and a hello with no server name are `no-server-name`. The client has
   10 seconds and 64 KB to send it.
2. **Check it** against the group's allowlist (`domain-denied`). A refused HTTP
   request gets a short `403`; a refused TLS connection is closed. Nothing
   reaches the origin.
3. **Resolve it** through the upstream resolver. If any answer is private or one
   of the host's own addresses, the connection is refused (`private-address`).
4. **Dial the name, not the address the VM used**, on the port the VM used. The
   address is checked once more just before connecting, so a name that changes
   its answer cannot redirect the dial. Failure is `upstream-failed`.
5. **Splice** the two connections, replaying what was read while finding the
   name.

**Limits.** 64 open proxied connections per VM and 4096 in total
(`over-limit`, the VM gets a reset); at most 256 half-open connections in the
stack at once. Buffers are fixed at 64 to 128 KB per direction.

**Revocation.** Every accepted policy push re-checks every open proxied
connection and closes those whose name left the group's allowlist or whose VM
left the policy. A tap that goes away closes its proxied connections too.

**What it cannot see.** Once TLS is up, the proxy cannot see what is said
inside it. Domain fronting on a shared CDN, and later requests on a kept-alive
HTTP connection, are not checked. The allowlist decides which server `labnet`
connects to, not what is said to it. See
[the proposal](/architecture/labnet-proposal#egress-proxy).

## Access

Access is the one way into the lab from the host. `labnet` creates a TAP,
`labnet-access`, which disappears with the process. The host side holds
`10.200.255.2/30` and routes `10.200.0.0/16` through `labnet`'s router address
`10.200.255.1`. The containers that need a VM's network, `ssh-bridge` and
`vm-web-proxy`, sit on the Docker network `lab-access` (bridge
`br-lab-access`); the host masquerades their traffic to `10.200.255.2`.

| Direction | Allowed | Otherwise |
| --- | --- | --- |
| Access to a VM | From `10.200.255.2` only, to the gateway MAC: TCP to one of the VM's session ports, or an echo request. ARP only for the router address | `access-denied` |
| A VM to Access | TCP *from* a session port with ACK set, or an echo reply. A bare SYN is dropped, whatever its source port | `access-denied` |

**Session ports** come from the VM's template: the configured port (default 22)
for an SSH template, the web UI's port (default 443, or 80 for `http`) for a web
template, and none for a console template, whose screen goes through the Incus
API. At most four. Editing a template's connection settings pushes the policy.

`labnet` is stateless, so it cannot tell a stray ACK from a reply. The host's
conntrack is what makes "a VM can never open a connection to Access" true: see
[the host guard](#the-host-guard).

Frames Access sends to a VM are counted (`labnet_access_frames_total`). The
backend's idle stop reads that count to tell whether an SSH terminal or web UI
is in use; see [the control plane](/architecture/control-plane).

## Rate limits

Each VM's tap has a packet-rate cap: a token bucket of 50,000 packets per second
with a one-second burst (`labnet -pps`, 0 disables). A GSO super-frame is
charged per segment, and a broadcast per copy. A frame over the limit is dropped
as `rate-limited`. The cap keeps one VM flooding its group from using the CPU
that forwards everyone else's traffic. Access is not rate-limited.

## Seeing what happened

### Drop reasons

Every drop is counted per port and reason. The names that existed on the V1
Gateway kept their names.

| Area | Reasons |
| --- | --- |
| The frame itself | `truncated`, `malformed`, `not-ipv4`, `vlan-tagged`, `bad-vnet-hdr`, `fragment`, `ip-options` |
| The port and its identity | `no-policy`, `unknown-port`, `spoof-mac`, `spoof-ip`, `spoof-arp` |
| DHCP | `dhcp-ignored`, `dhcp-server-denied` |
| Inside the lab | `same-group-denied`, `unknown-dst`, `gateway-denied`, `cross-group-denied`, `access-denied` |
| Leaving the lab | `quic-denied`, `external-dns-denied`, `proxy-bypass-denied`, `lab-egress-denied` |
| Proxy and DNS | `domain-denied`, `no-server-name`, `private-address`, `upstream-failed`, `dns-denied`, `over-limit` |
| `labnet` itself | `rate-limited`, `tx-error` (a full queue on the output port), `internal` |

### Counters

`labnet` serves Prometheus metrics on its Unix socket (`GET /metrics`):
`labnet_drops_total{port,reason}`, `labnet_rx_frames_total{port}`,
`labnet_tx_frames_total{port}`, `labnet_access_frames_total{port}` and
`labnet_proxy_connections`. The backend appends them to its own `/metrics`, so
there is one scrape target. `GET /status` gives the same counts as JSON, with
the live policy's revision.

### The per-port log

For each port `labnet` keeps, in memory (`GET /ports/{tap}/log`):

- **Entries:** the last 256 drops and proxied connections, each with its reason
  (`forward` for an allowed proxied connection), addresses, ports and, for the
  proxy, the server name. A name reaches the log only if it passes the same
  check as an allowlist entry. An entry that repeats the previous one only
  raises its count, so a flood cannot push the history out.
- **Flows:** a summary of the flows the VM started, one row per destination,
  protocol and port, with how often and when. Only a flow's first frame (a TCP
  SYN, a UDP datagram, an echo request) updates it. At most 256 rows;
  `flows_dropped` counts the rest.

Both start empty when `labnet` restarts or the tap is re-attached
(`incus restart`).

**The admin traffic view** shows this log: **Admin → Instances**, the Traffic
action on a VM. It reads `GET /instances/:id/traffic` every 5 seconds while
open. A `404` means `labnet` has no port for the VM (it is not running); a `503`
means `labnet` did not answer.

## The host guard

`labnet/host-guard.nft` is static: `virtual-lab-guard.service` loads it at boot,
before Docker, Incus and `labnet`, and nothing changes it afterwards. The same
unit adds an `unreachable 10.200.0.0/16` route. The guard exists for what
`labnet` cannot do alone, or should not be trusted to do alone:

- **Frames from a tap never reach the host.** `iifname "lnt-*"` is dropped at
  `prerouting` and ARP `input`, behind `labnet`'s tc drop. Either alone keeps the
  host from processing a VM's frames, so `nft flush ruleset` alone does not open
  the host, and neither does a stopped `labnet`. Taps get an IPv6 link-local
  address a guest could otherwise ping.
- **A VM cannot open a connection through Access.** From `labnet-access` the
  host accepts only replies (`ct direction reply`, established) from lab
  addresses. Nothing reaches a host socket or a published container port. This
  is the stateful half of the Access rule above.
- **Only the lab-access network sends into the lab.** Only `br-lab-access` may
  forward into `labnet-access`, the host itself never opens a connection into
  it, and the lab-access containers reach nothing but the VMs: not the host,
  the internet or the campus.
- **Lab addresses never leave another way.** Traffic to `10.200.0.0/16` through
  any interface but `labnet-access` is dropped, and the `unreachable` route keeps
  it that way while `labnet` is stopped.
- **The proxy's dials stay public.** Every socket the egress proxy dials carries
  the mark `0x6c6e`. Marked connections to a private range or to any of the
  host's own addresses are rejected, whatever `labnet` decided.
- **Traffic into the lab is masqueraded** to `10.200.255.2`, which is the only
  Access address `labnet` accepts.

`deploy/host.nft` is loaded by the same unit. It keeps the Incus API on
`10.10.13.1` reachable only from the host and the stack's exit container, and
lets only Docker-published ports into the external Compose network. See
[the infrastructure](/architecture/infrastructure) page.

## How the isolation is tested

Three levels, all in the repository:

- **Unit tests and fuzzing** (`labnet/*_test.go`). A table test per single-frame
  rule of `decide()`, and fuzz targets for `decide()`, the DNS query check, and
  the TLS and HTTP name readers. Besides not panicking, `FuzzDecide` checks
  that `decide()` never forwards a frame whose source MAC is not the port's,
  never hands the DNS forwarder or the proxy anything but the VM's own DNS and
  web traffic, and never forwards to an unpeered group.
- **The namespace suite** (`labnet/nstest/`). The test binary re-runs itself in
  a user and network namespace that plays the host, runs `labnet` there and
  loads the real `host-guard.nft`. Each VM is a namespace behind a veth named
  like a tap (`lnt-*`), and Access is one behind `br-lab-access`. It tests the
  rows of the table on [the lab network](/architecture/lab-network#what-a-vm-can-reach),
  plus policy changes mid-connection, restarts, recreated taps, a stopped
  `labnet` and the guard's rules. Every blocked case also checks the drop
  counter for its reason. It needs no root and no hypervisor, and CI runs it on
  every push (`LABNET_REQUIRE_NETNS=1` turns a skip into a failure).
- **The isolation matrix on real VMs** (`scripts/matrix/matrix.mjs`, run with
  `scripts/lab-remote.sh matrix`). On a real lab host and through the real
  backend, it creates its own users, an SSH template, two lab profiles and five
  VMs, probes from inside the VMs over SSH, prints a table and removes
  everything again. Its rows: DHCP, gateway and DNS; same group on and off;
  cross group by owner and by profile; peering added and removed; egress to an
  allowlisted name, to names not on it, to a bare address, QUIC and an outside
  resolver; the Access address, the gateway's TCP 22, the Docker external
  network, the Incus API and, with `MATRIX_HOST_IP`, the host's campus address;
  Access on and off the session port; and spoofing, skipped when the image has
  no passwordless `sudo`. The production cutover runs it before DNS moves (see
  [Stages](/architecture/labnet-proposal#stages)).

## Next

- [The lab network](/architecture/lab-network): what a VM can reach, and the
  knobs an admin turns.
- [The control plane](/architecture/control-plane): how the backend builds and
  pushes the policy.
- [The labnet proposal](/architecture/labnet-proposal#security): the security
  reasoning behind all of this.
