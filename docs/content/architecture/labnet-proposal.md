---
slug: /architecture/labnet-proposal
title: "Proposal: one host, one network daemon"
sidebar_position: 5
draft: true
description: Replace Proxmox, its three infrastructure guests, per-group VLANs and the reconciliation machinery with one Debian host running Incus, one Compose stack and one Go daemon that is the lab network.
---

# Proposal: one host, one network daemon

:::caution Status: proposal, nothing implemented
This page describes a change under review. Everything on the other architecture
pages is still how the system works today. It is marked `draft`, so it is left
out of production docs builds.
:::

**In one paragraph:** the Hyper-V VM that runs Proxmox today runs plain Debian
instead. Student VMs are managed by Incus. The application, Guacamole and a new
Go daemon, `labnet`, run directly on that host. `labnet` is the lab network:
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

The [production rebuild](/operations/production-rebuild) runbook has about 35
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
- **Guacamole is a normal container** in the Compose stack. It reaches VMs
  through one interface, `labnet-access`, that `labnet` owns and polices.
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
| `labnet-access`, its route and three nftables rules | The host is installed | Never |
| Groups and VM-to-group membership | Rows in Postgres | Yes: pushed to `labnet` |
| `allow_same_group`, allowlists, peerings, session ports | Rows in Postgres | Yes: pushed to `labnet` |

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
table. A tap that is not in the table is ignored, so that VM has no network. A
frame whose source MAC or IP does not match its port is dropped. That replaces
the per-VM IP filter, MAC filter and IPv6 ND/RA settings: anything that is not
IPv4 or ARP is dropped.

### Within a group

If the group's profile has `allow_same_group`, `labnet` behaves as a learning
switch across that group's ports, broadcasts included, so a "build a network and
attack it" profile still sees one LAN. If not, frames between the group's VMs
are dropped. Frames are only ever forwarded to ports in the same group.

### Gateway services

Addressing stays as it is: each group has `10.200.<slot>.0/24`. `labnet`
answers for the group's gateway address (`10.200.<slot>.1`):

- **ARP** for the gateway address.
- **DHCP** with a fixed lease per VM. The address is assigned when the VM is
  created, so the backend knows it before the VM boots and no longer waits for
  the guest agent to report it. Any DHCP server reply sent *by* a VM is dropped.
- **DNS**, forwarded to the upstream resolver. Queries to any other resolver are
  dropped.
- **ICMP** to the gateway address, for diagnostics and path-MTU discovery.

Each group only ever sees its own gateway address, so a VM still cannot
enumerate other groups.

### Peering

Traffic to another group's subnet is routed only if the two groups are peered
in the current snapshot. The check runs on every packet, so removing a peering
stops the flow on its next packet. No conntrack ordering trick is needed.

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

### Access (Guacamole)

`labnet` creates one host interface, `labnet-access`, and the host routes
`10.200.0.0/16` through it. Guacamole and `vm-web-proxy` sit on their own Docker
network, `lab-access`. Three static nftables rules, written once at install,
allow only that network to forward into `labnet-access`, drop everything else,
and masquerade to one Access address.

Inside `labnet`, traffic from the Access address may reach a VM only on that
VM's session ports, plus ICMP. Replies are allowed. A VM can never open a
connection to Access.

Docker turns on kernel forwarding for its own networks. That does not expose
the lab: taps have no addresses or routes, so the kernel cannot forward to or
from them. The only kernel path into the lab is `labnet-access`.

The backend's Guacamole client does not change. It still creates connections to
a VM address and port through the REST API.

### Web UI proxy

Templates with the `web` connection type keep working the same way.
`vm-web-proxy` keeps its Caddyfile and moves onto the `lab-access` network next
to Guacamole. `labnet` admits it on the template's web port, which is that
template's session port, exactly as the per-VM firewall does today. The
endpoint's upstream becomes `vm-web-proxy:9443` on a Docker network. The
backend reads the VM's address from the database instead of asking the guest
agent.

The proxy trusts the `X-Target-Host` header, so port 9443 is never published on
the host, and only the endpoint shares a Docker network with it.

### Stateless forwarding

Switched and routed traffic is decided packet by packet from the policy table.
`labnet` keeps no per-connection state for it. A restart is therefore about a
second of packet loss that TCP retransmits through: remote-desktop sessions and
VM-to-VM connections survive it. Only connections through the egress proxy,
which `labnet` terminates itself, are cut.

### Rate limits

Each tap has a packet-rate cap, so one VM flooding its group cannot consume the
CPU that forwards everyone else's traffic. Incus limits each VM's CPU and disk
I/O for the same reason.

### Seeing what happened

`labnet` keeps a small ring buffer of recent decisions per port, and the admin
UI shows it per VM. It covers traffic between VMs as well as egress:

- drops, with the reason: `example.com not on allowlist`, `QUIC`,
  `cross-group, no peering`, `same group, allow_same_group off`, `rate limit`
- a summary of allowed flows between VMs: which VM talked to which, on which
  port, and how much

"Why can my VM not reach X" becomes a lookup instead of a debugging session. A
per-port packet capture endpoint, admin only, covers the cases the summary does
not.

### Counters

The drop classes keep today's names (`cross-group-denied`, `quic-denied`,
`external-dns-denied`, `lab-egress-denied`, `proxy-bypass-denied`) and are
exposed as Prometheus metrics, so dashboards and reports still say which rule
refused a connection.

## How policy reaches labnet

```mermaid
sequenceDiagram
    participant API as Backend
    participant DB as PostgreSQL
    participant LN as labnet

    API->>DB: Commit the change (VM created, peering edited, ...)
    API->>DB: Read the full policy snapshot
    API->>LN: PUT /policy (snapshot + revision)
    LN->>LN: Validate, then swap the table atomically
    LN-->>API: 200, revision now live
    Note over LN: On start: load the saved snapshot,<br/>then GET the current one from the backend
```

- **Full snapshot, never a diff.** It is small (hundreds of VMs at most), and a
  full snapshot cannot apply out of order. Revisions are still the SHA-256 of
  the document, so the UI can show what is live.
- **Fail closed.** A snapshot that fails validation is rejected and the previous
  one stays live. With no snapshot at all, `labnet` forwards nothing.
- **Saved to disk.** Every accepted snapshot is written to a local file. On
  start `labnet` loads that file first, then fetches the current snapshot from
  the backend. A restart while the backend is down does not leave the lab dark,
  and a restart cannot lose a change.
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
| The host, management or campus | Dropped | Gateway nftables | Drop rule. Taps have no kernel route |
| Spoofed source address | Dropped | Per-VM IP filter | Port table |
| Answering DHCP | Dropped | Per-VM `.fw` | DHCP reply drop |
| Opening a connection into Access | Dropped | Per-VM `.fw` | Access rules |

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
| Packages | Installs Docker and Incus from their Debian repositories |
| Incus | `incus admin init --preseed`: a ZFS pool on the pool disk, a `lab` project, the `lab` and `legacy-bios` profiles, no managed network |
| Backend credentials | Creates a TLS client certificate restricted to the `lab` project and adds it to the Incus trust store |
| Secrets | Generates `.env` with random secrets if it does not exist |
| Access wiring | Writes the three static nftables rules for `lab-access` |
| Stack | `docker compose up -d`: endpoint, backend, postgres, guacamole, `labnet` and the rest |
| First admin | Creates the admin account and prints its password once |
| Verify | Calls the readiness endpoint and prints the result |

`labnet` runs as a Compose service with host networking and the `NET_ADMIN` and
`NET_RAW` capabilities. It creates `labnet-access` and its route itself on
start. That keeps one deployment mechanism: `runUpdateThisStack.sh` updates
`labnet` the same way as every other service.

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
| Guacamole installed by hand into LXC 200 | A service in the Compose stack |
| About 40 `.env` values, many of them addresses and key paths | Domain and secrets, generated |
| Flip to `active`, then Gateway, trunk and Access applies in order | Not needed: `labnet` loads policy on start |

Three smaller pieces complete the picture:

- **Templates:** `scripts/import-template.sh disk.qcow2 <name> [--legacy-bios]`
  wraps the metadata and `incus image import`. The admin UI's template form
  lists Incus images to pick from instead of asking for a typed ID.
- **Backup and restore:** `scripts/backup.sh` writes a Postgres dump,
  Guacamole's data and `incus image export` for each template to one
  directory. `install.sh --restore <dir>` rebuilds a host from it. Disaster
  recovery becomes "install Debian, run one command".
- **Readiness** shrinks to four checks: Incus reachable and the pool is
  copy-on-write, `labnet` is running the current revision, Guacamole is
  reachable, and DNS and TLS for the domain work.

A development host is the same command with a different domain. `labnet`'s own
tests need no host at all (see [Security](#security)).

## Migrating templates

Today's templates have disks on `local-lvm`, attached through VirtIO SCSI, boot
with legacy BIOS on the default machine type, and carry a cloud-init drive. The
backend passes `ciuser`, `cipassword` and `ipconfig0=dhcp`.

| Difference | In Incus | What to do |
| --- | --- | --- |
| Disk format | Needs a qcow2 or raw image | `qemu-img convert` the LVM-thin volume |
| Legacy BIOS | VMs boot UEFI by default | The `legacy-bios` profile sets `security.csm=true` and `security.secureboot=false`. No guest change |
| Machine type | Always q35 | Linux does not care. Windows templates are sysprepped, so they redetect hardware on first boot |
| Disk bus | Also VirtIO SCSI | Nothing. Drivers are already installed |
| Cloud-init | NoCloud seed disk | Linux works as it is. Windows: add `NoCloudConfigDriveService` to cloudbase-init's `metadata_services` |
| Guest-agent IP discovery | Not needed | `labnet` assigns the address |
| `nic_model = e1000` | Incus offers only virtio NICs for VMs | Needs a `raw.qemu` override, or those templates get virtio drivers. See open questions |

Steps:

1. **Windows, on Proxmox, ahead of time.** Boot each Windows build image, add
   `NoCloudConfigDriveService` next to `ConfigDriveService`, and re-run cleanup
   and sysprep. The new template works on both platforms.
2. **Export.** `qemu-img convert -p -O qcow2 $(pvesm path local-lvm:base-9000-disk-0) tpl-9000.qcow2`
   for each template and each build image.
3. **Import** with `scripts/import-template.sh`.
4. **Schema.** `templates.proxmox_id` becomes an Incus image alias plus a
   firmware flag.
5. **Test each template:** it boots, gets its address from `labnet`, the
   cloud-init user and password apply, and RDP or SSH works through Guacamole.

## What changes in the repository

| Goes away | Stays | Changes or is new |
| --- | --- | --- |
| Almost all of `backend/src/network/`: renderers, appliers, observers, drift reconciler, reconciliation attempts | Lab profiles, allowlists, peerings and their admin UI | New `labnet/`: one Go module, one static binary, one container image |
| `infra/access/`, `infra/gateway/`, `infra/opentofu/` | `network_groups` lifecycle and the subnet slot | `backend/src/proxmox/` becomes a much smaller Incus client |
| `scripts/setup-proxmox-host-network.sh`, `install-forced-commands.sh`, `manage-lxc-workload.sh` | `runUpdateThisStack.sh`, the Compose stack, Fluent Bit, the exit proxy | New `install.sh`, `scripts/import-template.sh`, `scripts/backup.sh` |
| `settings.network.mode` and the `legacy` and `dry-run` paths | Prometheus metrics, with the same drop-counter names | `network_groups` drops `vlan_tag` and `vnet_name`. `instances` gains `mac` and `ipv4` |
| The production-rebuild runbook | Template build guides | Guacamole and `vm-web-proxy` move into `docker-compose.yml` |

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
  parsers dangerous. What remains is logic bugs, which tests can target.
- **The isolation matrix becomes a test suite.** The production-rebuild
  isolation checks become an integration test: one network namespace per
  simulated VM, joined to `labnet` by veth pairs, asserting every row of the
  table above. Inside `unshare -rn` it needs no root and no hypervisor, so it
  runs on a laptop and in CI.
- **One decision function.** All forwarding goes through one pure function
  `(port, frame, policy) → action`, unit-tested on its own.
- **Fuzzing.** Go's built-in fuzzer runs on the frame, DHCP and ClientHello
  parsers.
- **Least privilege.** `labnet` holds only `NET_ADMIN` and `NET_RAW`. The
  backend talks to Incus with a certificate restricted to the `lab` project,
  not through the Incus socket, which would be root on the host.
- **Small dependency set.** gVisor `netstack`, `insomniacslk/dhcp`, `miekg/dns`
  and the Prometheus client. Everything else is the standard library.
- **No kernel path.** Taps have no address and no route, so a VM cannot reach
  the host's kernel network stack at all, only `labnet`.

## Performance

All forwarding happens in userspace (`AF_PACKET` on each tap). A reasonable
expectation is 1 to 3 Gbit/s aggregate. That is not measured yet.
Remote-desktop sessions and allowlisted web traffic are far below it, but a
profile that floods traffic between VMs in the same group now costs host CPU,
which is what the per-tap rate limit bounds. Stage 0 measures throughput before
anything else is built.

## Stages

All of this happens on the `V2` branch. Each stage ends with something that can
be checked. Production is never
modified: the new system is installed fresh on a new Hyper-V VM, and the
current one keeps running until the switch.

| Stage | Work | Done when | Touches |
| --- | --- | --- | --- |
| **0. Prove the unknowns** | A throwaway Debian + Incus VM. A 100-line spike that forwards frames between two VM taps with `AF_PACKET`, measured with `iperf`. Export one Kali and one Windows template and boot them with `legacy-bios`. Check cloud-init on both, and one e1000 template | Every item under [To verify](#to-verify-in-stage-0) has an answer, and throughput is known. Go or no-go | A scratch VM |
| **1. `labnet` switch** | CI workflow. Port table, within-group switching, ARP, DHCP, the Access path, the policy API with its saved snapshot, per-tap rate limits. Namespace test suite | The suite passes for same-group, cross-group, spoofing and Access rows | Laptop and CI only |
| **2. `labnet` egress** | DNS, the egress proxy, peering, drop counters, the per-port decision log, fuzzing | The suite covers every row of the isolation table | Laptop and CI only |
| **3. Backend** | Incus client in place of the Proxmox client. MAC and address allocation. Snapshot push. Schema changes. Template form lists Incus images. Per-VM traffic view in the admin UI. Delete the mode switch. The stage 3 items from [Improvements bundled with V2](#improvements-bundled-with-v2) | Backend tests pass against a local Incus | The repository |
| **4. Installer** | `install.sh`, the single Compose stack with Guacamole and `labnet`, `import-template.sh`, `backup.sh` with its nightly timer, restore | A fresh VM goes from nothing to a student opening a remote desktop with one command | A scratch VM |
| **5. Development host** | Rebuild `172.16.0.34` with the installer. Import all templates. Run the isolation matrix on real VMs. Soak with real use | A week without a network incident. Every template passes its test | Development |
| **6. Production cutover** | Prepare Windows templates on the current host and export all templates. Run `install.sh` on a **new Hyper-V VM**. Import templates, restore the Postgres dump and Guacamole data, run the isolation matrix. Point DNS at the new VM | The matrix passes and one real class has run | A new production VM |
| **7. Delete** | Remove the old network code, `infra/access`, `infra/gateway`, `infra/opentofu`, the old scripts and runbook. Rewrite the architecture pages | The diff is mostly deletions | The repository |

Stages 1 and 2 need nothing from stage 0 except the go decision, so `labnet`
work can start while templates are being tested. Stage 3 can overlap stage 2.

**Rollback.** The current production VM is never modified. Until it is
switched off, rolling back is pointing DNS at it again. Little data moves:
users, profiles and templates. Student VMs are short-lived and are not
migrated, so the switch happens when none are needed. The old VM is deleted
only after stage 7.

## Improvements bundled with V2

These are not part of the network or host change, but the rewrite touches the
same code, so they are done on the same branch.

| Improvement | Today | In V2 | Stage |
| --- | --- | --- | --- |
| **Random VM passwords** | Every VM's login is `user` with the owner's user ID as the password | A random password per VM, stored with the instance, passed to Guacamole for the session, and shown to the owner with a copy button on the instance page | 3 |
| **CI** | No workflows. Tests run only when someone remembers | A workflow on every push: backend tests and type-check, frontend lint and build, `labnet` unit tests, fuzz seeds and the namespace suite | 1 |
| **Frontend tests** | None | A few end-to-end checks: log in, create a VM, open a session, copy the password, admin edits a profile | 3 |
| **Scheduled backups** | Postgres is dumped only during a deploy | `scripts/backup.sh` runs nightly from a systemd timer and keeps the last 14 days on the host. Nothing is copied off the host | 4 |
| **Migrations** | Idempotent `ALTER` statements appended to `schema.sql` | Numbered SQL files and a small runner that records what has been applied. `schema.sql` becomes migration 1 | 3 |
| **Wedged remote desktop** | xrdp on Kali clones intermittently rejects the handshake until the guest is rebooted. Cause unknown | A health probe that completes an RDP handshake, not just a port check, and marks the instance. A "reboot and retry" action in the UI when a session fails | 3 |
| **Smaller instance routes** | `instances.route.ts` is 1,164 lines mixing routing, caching and provisioning | Provisioning moves to its own module when it is rewritten for Incus. The route file only routes | 3 |

Local-only backups protect against a bad deploy or a mistake, not against
losing the host's disk. That is an accepted limit.

## To verify in stage 0

These are believed true but have not been checked on a running system:

- Incus can give a VM a tap NIC (`nictype=p2p` with a fixed `host_name`) that is
  attached to nothing, and `labnet` can read and write it with `AF_PACKET`.
- `security.csm=true` boots the exported legacy-BIOS templates, including
  Windows after the move from i440fx to q35.
- Userspace forwarding between two taps is fast enough (target: at least
  1 Gbit/s between two VMs).
- The Incus NoCloud seed disk (`source=cloud-init:config`) sets the user and
  password on Kali, and on Windows through cloudbase-init's NoCloud service.
- An e1000 NIC can be attached with a `raw.qemu` override and still appear as a
  tap `labnet` can use.
- A certificate restricted to one Incus project is enough for everything the
  backend does.

## Open questions

- **Which templates use e1000, and why?** If they can take virtio drivers, the
  override is not needed.
- **Should DNS follow the allowlist?** Today any name resolves. Answering only
  allowlisted names would close DNS as a tunnelling channel, but would break
  tools that resolve names they never connect to.
- **Address assignment.** Should a VM's address be derived (slot plus
  sequence), or picked as the lowest free address in the group and stored?
- **More than one host.** Everything here assumes one machine, as today. A
  second host would need a tunnel between `labnet` instances. Out of scope.
