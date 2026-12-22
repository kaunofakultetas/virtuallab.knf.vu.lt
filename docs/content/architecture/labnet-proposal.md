---
slug: /architecture/labnet-proposal
title: "Proposal: one host, one network daemon"
sidebar_position: 5
description: Replace Proxmox, its three infrastructure guests, per-group VLANs and the reconciliation machinery with one Debian host running Incus, one Compose stack and one Go daemon that is the lab network.
---

# Proposal: one host, one network daemon

:::caution Status: being built on the V2 branch
Production still runs the system the other architecture pages describe (V1).
This design is implemented stage by stage on the `V2` branch; see
[Stages](#stages) for what is done.
:::

**In one paragraph:** the Hyper-V VM that runs Proxmox today runs plain Debian
instead. Student VMs are managed by Incus. The application and a new Go
daemon, `labnet`, run directly on that host. `labnet` is the lab network:
every student VM's network card is a tap device that only `labnet` reads and
writes, and all policy lives in its memory. There are no VLANs, no bridges, no
infrastructure guests and nothing to reconcile. A fresh host is set up by one
script.

The proposal has two parts that support each other:

1. **`labnet`** replaces the three enforcement planes and the whole control
   plane that keeps them in line.
2. **Debian with Incus** replaces Proxmox and its three permanent guests. Once
   `labnet` exists, Proxmox is only used to clone, start and stop VMs, and its
   structure costs more than that is worth.

## The problem

### Network state lives in four places

Today a group's network is spread across four systems the backend does not own:

| Where | What a group needs there |
| --- | --- |
| Proxmox SDN | A VNet in `labzone` |
| Access LXC 200 | Trunk membership, a networkd VLAN interface and address, nftables rules |
| Gateway VM 202 | A networkd VLAN interface, a dnsmasq scope, Squid ACLs, nftables sets |
| Every VM | A rendered `.fw` file |

Keeping these four in line with Postgres is the job of
[the control plane](/architecture/control-plane): revisions, renderers, five
SSH principals, a two-phase apply with rollback timers, a separate observer
channel, and a drift reconciler. That is about 12k lines of TypeScript in
`backend/src/network/` and about 6k lines of Python and shell in `infra/access/`
and `infra/gateway/`.

The design is careful, and it is also why traffic breaks at random:

- **Every VM create or delete reloads shared state for every group.** The Access
  apply runs `networkctl reload`, which reconfigures every VLAN child: commit
  `e94fbda` exists because addresses vanished mid-reload once the trunk carried
  about 14 VLANs. The Gateway apply reloads nftables and dnsmasq and, when ACLs
  change, Squid, whose listeners briefly close.
- **One student's change disturbs another student's session.** The reload is
  global because the state is global: one networkd config, one ruleset, one
  `squid.conf`.
- **Partial failure strands groups.** An apply abandoned between stage and
  commit leaves a group in `error` or `deleting` until a later apply finishes the
  job.
- **Each fix adds machinery.** Wait loops, lock waits, opt-in captures and
  compensation paths all exist to cover gaps between the four systems.

Reconciliation is not the bug. It is the unavoidable cost of keeping desired
state in one place and live state in four others. Removing it means removing
the four others.

### The host is built from many hand-assembled parts

The V1 production rebuild runbook (`docs/content/operations/production-rebuild.md`, deleted in stage 7; see the `main` branch) had about 35
sections. Most of them exist because the services run *inside* Proxmox guests:

- Three permanent guests: LXC 201 for the application, LXC 200 for Guacamole
  and Access, VM 202 for the Gateway, built with OpenTofu.
- Docker inside LXC, which caused the `flush ruleset` hazard.
- Bridges that must live in `/etc/network/interfaces` because Proxmox owns that
  file, plus a separate script for the host's DHCP, NAT and forwarding.
- Hyper-V MAC spoofing, because the Gateway's uplink is a bridged guest.
- Five SSH principals with forced commands, three Proxmox API tokens, the
  datacenter firewall behind a dead-man's switch, and Gateway bootstrap mode.

After `labnet`, the backend would call Proxmox only to clone, configure, start,
stop, reboot and delete VMs. About 40 of the roughly 60 methods in
`backend/src/proxmox/api.ts` (SDN, firewall, LXC trunk) go away.

## The target

```mermaid
flowchart TB
    campus(["Campus network"])

    subgraph host["One Hyper-V VM running Debian"]
        direction TB

        subgraph compose["Docker Compose stack"]
            direction LR
            ep["endpoint<br/>(Caddy)"]
            be["backend"]
            pg[("postgres")]
            gu["guacamole<br/>vm-web-proxy"]
        end

        ln["labnet<br/>one Go process"]
        inc["Incus<br/>student VMs only"]

        v1["Student VM"]
        v2["Student VM"]
        v3["Student VM"]

        inc --- v1
        inc --- v2
        inc --- v3
        v1 ===|"tap"| ln
        v2 ===|"tap"| ln
        v3 ===|"tap"| ln
        gu -->|"labnet-access<br/>session ports only"| ln
        be -.->|"policy snapshots"| ln
        be -.->|"Incus REST API"| inc
    end

    campus --- ep
    ln -->|"approved web egress,<br/>from the host's own address"| campus
```

- **Every student VM's NIC is a tap device on the host**, created by Incus with
  a predictable name. The tap has no address, is in no bridge and has no route.
  Only `labnet` reads and writes it. Every frame a VM sends reaches `labnet`,
  including traffic to VMs in its own group.
- **There are no VLANs, bridges, trunks or tag pools.** A "port" is a tap
  interface.
- **Browser sessions no longer need Guacamole.** Desktops use the VM's own
  console (SPICE through the Incus API); SSH templates get a web terminal over
  real SSH. See [Sessions](#sessions). Session traffic that does need the
  network reaches VMs through one interface, `labnet-access`, that `labnet`
  owns and polices.
- **Egress leaves from the host's own address.** No guest is bridged onto the
  campus segment, so Hyper-V MAC spoofing is no longer needed. Nested
  virtualization still is.
- **There are no infrastructure guests.** Incus runs student VMs and nothing
  else.

### Why Incus

| Need | Incus |
| --- | --- |
| The backend creates and destroys VMs | REST API with TLS client certificates, restrictable to one project |
| Instant clones of a template | Copy-on-write on a ZFS or btrfs pool, like today's linked clones |
| Per-clone user and password | cloud-init, delivered as a NoCloud seed disk |
| Admins need a console to debug a VM | Web UI and VGA console |
| Existing templates must keep working | Legacy BIOS boot (`security.csm`), VirtIO SCSI disks |

libvirt would also work, but the API, image handling and UI would be ours to
build. Running student VMs directly on Hyper-V would remove the nesting, but
means driving Hyper-V from Linux and depends on controlling that host.

The nesting penalty does not change: this is still KVM inside Hyper-V.

## Fixed at creation, changed at runtime

This split is why reconciliation goes away.

| Configuration | Set when | Changes afterwards? |
| --- | --- | --- |
| A VM's tap name, MAC and address | The VM is created | Never |
| `labnet-access` and its route (created by `labnet`), `host-guard.nft` and the `unreachable` fallback route | The host is installed | Never |
| Groups and VM-to-group membership | Rows in Postgres | Yes: pushed to `labnet` |
| `allow_same_group`, `allow_spoofing`, allowlists, peerings, session ports | Rows in Postgres | Yes: pushed to `labnet` |

Everything in the bottom two rows lives only in `labnet`'s memory.

## Inside labnet

```mermaid
flowchart TB
    f(["Frame arrives on a tap"])
    port{"Tap in the<br/>port table?"}
    spoof{"Source MAC and IP<br/>match the port?"}
    kind{"Destination"}
    same["Same group:<br/>forward if allow_same_group"]
    gwsvc["Gateway services:<br/>ARP, DHCP, DNS, ICMP"]
    peer["Another group:<br/>route if a peering exists"]
    web["TCP 80 or 443 off-lab:<br/>egress proxy"]
    drop(["Drop and count"])

    f --> port
    port -->|"no"| drop
    port -->|"yes"| spoof
    spoof -->|"no"| drop
    spoof -->|"yes"| kind
    kind --> same
    kind --> gwsvc
    kind --> peer
    kind --> web
    kind -->|"anything else"| drop
```

### Port table

The policy snapshot maps each tap to one VM: group, MAC, IPv4 address and
session ports. `labnet` attaches to a tap when it appears and its name is in the
table. A tap that is not in the table is ignored, so that VM has no network.
`incus restart` deletes and recreates a tap with the same name but a new
ifindex, so `labnet` watches for links appearing and re-attaches. A reboot
inside the guest only takes the link down for a few seconds, which `labnet`
waits out.

A tap is used only if it really is a TAP that is in no bridge, so a snapshot
can never make `labnet` attach to a host interface. Before `labnet` reads a
tap it installs a tc filter that drops everything at the tap's ingress: the
host kernel never processes a frame from a VM, and `labnet`, which sees frames
before tc, is unaffected. The filter stays on the tap while `labnet` restarts.

Every other TAP on the host gets the same filter, whether or not it is in the
table. On the lab host every TAP is a VM NIC, and the `lab` project still lets
the backend's certificate create NICs `labnet` would not recognise (see
[Security](#security)). Such a VM simply has no network.

A frame whose source MAC does not match its port is always dropped, and so is
anything that is not IPv4 or ARP (802.1Q-tagged frames included, which
`AF_PACKET` sees untagged; `labnet` reads the tag from `PACKET_AUXDATA`). The
source IP rule depends on the profile flag `allow_spoofing`:

- **Off (the default):** a VM may only use its own address, in IP and in ARP.
- **On:** frames switched *within the group* may use any host address of the
  group's /24 (never `.0`, `.1` or `.255`). ARP poisoning and man-in-the-middle
  exercises work inside the group. Anything `labnet` answers or routes (the
  gateway, DHCP, DNS, Access, peering and egress) still needs the VM's
  exact address, so a spoofed address never leaves the group and can never take
  over another VM's Access session.

That replaces the per-VM IP filter, MAC filter and IPv6 ND/RA settings.

### Within a group

If the group's profile has `allow_same_group`, `labnet` switches frames
across that group's ports, broadcasts included, so a "build a network and
attack it" profile still sees one LAN. If not, frames between the group's VMs
are dropped. Frames are only ever forwarded to ports in the same group.

There is no MAC learning. Every MAC is in the snapshot and source MACs are
enforced, so the forwarding table is static, keyed by (group, MAC). Unknown
unicast is dropped, not flooded.

### Gateway services

Addressing stays as it is: each group has `10.200.<slot>.0/24`. `labnet`
answers for the group's gateway address (`10.200.<slot>.1`):

- **ARP** for the gateway address.
- **DHCP** with a fixed lease per VM. The address is assigned when the VM is
  created, so the backend knows it before the VM boots and no longer waits for
  the guest agent to report it. The lease is chosen by the port a request
  arrives on, never by the packet; requests for another client's MAC or through
  a relay are ignored. Any DHCP server reply sent *by* a VM is dropped.
- **DNS**, forwarded to the one upstream resolver (`labnet -dns`), each query
  over a fresh socket. Any name resolves, as on the V1 Gateway. Zone transfers,
  `ANY` and HTTPS/SVCB records are refused: the last two carry ECH keys, which
  would hide the TLS server name from the egress proxy. The EDNS buffer is
  capped at 1232 bytes, so an answer always fits one frame; a bigger one is
  truncated and the client retries over TCP, which goes through the egress
  proxy's stack to the upstream. An upstream that does not answer gets the VM a
  SERVFAIL. At most 32 queries per VM are in flight. Queries to any other
  resolver (UDP or TCP 53, TCP 853) are dropped as `external-dns-denied`.
- **ICMP** to the gateway address, for diagnostics and path-MTU discovery.

Each group only ever sees its own gateway address, so a VM still cannot
enumerate other groups.

### Peering

Traffic to another group's subnet is routed only if the two groups are peered
in the current snapshot. The check runs on every packet, so removing a peering
stops the flow on its next packet. No conntrack ordering trick is needed.
Peering is undirected and covers any protocol and port, as today. It is not
transitive, the peer's gateway address stays unreachable, and a VM must use
its own address to reach a peer even in a group that allows spoofing.

### Egress proxy

TCP 80 and 443 to anything outside the lab is terminated inside `labnet` with
gVisor's userspace TCP/IP stack (`netstack`), the same approach Tailscale and
wireguard-go use.

- **HTTP:** read the `Host` header.
- **HTTPS:** read the server name from the TLS ClientHello. No certificate is
  presented and nothing is decrypted.
- Check the name against the group's allowlist. If it matches, **dial the name,
  not the IP the VM was connecting to**, and splice the two connections. This is
  stricter than Squid's `host_verify_strict`: a VM cannot send an allowlisted
  name to an arbitrary address.
- Otherwise close the connection before a byte reaches the origin. This includes
  ClientHellos with no server name.
- Refuse names that resolve to private, infrastructure or campus ranges, so an
  allowlisted name cannot be pointed at the host or the campus network.

UDP 443 (QUIC), other ports to the internet, and anything aimed at
infrastructure or campus ranges are dropped. Lab traffic is never forwarded at
the IP layer: the only traffic that leaves is connections `labnet` opened
itself.

How it is built (stage 2):

- **Allowlist.** Each group carries its profile's `{domain, include_subdomains}`
  entries, matched like Squid's `dstdomain`: an entry matches itself, and with
  subdomains every name ending in `.entry`. Names are compared lower-case on
  dot boundaries, so `evilexample.com` never matches `example.com`. An empty list
  means no web access.
- **Finding the name.** `crypto/tls` parses the ClientHello and is stopped right
  after it, before anything is sent back; a hello split over several records
  works. HTTP takes the `Host` of an origin-form request; absolute-form requests,
  `CONNECT`, the HTTP/2 preface and duplicate `Host` headers are refused as
  `no-server-name`. A refused HTTP request gets a short `403`, as from Squid; a
  refused TLS connection is closed.
- **Resolving.** The name is resolved once through the upstream resolver. If
  any address is private, infrastructure, campus or one of the host's own, the
  name is refused (`private-address`). `labnet` dials an address it checked, at
  the port the VM used, and checks it once more just before connecting, so a
  name that changes its answer between lookups cannot redirect the dial.
- **A second layer.** Every socket the proxy dials carries a mark, and
  `host-guard.nft` rejects marked connections to the same private ranges and to
  any of the host's own addresses, whatever `labnet` decided.
- **Limits.** 64 open connections per VM and 4096 in total; a VM over its limit
  gets a reset (`over-limit`). Buffers are fixed at 64 to 128 KB per direction.
- **Revocation.** Every policy push re-checks every open proxied connection,
  and closes those whose name left the group's allowlist or whose VM left the
  policy. Squid was restarted for the same effect.
- **What it cannot see.** Once TLS is up, the proxy cannot see what is said
  inside it. An allowlisted name on a shared CDN can front other names on that
  CDN (domain fronting, HTTP/2 connection coalescing), and later requests on a
  plain HTTP connection reach the same server unchecked. Squid without
  decryption had the same limit: the allowlist decides which server `labnet`
  connects to, not what is said to it.

### Access

`labnet` creates one host interface, `labnet-access`: a TAP that disappears with
the process, together with its address and route. The host side holds the
Access address `10.200.255.2/30` and routes `10.200.0.0/16` through `labnet`'s
router address `10.200.255.1`. Slot 255 is reserved for it, so no group can use
`10.200.255.0/24`. The clients that need the network, `vm-web-proxy` and the
SSH terminal bridge, sit on their own Docker network, `lab-access`, created
with the bridge name `br-lab-access`. `labnet` learns the host's MAC on
`labnet-access` from the frames the host sends there rather than once at
creation, because systemd-udevd replaces a new interface's MAC moments after it
is created (found when stage 1 ran on real Incus taps).

Inside `labnet`, Access may reach a VM only on that VM's session ports, plus
ICMP echo. From a VM, `labnet` passes only TCP *from* a session port with ACK
set, and echo replies: a bare SYN is dropped, so a VM cannot even start a
connection to Access, whatever source port it picks.

`labnet` is stateless, so that rule alone cannot stop a stray ACK. The host's
conntrack is what makes "a VM can never open a connection to Access" true.
`labnet/host-guard.nft` is loaded once by the installer and never changes:

- from `labnet-access`, the host accepts only `ct direction reply`,
  established; nothing reaches a host socket or a Docker-published port;
- only `br-lab-access` may send into `labnet-access`, and the host itself never
  opens a connection into it;
- lab addresses never leave through any other interface, and an `unreachable`
  route for `10.200.0.0/16` keeps it that way while `labnet` is stopped;
- traffic into the lab is masqueraded to the Access address;
- everything arriving from `lnt-*` is dropped at `prerouting` and ARP `input`,
  as a second layer behind `labnet`'s per-tap tc drop. Stage 0 showed why the
  tap must be closed explicitly: taps get an IPv6 link-local address that a
  guest could ping.

The namespace test suite loads this exact file and checks each of these.

### Web UI proxy

Templates with the `web` connection type keep working the same way.
`vm-web-proxy` keeps its Caddyfile and moves onto the `lab-access` network.
`labnet` admits it on the template's web port, which is that
template's session port, exactly as the per-VM firewall does today. The
endpoint's upstream becomes `vm-web-proxy:9443` on a Docker network. The
backend reads the VM's address from the database instead of asking the guest
agent.

The proxy trusts the `X-Target-Host` header, so port 9443 is never published on
the host, and only the endpoint shares a Docker network with it.

### Sessions

Students reach their VMs in the browser without Guacamole:

- **Desktops** (Windows, Kali's GUI): the VM's own screen, over SPICE through
  the Incus console API, the way Proxmox shows a VM's screen with noVNC. It
  needs no network path, no RDP server and no stored credentials: the student
  logs in at the VM's own login screen. One tab shows the screen at a time:
  opening it in a second tab takes it over, and the first offers to
  reconnect (found in stage 3c; SPICE keeps one viewer).
  The backend proxies the console websocket with its restricted Incus
  certificate after checking that the student owns the VM; the browser never
  talks to Incus. Incus accepts a console's websockets only from the
  certificate that opened it, so this is enforced by Incus as well.
- **SSH templates:** an xterm.js terminal over real SSH. A small bridge, its
  own container `ssh-bridge`, opens the SSH connection through
  `labnet-access` with the VM's own login, so sessions are ordinary logins
  and several can run at once. It is kept out of the backend because the SSH
  server it talks to is the student's. The endpoint asks the backend
  (`/instances/ssh-auth`) before handing it a socket.
- **Fallback:** the serial console (`ttyS0`), also through the Incus
  API, for when a guest's network is broken. It needs a login on the serial
  port in the image (Alpine has one; the Kali template does not yet, see
  [Stage 3c results](#stage-3c-results)).
- **Web templates:** `vm-web-proxy`, unchanged.

Incus `exec` is not offered to students: it starts a shell without logging in,
which would defeat privilege-escalation exercises.

### Stateless forwarding

Switched and routed traffic is decided packet by packet from the policy table.
`labnet` keeps no per-connection state for it. A restart is therefore about a
second of packet loss that TCP retransmits through: remote-desktop sessions and
VM-to-VM connections survive it. Only connections through the egress proxy,
which `labnet` terminates itself, are cut.

### Rate limits

Each tap has a packet-rate cap, so one VM flooding its group cannot consume the
CPU that forwards everyone else's traffic. A GSO super-frame is charged per
segment and a flood per copy. Incus limits each VM's CPU and disk I/O for the
same reason.

### Seeing what happened

`labnet` keeps a small ring buffer of recent decisions per port
(`GET /ports/{tap}/log`, 256 entries), and the admin UI shows it per VM in
stage 3. A decision that repeats the previous one only raises its count, so a
flood cannot push the history out. It covers traffic between VMs as well as
egress:

- drops, with the reason: `example.com not on allowlist`, `QUIC`,
  `cross-group, no peering`, `same group, allow_same_group off`, `rate limit`
- a summary of the flows a VM started: to which address, protocol and port,
  how often and when. It is updated only on a flow's first frame (a SYN, a UDP
  datagram, an echo request), so the bulk forwarding path is untouched. Byte
  totals come in stage 3 with the admin view

"Why can my VM not reach X" becomes a lookup instead of a debugging session. A
per-port packet capture endpoint, admin only, covers the cases the summary does
not; it comes in stage 3 with the admin view. Server names reach the log only
after they pass the same validation as allowlist entries.

### Counters

The drop classes keep today's names (`cross-group-denied`, `quic-denied`,
`external-dns-denied`, `lab-egress-denied`, `proxy-bypass-denied`) and are
exposed as Prometheus metrics, so dashboards and reports still say which rule
refused a connection. Today they are only nftables rule comments on the
Gateway; nothing exports or reads them, so only the names carry over.

`labnet` serves them on its Unix socket at `GET /metrics` as
`labnet_drops_total{port,reason}`, next to `labnet_rx_frames_total`,
`labnet_tx_frames_total`, `labnet_access_frames_total{port}` and
`labnet_proxy_connections`. The Access count is the frames Access sent a VM:
an SSH terminal or web UI in use. The backend stops a running VM when it stops
moving and no console is open either, for `settings.instances.idleStopMinutes`
(60 by default; `backend/src/idle.ts`). The backend appends
them to its own token-protected `/metrics` in stage 3, so there is one scrape
target and no new listener on the host. New reasons cover what the V1 Gateway
did not count: `domain-denied`, `no-server-name`, `private-address`,
`upstream-failed`, `dns-denied` and `over-limit`. One difference: a non-web
connection from a VM to the management network is counted as
`lab-egress-denied`, where the V1 Gateway's catch-all counted it as
`cross-group-denied`.

## How policy reaches labnet

```mermaid
sequenceDiagram
    participant API as Backend
    participant DB as PostgreSQL
    participant LN as labnet

    API->>DB: Commit the change (VM created, peering edited, ...)
    API->>DB: Read the full policy snapshot
    API->>LN: PUT /policy (snapshot with its generation)
    LN->>LN: Validate, save, then swap the table atomically
    LN-->>API: 200, revision now live
    Note over LN: On start: load the saved snapshot.<br/>The backend pushes whenever GET /policy<br/>differs from the database
```

- **Full snapshot, never a diff.** It is small (hundreds of VMs at most). Each
  carries a `generation`, a Postgres sequence value read in the same
  transaction, and `labnet` refuses one older than what is live (409), so two
  racing pushes cannot leave the older one live. The revision is the SHA-256
  of the document, so the UI can show what is live.
- **Fail closed.** A snapshot that fails validation is rejected and the previous
  one stays live. With no snapshot at all, `labnet` forwards nothing.
- **Saved to disk.** Every accepted snapshot is written to a local file (temp
  file, fsync, rename) before it goes live. On start `labnet` loads that file;
  it never fetches anything. The backend compares `labnet`'s live policy
  (`GET /policy`) with the database on its own start, every 10 seconds and
  after every policy change, and pushes when they differ. That also catches a
  `labnet` restored from an older file and edits made outside the app. After a
  database restore the sequence is behind `labnet`'s saved generation, so the
  backend moves it past. A restart while the backend is down does not leave
  the lab dark, and a restart cannot lose a change.
- **Local only.** The policy API listens on a Unix socket shared with the
  backend container. It is not reachable from the network.

There is no observe-and-repair loop, because nothing else writes `labnet`'s
state.

## What a VM can reach, before and after

Every row of [the lab network table](/architecture/lab-network#what-a-vm-can-reach)
stays true. Only the enforcement point changes.

| From a lab VM to | Result | Enforced today by | Enforced by labnet in |
| --- | --- | --- | --- |
| Its own gateway, DHCP and DNS | Works | dnsmasq per VLAN | Gateway services |
| Allowlisted domain, HTTP or HTTPS | Works | Squid | Egress proxy |
| Domain not on the allowlist | Refused | Squid | Egress proxy |
| UDP 443 (QUIC) | Dropped | Gateway nftables | Drop rule |
| External DNS resolver | Dropped | Gateway nftables | Drop rule |
| Any other internet port | Dropped | Gateway nftables | Drop rule |
| Another VM in the same group | Per `allow_same_group` | Per-VM `.fw` | Within-group switch |
| Another group, unpeered | Dropped | Gateway forward chain | Peering check |
| Another group's gateway address | Dropped | Per-interface input rules | Only its own gateway exists |
| The host, management or campus | Dropped | Gateway nftables | Drop rule, plus the per-tap tc drop and `host-guard.nft` |
| Spoofed source address | Dropped | Per-VM IP filter | Port table |
| Answering DHCP | Dropped | Per-VM `.fw` | DHCP reply drop |
| Opening a connection into Access | Dropped | Per-VM `.fw` | Access rules (no bare SYN), and the host's conntrack guard |

## Initial setup

The goal is that a fresh host needs one command and no runbook.

```bash
# A fresh Debian VM with nested virtualization on and one empty second disk
git clone <this repository> /srv/virtual-lab && cd /srv/virtual-lab
sudo ./install.sh --domain virtuallab.knf.vu.lt --pool-disk /dev/sdb
```

`install.sh` is idempotent: running it again repairs or upgrades and never
overwrites a secret or a pool that already exists. `install.sh --check` only
runs the preflight.

| Step | What `install.sh` does |
| --- | --- |
| Preflight | Checks `/dev/kvm` (nested virtualization), RAM, that the pool disk is empty, DNS for the domain |
| Packages | Installs Docker, Incus and `genisoimage` from the Debian repositories. Incus needs `genisoimage` for cloud-init seeds, and nothing else pulls it in |
| Incus | `incus admin init --preseed`: `core.https_address` on `10.10.13.1:8443`, the dummy interface `lab-api` that only the stack's exit container may reach (`deploy/host.nft`), a ZFS pool on the pool disk with `storage.images_volume` on it, a `restricted=true` `lab` project with `restricted.devices.nic=allow` and `restricted.networks.access=none` (see [Security](#security)), no managed network. The backend builds every device itself (root disk, the p2p NIC with `mtu=1500`, the cloud-init seed disk) and sets boot firmware per VM from the image's `firmware` property |
| Backend credentials | Creates a TLS client certificate restricted to the `lab` project and adds it to the Incus trust store |
| Secrets | Generates `.env` with random secrets if it does not exist |
| Host guard | `virtual-lab-guard.service`, at boot before Docker, Incus and `labnet`: loads `labnet/host-guard.nft` and `deploy/host.nft`, adds the `unreachable 10.200.0.0/16` fallback route and the `lab-api` address. Sets `arp_ignore=1` and `arp_announce=2` |
| `labnet` | Built in Docker (no Go on the host), installed as `labnet.service`, started before Incus |
| Stack | `docker compose up -d`: endpoint, backend, postgres, `ssh-bridge`, the web proxy and the exit |
| First admin | Creates the admin account and prints its password once |
| Verify | Calls the readiness endpoint and prints the result |

`labnet` runs as a systemd service, as root with only the `NET_ADMIN` and
`NET_RAW` capabilities. It creates `labnet-access` and its route itself on
start. This was going to be a Compose service, to keep one deployment
mechanism; stage 4 found three reasons against: `labnet` writes `/proc/sys`,
which Docker mounts read-only; it must be forwarding before Incus restarts a
VM at boot, which systemd ordering gives directly; and it owns host
interfaces. `runUpdateThisStack.sh` still updates it: it rebuilds the binary
and restarts the service only when the binary changed.

What disappears from today's setup:

| Today | After |
| --- | --- |
| Hyper-V MAC spoofing on the vSwitch | Not needed |
| Install Proxmox, switch repositories, write `/etc/network/interfaces` | Install Debian |
| `setup-proxmox-host-network.sh` (DHCP, NAT, forwarding) | Not needed |
| OpenTofu workspace, API token, `prod.tfvars`, three guests | Not needed: there are no guests to build |
| Gateway packages, interface names, bootstrap mode | Not needed |
| Five SSH principals, forced commands, `install-forced-commands.sh` | Not needed |
| Datacenter firewall, node rules, dead-man's switch | Not needed |
| Three Proxmox API tokens with privilege separation | One restricted Incus certificate, created by the installer |
| Guacamole installed by hand into LXC 200 | Not needed: sessions use the VM console and a web SSH terminal |
| About 40 `.env` values, many of them addresses and key paths | Domain and secrets, generated |
| Flip to `active`, then Gateway, trunk and Access applies in order | Not needed: `labnet` loads policy on start |

Three smaller pieces complete the picture:

- **Templates:** `scripts/import-template.sh disk.qcow2 <name> [--legacy-bios]`
  wraps the metadata (`firmware: legacy-bios` among the image properties) and
  `incus image import`. The admin UI's template form
  lists Incus images to pick from instead of asking for a typed ID.
- **Backup and restore:** `scripts/backup.sh` writes a Postgres dump and
  `incus image export` for each template to one
  directory. `install.sh --restore <dir>` rebuilds a host from it. Disaster
  recovery becomes "install Debian, run one command".
- **Readiness** shrinks to four checks: Incus reachable and the pool is
  copy-on-write, `labnet` is running the current revision, `host-guard.nft` is
  loaded, and DNS and TLS for the domain work.

A development host is the same command with a different domain. `labnet`'s own
tests need no host at all (see [Security](#security)).

## Migrating templates

Production has four templates:

| Template | Proxmox | Login | Status in stage 0 |
| --- | --- | --- | --- |
| Kali Linux (9000) | i440fx, SeaBIOS, virtio-scsi, virtio NIC, cloud-init drive | `user`, password from cloud-init | Boots, cloud-init applies, SSH and xrdp work |
| OpenVAS (9002) | As Kali, no cloud-init drive | Its web UI | Not tested |
| Windows 10 Vulnerable (9004) | As Kali, no cloud-init drive | Fixed `knf`/`knf` | Boots on q35 unchanged, DHCP, RDP answers |
| Windows 7 Ransomware (9001), hidden | i440fx, **SATA disk**, **e1000 NIC** | Fixed `knf`/`knf` | Needs `virt-v2v`, then boots, DHCP, RDP answers |

| Difference | In Incus | What to do |
| --- | --- | --- |
| Disk format | Needs a qcow2 image | Stream the volume with `dev-remote.sh export-disk`, which activates the deactivated base volume for the read |
| Legacy BIOS | VMs boot UEFI by default | The image property `firmware: legacy-bios` makes the backend set `security.csm=true` and `security.secureboot=false` on each VM. No guest change |
| Machine type | Always q35 | Nothing. Kali, Windows 7 and Windows 10 all moved from i440fx without a guest change |
| Disk bus | VirtIO SCSI, virtio-blk, NVMe or USB; no SATA | Nothing for virtio-scsi templates. Windows 7 goes through `virt-v2v` |
| NIC model | virtio only | Nothing. Windows 7's existing virtio drivers take over after `virt-v2v` |
| Cloud-init | NoCloud seed disk | Linux works, given two things the backend now always sends (stage 3b): a `cloud-init:config` disk, without which a VM's cloud-init finds no datasource, and a network-config that asks for DHCP on the NIC's MAC, without which the Kali image came back up on a static address left from Proxmox. The Windows templates do not use it today |
| Guest-agent IP discovery | Not needed | `labnet` assigns the address |

Steps:

1. **Export** each template and build image with
   `DEV_REMOTE_HOST=<host> ./scripts/dev-remote.sh export-disk <vmid>`, streamed
   into a qcow2 through `qemu-nbd`. `labnet/spike/save-template.sh` does this,
   plus the Windows 7 conversion, `virt-sparsify` and zstd compression. It
   leaves one folder per template in the git-ignored `v2-templates/`, with the
   qcow2, its `metadata.yaml` and a `SHA256SUMS` file. Those folders were made
   on 2026-12-19 and are what the new production host imports. Re-run the
   script before cutover if a template changes.
2. **Convert Windows 7** with
   `VIRTIO_WIN=virtio-win-0.1.173.iso virt-v2v -i disk ... --block-driver virtio-scsi`.
   That needs `rhsrvany.exe` in `/usr/share/virt-tools`; see
   [Stage 0 results](#stage-0-results).
3. **Import** with `scripts/import-template.sh`.
4. **Schema** (done in 3b). `templates.proxmox_id` became `templates.image`,
   the Incus image alias; migration 003 maps the four production VMIDs to the
   `v2-templates` names, which are the aliases to import under. Each template
   also has `cpu` and `memory_mib` (2 and 4096 by default). Firmware comes
   from the image's `firmware` property. `nic_model` is dropped.
5. **Test each template:** it boots, gets its address from `labnet`, the
   cloud-init user and password apply where used, and its console, SSH
   terminal or web UI works.

If random VM passwords are extended to Windows, the Windows build images also
need cloudbase-init with `NoCloudConfigDriveService` and `UserDataPlugin`.

**After the migration** (added 2026-12-22): templates are built on the lab
host, so Proxmox is not needed for them again. An admin starts from a VM (one
from an existing template, one from an imported distribution cloud image, or
an empty one booting an installer ISO from `scripts/import-iso.sh`), prepares
it, and uses **Save as template**: Incus publishes its disk as a new image,
marked with the VM's firmware, and the backend creates a hidden template
(`Instances.saveAsTemplate`; `scripts/publish-template.sh` on the host). See
[Linux templates](/templates/linux) and [Windows templates](/templates/windows).

## What changes in the repository

| Goes away | Stays | Changes or is new |
| --- | --- | --- |
| Almost all of `backend/src/network/`: renderers, appliers, observers, drift reconciler, reconciliation attempts | Lab profiles, allowlists, peerings and their admin UI | New `labnet/`: one Go module, one static binary, one container image |
| `infra/access/`, `infra/gateway/`, `infra/opentofu/` | `network_groups` lifecycle and the subnet slot | `backend/src/proxmox/` becomes a much smaller Incus client |
| `scripts/setup-proxmox-host-network.sh`, `install-forced-commands.sh`, `manage-lxc-workload.sh` | `runUpdateThisStack.sh`, the Compose stack, Fluent Bit, the exit proxy | New `install.sh`, `scripts/import-template.sh`, `scripts/backup.sh` |
| `settings.network.mode` and the `legacy` and `dry-run` paths | Prometheus metrics, with the same drop-counter names | `network_groups` is an owner, a profile and a slot. `instances` gains `ip_host` and `vm_password`; its address, MAC, tap and Incus name are derived. The `proxmox_*` gauges become `incus_*` gauges |
| The production-rebuild runbook, Guacamole and `backend/src/guacamole/` | Template build guides | `vm-web-proxy` moves into `docker-compose.yml`. New console and SSH-terminal session routes |

## Failure modes

| Failure | Today | After |
| --- | --- | --- |
| A policy change | Reloads shared config, briefly disturbing every group | Atomic swap, no reload. Other groups see nothing |
| A failed change | Group stranded in `error` until a later apply | Snapshot rejected, previous policy stays live, the API call fails |
| Backend down | Policy frozen. Drift goes unrepaired | Policy frozen. Nothing can drift |
| `labnet` crashes or is updated | Not applicable | All lab traffic pauses, **including within a group**, for about a second. Forwarding is stateless, so remote-desktop and VM-to-VM connections resume. Connections through the egress proxy are cut |
| Gateway VM 202 down | Egress and cross-group traffic stop. Same-group traffic keeps working | Not applicable: there is no Gateway VM |
| Stack update | Lab traffic unaffected | Unaffected unless `labnet` itself is updated, which is the one-second pause above |

The crash row is a real regression: today, traffic inside a group is untouched
by a Gateway outage. In exchange, every group stops being exposed to every other
group's changes.

## Security

`labnet` becomes the isolation boundary in a lab where students are taught to
attack networks, and it now runs on the host itself. That is the main risk of
this proposal. Mitigations:

- **Memory safety.** Go rules out the memory-corruption bugs that make packet
  parsers dangerous. What remains is logic bugs, which tests can target, and
  panics, which are recovered per frame: a bad frame costs that frame, never
  the process.
- **The isolation matrix is a test suite** (`labnet/nstest/`). The test binary
  re-runs itself in a user and network namespace that plays the host, with
  `host-guard.nft` loaded. Each VM is a namespace behind a veth named like an
  Incus tap, and Access is a namespace behind `br-lab-access`. Every blocked
  row also asserts the drop counter for its reason. It needs no root and no
  hypervisor, so it runs on a laptop and in CI.
- **One decision function.** All forwarding goes through one pure function
  `decide(policy, port, vnet header, frame) → action`, with a table test per
  single-frame row and a fuzz target that checks it never panics and never
  forwards a frame whose source MAC is not the port's.
- **The virtio header is rebuilt, never copied.** A guest chooses the header's
  GSO and checksum fields, and a kernel that segments or checksums with bad
  values is a known crash path (CVE-2024-43897). `labnet` accepts only no GSO
  or TCPv4 GSO, checks the offsets against its own parse, enforces a minimum
  segment size, and writes a header it built itself.
- **Fuzzing.** Go's built-in fuzzer runs on `decide`, the DNS query check, and
  the server-name readers for TLS and HTTP. The ClientHello parser itself is
  `crypto/tls`'s, not a hand-written one.
- **Least privilege.** `labnet` holds only `NET_ADMIN` and `NET_RAW`. The
  backend talks to Incus with a certificate restricted to the `lab` project,
  not through the Incus socket, which would be root on the host. The project
  is `restricted=true`, which blocks `raw.qemu`, disks outside the pool and
  privileged settings.
- **The NIC gap, closed in stage 3a.** p2p NICs need
  `restricted.devices.nic=allow`, which on its own would also allow a macvlan
  NIC on the host's uplink: a compromised backend could put a VM on the campus
  network next to `labnet`. Incus has no p2p-only setting, but with `allow` a
  NIC's `parent` or `network` must still be listed in
  `restricted.networks.access`. The `lab` project sets that to `none`, a name
  no network has. Tested as the restricted certificate on Incus 6.0.4:

  | Attempt | Result |
  | --- | --- |
  | p2p NIC, `host_name=lnt-*` | Allowed |
  | macvlan, ipvlan, bridged, physical or sriov with a parent; any managed `network=` | Refused: "Network not allowed in project", also through the project's profile |
  | Proxy, unix-char, USB devices; a disk not backed by the pool; `raw.qemu` | Refused |
  | Changing the project's `restricted.*`, other projects, server settings | Refused |
  | routed NIC without a parent; p2p with another name or with `ipv4.routes` | **Allowed** |

  The last row cannot reach the campus at layer 2, but it is a TAP on the host
  that `labnet` would not have recognised, so its frames reached the host
  kernel. `labnet` therefore puts its ingress drop on every TAP on the host, not
  only those in the policy: a routed VM that reached the host before `labnet`
  started could not once it ran, and still could not after `labnet` stopped.
  The backend's Incus client also builds the only NIC itself, so it never asks
  for any other kind. What remains: a VM started while `labnet` has never run
  is open until `labnet` starts, so the installer starts `labnet` before
  Incus (stage 4).
- **Small dependency set.** `vishvananda/netlink` (tc, links, addresses) in
  stage 1; gVisor `netstack` in stage 2, pinned to a commit of its generated
  `go` branch (tagged versions do not build without Bazel; CI checks the pin),
  which needs Go 1.27.3. DNS uses `x/net`'s `dnsmessage`, already a dependency,
  and the metrics are written by hand, so neither `miekg/dns` nor the Prometheus
  client is needed.
  DHCP is written by hand: a pool-less server keyed by port is about 150 lines,
  and the rules above leave nothing a general library would add. Tests also use
  `vishvananda/netns` and an independent DHCP client, `insomniacslk/dhcp`.
- **No kernel path.** Each tap has a tc drop at its ingress, installed by
  `labnet` before it reads the tap, and `host-guard.nft` drops everything from
  `lnt-*` again. Either alone keeps the host kernel from processing a VM's
  frames; the test suite checks both, and each without the other. Stage 0 is
  why: taps get an IPv6 link-local address that a guest could ping, and no
  sysctl default is something to rely on.

## Performance

All forwarding happens in userspace (`AF_PACKET` on each tap). Stage 0 measured
a two-port spike between two VMs with `iperf3`, under KVM nested in KVM:

| Setup | One stream | Four streams | Spike CPU |
| --- | --- | --- | --- |
| `PACKET_VNET_HDR`, guest offloads on | 20 to 21 Gbit/s | 15 to 18 Gbit/s | about 65 % of one core |
| No vnet header, guest checksum and segmentation offload off | about 5 Gbit/s | about 5 Gbit/s | about 87 % |
| No vnet header, guest offloads on | TCP fails | | |

So `labnet` reads and writes every tap with `PACKET_VNET_HDR`. Each frame then
carries a 10-byte virtio-net header, and it can be a GSO super-frame of up to
64 KB with an unfinished checksum. In the measurement more than half the frames
were larger than 1514 bytes. The frame parser and the decision function have
to handle both. The receive buffer must be at least 64 KB plus the header, and
truncation must be detected with `MSG_TRUNC`.

Remote-desktop sessions and allowlisted web traffic are far below these
numbers. A profile that floods traffic between VMs in the same group now costs
host CPU, which is what the per-tap rate limit bounds. The Hyper-V number comes
at the stage 6 cutover.

## Stages

All of this happens on the `V2` branch. Each stage ends with something that can
be checked. Production is never
modified: the new system is installed fresh on a new Hyper-V VM, and the
current one keeps running until the switch.

| Stage | Work | Done when | Touches |
| --- | --- | --- | --- |
| **0. Prove the unknowns** (done 2026-12-19: go, see [Stage 0 results](#stage-0-results)) | A throwaway Debian + Incus VM. A 100-line spike that forwards frames between two VM taps with `AF_PACKET`, measured with `iperf`. Export one Kali and one Windows template and boot them with `legacy-bios`. Check cloud-init on both, and one e1000 template | Every stage 0 belief has an answer, and throughput is known. Go or no-go | A scratch VM |
| **1. `labnet` switch** (done 2026-12-19) | CI workflow. Port table, within-group switching, ARP, DHCP, the Access path, the policy API with its saved snapshot, per-tap rate limits. Namespace test suite | The suite passes for same-group, cross-group, spoofing and Access rows | Laptop and CI only |
| **2. `labnet` egress** (done 2026-12-19) | DNS, the egress proxy, peering, drop counters, the per-port decision log, fuzzing | The suite covers every row of the isolation table | Laptop and CI only |
| **3. Backend** (3a done 2026-12-19: Incus client, migrations, policy push. 3b done 2026-12-19: VMs on Incus, V1 network and Proxmox deleted, see [Stage 3b results](#stage-3b-results). 3c done 2026-12-19: browser sessions, Guacamole deleted, the stage 3 UI, see [Stage 3c results](#stage-3c-results)) | Incus client in place of the Proxmox client. MAC and address allocation. Snapshot push. Schema changes. Template form lists Incus images. Per-VM traffic view in the admin UI. Delete the mode switch. The stage 3 items from [Improvements bundled with V2](#improvements-bundled-with-v2) | Backend tests pass against a local Incus | The repository |
| **4. Installer** (done 2026-12-20, see [Stage 4 results](#stage-4-results)) | `install.sh`, the single Compose stack with `labnet` and `vm-web-proxy`, `import-template.sh`, `backup.sh` with its nightly timer, restore | A fresh VM goes from nothing to a student opening a remote desktop with one command | A scratch VM |
| **5. Templates** (changed 2026-12-22: no development host and no soak; nested virtualization is known to work on the Hyper-V host, and the cutover keeps DNS rollback) | Import all four templates in a scratch VM and run the template checks (`vite/e2e/templates.spec.ts`) and the isolation matrix | Every template passes its test | A scratch VM |
| **6. Production cutover** | Prepare Windows templates on the current host and export all templates. Run `install.sh` on a **new Hyper-V VM**. Import templates, then production's templates, lab profiles and admins (`dev-remote.sh dump-config`, taken 2026-12-22 into `v2-templates/production-config/`; migrations 002–004 were checked against it. The database is not copied: students come back on their first SSO login). Before DNS moves: `lab-remote.sh check`, the isolation matrix, the template checks and an `iperf` between two VMs. Point DNS at the new VM | The checks pass and one real class has run | A new production VM |
| **7. Delete** (docs done 2026-12-22, ahead of the cutover: V1 stays documented on `main`) | Remove the old runbook and rewrite the architecture pages. (The old network code, `infra/access`, `infra/gateway`, `infra/opentofu` and the old host scripts already went in stage 3b) | The diff is mostly deletions | The repository |

Stages 1 and 2 need nothing from stage 0 except the go decision, so `labnet`
work can start while templates are being tested. Stage 3 can overlap stage 2.

**Rollback.** The current production VM is never modified. Until it is
switched off, rolling back is pointing DNS at it again. Little data moves:
templates, lab profiles and the admins, not the database. Students come back
on their first SSO login. Student VMs are short-lived and are not
migrated, so the switch happens when none are needed. The old VM is deleted
only after stage 7.

## Improvements bundled with V2

These are not part of the network or host change, but the rewrite touches the
same code, so they are done on the same branch.

| Improvement | Today | In V2 | Stage |
| --- | --- | --- | --- |
| **Browser sessions** | Guacamole, with `max-connections-per-user` set to 1 on every connection (`backend/src/guacamole/api.ts:507`), so a second tab is refused | The VM's own console over SPICE through the Incus API for desktops; an xterm.js terminal over real SSH, bridged by the backend through `labnet-access`, for SSH templates; the serial console as a no-network fallback for Linux; `vm-web-proxy` unchanged for web templates. Guacamole is removed. See [Sessions](#sessions). Done in 3c | 3 |
| **Random VM passwords** | Every VM's login is `user` with the owner's user ID as the password | A random password per VM, stored with the instance and shown to the owner with a copy button on the instance page. Generated, set through cloud-init and served to the owner in 3b; the copy button came in 3c | 3 |
| **CI** | No workflows. Tests run only when someone remembers | A workflow on every push: backend tests and type-check, frontend lint and build, `labnet` unit tests, fuzz seeds and the namespace suite | 1 |
| **Frontend tests** | None | A few end-to-end checks: log in, create a VM, open a session, copy the password, admin edits a profile. Done in 3c (`vite/e2e`, Playwright, opt-in: they need the whole lab running) | 3 |
| **Scheduled backups** | Postgres is dumped only during a deploy | `scripts/backup.sh` runs nightly from a systemd timer and keeps the last 14 days on the host. Nothing is copied off the host | 4 |
| **Migrations** | Idempotent `ALTER` statements appended to `schema.sql` | Numbered SQL files and a small runner that records what has been applied. `schema.sql` becomes migration 1 (done in 3a) | 3 |
| **Wedged remote desktop** | xrdp on Kali clones intermittently rejects the handshake until the guest is rebooted. Cause unknown | The console does not use xrdp, so the session keeps working. A "reboot" action on the instance page. Done (the screen in 3c, reboot in 3b) | 3 |
| **Smaller instance routes** | `instances.route.ts` is 1,164 lines mixing routing, caching and provisioning | Provisioning moves to its own module when it is rewritten for Incus. The route file only routes | 3 |

Local-only backups protect against a bad deploy or a mistake, not against
losing the host's disk. That is an accepted limit.

## Stage 0 results

Checked on 2026-12-19 in a scratch Debian 13 VM (Incus 6.0.4, ZFS 2.3 through
DKMS, kernel 6.12) on a workstation, so KVM nested inside KVM, not inside
Hyper-V. The production templates 9000, 9001 and 9004 were streamed read-only
from the production host. The spike is `labnet/spike/`; the scripts that built
the scratch VM and copied the templates are next to it.

**Decision: go.** Every belief holds or has a working replacement. Two
findings change the design: the host kernel path and the macvlan gap, both
under [Security](#security).

| Belief | Result | What was found |
| --- | --- | --- |
| A `nictype=p2p` tap, attached to nothing, usable with `AF_PACKET` | **Verified**, with two changes | The tap has no master, no IPv4 address and `vnet_hdr` on. The device needs `mtu=1500` set explicitly, or Incus 6.0.4 fails to start it (`ip link set mtu 0`). A reboot inside the guest takes the tap link-down (`ENETDOWN`). `incus restart` deletes and recreates it with a new ifindex (`ENXIO` on the old socket), so `labnet` must re-attach by name |
| `security.csm=true` boots the templates on q35 | **Verified** | Kali, Windows 7 and Windows 10 all boot on q35 with SeaBIOS. All three moved from i440fx without a guest change, apart from Windows 7's driver conversion below |
| Userspace forwarding of at least 1 Gbit/s | **Verified, by a wide margin** | 15 to 21 Gbit/s between two VMs, at about 65 % of one core, with `PACKET_VNET_HDR` on both sockets. Without the vnet header it reaches about 5 Gbit/s only if guests turn off checksum offload. With offload on, TCP fails at the handshake. See [Performance](#performance) |
| NoCloud sets user and password | **Verified for Linux; changed for Windows** | Kali's hostname, user `user`, password and static address all applied from `cloud-init.user-data` and `cloud-init.network-config`. No production Windows template uses cloud-init: both log in with fixed `knf` credentials. cloudbase-init only matters if random passwords are extended to Windows |
| e1000 through a `raw.qemu` override | **Changed: not needed** | The only e1000 template is Windows 7 (9001), which also uses a SATA disk. Incus cannot do either: disks are virtio-scsi, virtio-blk, NVMe or USB, and NICs are virtio only. The template already had virtio drivers, so `virt-v2v` made them boot-start in under a minute. After that it boots on virtio-scsi and virtio-net, takes a DHCP lease and answers RDP |
| A certificate restricted to one project is enough | **Verified, with a gap** | The restricted certificate imported images and created, configured, started, restarted, `exec`ed into and deleted VMs, all in a `restricted=true` project. It is refused `raw.qemu`, disks outside the pool, other projects and server settings. But p2p NICs need `restricted.devices.nic=allow`, which also allows a macvlan NIC on the host's uplink |

Other findings, for stage 4 and the template migration:

- **Proxmox template disks are deactivated.** Base volumes carry the
  activation-skip flag, so `pvesm path` points at a device node that does not
  exist. `scripts/dev-remote.sh export-disk` activates the volume for the read
  and deactivates it afterwards. At about 46 MB/s, 9000 took 12 minutes and
  9004 took 33 minutes.
- **Real data is small.** Kali holds 15 GiB of its 32 GiB (7.1 GiB after ZFS lz4
  compression), Windows 7 holds 8 GiB of 32 GiB, and Windows 10 is 13.9 GiB of
  50 GiB after compression. Each Incus image is stored twice, as the uploaded
  file and as the unpacked volume.
- **`virt-v2v` on Debian cannot convert Windows on its own.** It needs
  `rhsrvany.exe` in `/usr/share/virt-tools`, which Debian does not ship. Fedora's
  `mingw32-srvany` package has it. Use virtio-win 0.1.173, the last release with
  Windows 7 drivers.
- **Incus on Debian needs `genisoimage`** for the cloud-init seed. Nothing pulls
  it in.
- **The workstation's SeaBIOS failed, not Incus's.** On QEMU 11.1 the scratch VM
  itself reset at the GRUB handover and had to boot with UEFI. Incus's own
  SeaBIOS boots were unaffected.
- **Not tested:** OpenVAS (9002), which has the same configuration as Kali and
  no cloud-init, and throughput under Hyper-V (stage 6, before DNS moves).

## Stage 3b results

Checked on 2026-12-19 in the scratch VM (Debian 13, Incus 6.0.4, ZFS), with
`labnet` running and the Kali template imported from `v2-templates`, through
the backend's own lifecycle code:

- **Create:** 30 seconds for the first VM from an image (Incus unpacks it
  once), 0.5 seconds after that (a ZFS clone). The VM answered ping about
  18 seconds after the create returned, took its address `10.200.0.2` from
  `labnet`'s DHCP, and `user` logged in over SSH with the generated password.
- **Power, sync and expiry:** stop, start and reboot changed both Incus and
  the row; the status sync matched Incus; the expiry sweep removed the VM, the
  row and the group, and `labnet`'s live policy went back to empty.
- **Two cloud-init findings,** both fixed in the backend: without a
  `cloud-init:config` disk a VM's cloud-init finds no datasource and ignores
  the user-data; and once it has one, the Kali image came up on
  `10.10.10.50`, a static address cached from its Proxmox life, until the
  backend started sending a network-config with DHCP on the NIC's MAC.
- **Metrics:** without `incus-agent` in the guest, Incus reports a VM's CPU and
  memory as 0, so the `incus_*` gauges leave zeros out; disk usage comes from
  the pool and is real. Host CPU, memory and storage are not readable with the
  restricted certificate; a node exporter on the host covers them (stage 4).
- **Ordering:** a create commits the instance's row before its VM exists, so
  the status sync can remove any lab VM that has no row (a failed create's
  leftover) without racing a create in progress.

## Stage 3c results

Checked on 2026-12-19 in the scratch VM, with the backend, the ssh-bridge,
`labnet` and a Caddy with the endpoint's routes (`labnet/spike/e2e.Caddyfile`)
all running there, and the Kali template imported:

- **The end-to-end checks pass** (`vite/e2e`, Playwright in the VM):
  - a student logs in and creates a VM from an SSH template;
  - Connect opens an SSH terminal logged in as `user`, and a command runs;
  - the screen view draws the VM's display, and the serial console attaches;
  - the copied password is the VM's;
  - an admin opens the VM's traffic and edits a profile.

  A run takes about 40 seconds, the VM's boot included. They passed three
  times in a row after the fixes below.
- **The screen** shows Kali's graphical login at 1280×800 through SPICE, with
  no RDP and no network path. A second tab takes the screen over (above).
- **The serial console** reaches Alpine's `login:`. Kali has no login on
  its serial port, so its serial console stays blank: the template needs
  `serial-getty@ttyS0` enabled when it is prepared (stage 4,
  `import-template.sh`).
- **Fixed during the run:**
  - **Long operations.** Incus 6.0 answers a `/wait` that runs out with the
    error "context deadline exceeded" instead of the running operation, so
    any operation longer than 30 seconds failed. A 6 GB image's first create
    takes longer. The client now waits again.
  - **ssh-auth through `forward_auth`.** Caddy copies the browser's
    `Upgrade: websocket` onto its check, and Node routes every upgrade
    request to the console handler, which answered 404. Other paths now go to
    the app as plain requests.
  - **A VM that is still booting.** Connect opens the terminal as the VM
    starts. The bridge now waits up to a minute for the SSH server, saying
    so, instead of failing at once. Reconnect reopens the same view.

## Stage 4 results

Checked on 2026-12-19/20 in bare scratch VMs (Debian 13 from its cloud image,
nothing else installed), with the Kali and OpenVAS templates from
`v2-templates`:

- **One command.** `install.sh --domain lab.test --pool-disk /dev/vdb --admin <id>`
  took the VM from nothing to a running lab, with all four readiness checks
  passing. A second run changed nothing and restarted nothing.
  `import-template.sh` imported both templates, with checksums verified.
- **The lab through the real endpoint.** The Playwright checks passed through
  Caddy with SSH going via the ssh-bridge over `lab-access`, the production
  layout. Kali's serial console now shows a login (cloud-init enables
  `serial-getty@ttyS0`). A web template's page came through `:8888`.
- **Isolation.**
  - The ssh-bridge reaches a VM's SSH port, but not the internet, the host's
    ports or the Incus API.
  - Another Docker bridge cannot reach the Incus API, which listens only on
    `10.10.13.1`.
  - A stand-in campus neighbour reaches only the published ports.
- **Reboot.** With a Kali VM running, the order at boot was the guard (4.4 s),
  then `labnet` (6.1 s), then Incus (7.8 s). The VM came back with its policy
  and its SSH port reachable.
- **Backup and restore.** A backup took 42 seconds the first time and
  exported no image the second; an image no day lists was pruned.
  `install.sh --restore` on a second fresh VM brought back the admin's
  password, the templates and the image, and a new VM built.
- **Fixed after an independent review**, each reproduced first where it could
  be:
  - Docker 26 (Debian 13) leaves the FORWARD policy at ACCEPT when
    forwarding is already on at its start, which it is after every reboot. A
    campus neighbour routing the stack's subnet here then reached the exit
    container, and through it the Incus API. `deploy/host.nft` now drops new
    connections into that network that Docker did not publish.
  - A `labnet` restart removed `/run/labnet`, which left the backend's bind
    mount stale, so policy pushes would silently stop. The directory is now
    kept.
  - Smaller ones: an interrupted image export counted as done; a failed
    restore could not be resumed; the `labnet` readiness check could not
    fail; a regenerated certificate was never trusted; a rerun after a deploy
    rebuilt the images as `:local`.
  - The docs build failed on links to this page, which was marked `draft`.
    CI now builds the docs.

## Open questions

- **One origin for every VM's web UI.** Every web template is served at
  `https://<domain>:8888`. Found in the stage 4 review, predating V2: the
  target VM was a `webTargetMachine` cookie that page scripts could set, so a
  student's page that an admin opened could point the admin's session at
  another student's VM and read its UI. An origin per VM
  (`<instance>.vm.<domain>`) would fix it, but there is no wildcard DNS.
  Hardened instead (2026-12-22): the backend signs the target for the user
  who opened it and sends it HttpOnly, so a page cannot forge, read or plant
  one; `:8888` refuses service workers; and the way in, `/.virtual-lab/enter`,
  clears the origin's cache and storage, so a page leaves nothing for the
  next VM. **Still open:** while two VMs' web UIs are open at once in one
  browser, the older page can read the newer one, and VM web apps share one
  cookie jar. Admins should close one student's web UI before opening
  another's.

- **How to close the macvlan gap.** Closed in stage 3a by
  `restricted.networks.access=none` on the `lab` project, plus `labnet` closing
  every TAP on the host. See [Security](#security).
- **Should DNS follow the allowlist?** Decided in stage 2: no. Any name
  resolves, as today, because lab tools resolve names they never connect to.
  DNS stays a possible tunnelling channel through the campus resolver, as it is
  today.
- **Address assignment.** Decided in stage 3a: the lowest free host number in
  the group's /24, taken in the transaction that creates the instance and
  stored as `instances.ip_host`, so freed addresses are reused. The VM's
  address (`10.200.<slot>.<host>`), MAC (`02:00:0a:c8:<slot>:<host>`), tap
  (`lnt-<id in base 36>`) and Incus name (`lab-<id in base 36>`) are derived,
  so none of them can disagree with its group.
- **More than one host.** Everything here assumes one machine, as today. A
  second host would need a tunnel between `labnet` instances. Out of scope.
