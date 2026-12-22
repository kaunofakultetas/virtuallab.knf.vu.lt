---
slug: /architecture/lab-network
title: The lab network
sidebar_position: 2
description: How a student's network group and addresses are chosen, what a lab VM can and cannot reach, and the knobs an admin turns.
---

# The lab network

Every student VM sits on a small private network that `labnet` simulates in
userspace. There are no VLANs and no bridges: each VM's NIC is a tap device that
only `labnet` reads and writes. This page explains how a VM's network and
addresses are chosen and what it can reach. It is the page to read before
asking "why can my VM not reach X".

How `labnet` enforces all of this is on
[Where policy is enforced](/architecture/network-policy).

## Network groups

The unit of isolation is a **network group**: one owner on one lab profile.

```mermaid
flowchart LR
    subgraph profile["Lab profile, e.g. 'Web exploitation'"]
        direction TB
        t1["Templates the profile allows"]
        d1["Allowed web domains"]
        f1["allow_same_group, allow_spoofing"]
        t1 ~~~ d1 ~~~ f1
    end

    g1["Group: Alice on this profile<br/>10.200.0.0/24"]
    g2["Group: Bob on this profile<br/>10.200.1.0/24"]
    v1["Alice's VMs"]
    v2["Bob's VMs"]

    profile --> g1 --> v1
    profile --> g2 --> v2
```

Two consequences follow from that definition:

- **One account has at most one group per profile** (`UNIQUE (owner_id,
  profile_id)`). Every VM a student creates from a given profile lands in the
  same group.
- **Two students are always in different groups**, so they are isolated from
  each other no matter what the profile says.

### When a group exists

A group exists exactly while it has VMs:

- **Created** in the transaction that reserves a student's first VM on a
  profile. That transaction takes the owner's advisory lock, and a global one
  for the slot.
- **Freed** in the transaction that deletes its last instance row, under the
  same owner lock, so a create in the same group cannot slip in between. Its
  peerings are deleted with it (`ON DELETE CASCADE`), and its slot is free for
  the next new group.

There are no `planned`, `creating` or `error` states any more. A create that
fails removes the VM and its row; a VM that cannot be removed keeps its row,
and so its address, until the expiry sweep removes it. The full instance
lifecycle is on [the control plane](/architecture/control-plane) page.

## Addresses and names

Only two numbers are stored: the group's **slot** (`network_groups.slot`) and
the VM's **host number** (`instances.ip_host`). Everything else is derived from
them and the instance ID (`backend/src/labnet.ts`), so no name or address can
disagree with its group.

| Value | Chosen how |
| --- | --- |
| Slot | The lowest free number in `0` to `254` when the group is created. Slot `255` is reserved for Access, so at most 255 groups exist at once. A full lab refuses a new group with `503` |
| Host number | The lowest free number in `2` to `254` within the group, taken when the instance row is created. `.1` is the gateway. Freed numbers are reused. A full group refuses the VM with `409` |

| Derived | Value | Example: slot `7`, host `3`, instance `1234` |
| --- | --- | --- |
| Group subnet | `10.200.<slot>.0/24` | `10.200.7.0/24` |
| Gateway | `10.200.<slot>.1` | `10.200.7.1` |
| VM address | `10.200.<slot>.<host>` | `10.200.7.3` |
| VM MAC | `02:00:0a:c8:<slot>:<host>`, in hex | `02:00:0a:c8:07:03` |
| Tap | `lnt-<instance id in base 36>` | `lnt-ya` |
| Incus instance name | `lab-<instance id in base 36>` | `lab-ya` |

The gateway answers with one MAC for every group, `02:00:0a:c8:ff:01`. No VM can
get it, because slot 255 is never a group. Access lives on
`10.200.255.0/30` (see [Access](/architecture/network-policy#access)).

The address is known before the VM boots. `labnet`'s DHCP hands it out by the
tap a request arrives on, so the backend never waits for a guest agent to
report it.

## What a VM can reach

Each row names the drop reason `labnet` counts and logs, which is what the
admin traffic view shows (see
[Seeing what happened](/architecture/network-policy#seeing-what-happened)).

| From a lab VM to | Result | Drop reason |
| --- | --- | --- |
| Its own gateway: ARP, DHCP, DNS (UDP and TCP 53), ping | Works | |
| Its own gateway, anything else | Dropped | `gateway-denied` |
| Another VM in its group | Works only if the profile has `allow_same_group`, any protocol, broadcasts included | `same-group-denied` |
| A VM in another group | Dropped | `cross-group-denied` |
| A VM in a peered group | Works, any protocol and port, from the VM's own address only | `cross-group-denied` without the peering |
| Another group's gateway, peered or not | Dropped. A VM cannot even see which other groups exist | `cross-group-denied` |
| An allowlisted name, TCP 80 or 443 | Works, through the egress proxy | |
| A name not on the allowlist | HTTP gets a `403`, TLS is closed before a byte reaches the origin | `domain-denied` |
| HTTPS with no server name, e.g. `https://1.1.1.1` | Closed | `no-server-name` |
| An allowlisted name that resolves to a private address | Closed | `private-address` |
| UDP 443 (QUIC) | Dropped | `quic-denied` |
| Any other resolver: UDP or TCP 53, TCP 853 | Dropped | `external-dns-denied` |
| Any other port on the internet, ICMP included | Dropped | `lab-egress-denied` |
| The host, Docker networks, the Incus API, management or campus | Dropped. TCP 80 and 443 to a private range count as `proxy-bypass-denied`, other ports as `lab-egress-denied`. The proxy never dials a private address or one of the host's own | see the result |
| Opening a connection to Access | Dropped. A VM can only answer Access | `access-denied` |
| Sending from an address that is not its own | Dropped, unless the profile has `allow_spoofing` and the frame stays inside the group | `spoof-ip`, `spoof-arp` |
| Sending from a MAC that is not its own | Always dropped | `spoof-mac` |
| Answering DHCP | Dropped | `dhcp-server-denied` |
| IPv6, VLAN-tagged frames, anything not IPv4 or ARP | Dropped | `not-ipv4`, `vlan-tagged` |

And towards a VM:

| To a lab VM from | Result |
| --- | --- |
| Access, on the template's session port, or a ping | Allowed. This is how SSH terminals and web templates work |
| Access, any other port | Dropped, `access-denied` |
| VMs in its group, or in a peered group | As in the table above |
| The internet, the host, anything else | Never reaches it. Nothing outside the lab is routed into it |

A desktop session needs no row here: the screen goes through the Incus console
API, not the lab network.

## The knobs an admin turns

Everything above is fixed by design. Four things are policy, all stored in the
database. Every change is pushed to `labnet` at once, and the backend also
compares `labnet`'s live policy with the database every 10 seconds (see
[the control plane](/architecture/control-plane)). A change applies to switched
and routed traffic on its next packet; open proxied connections are checked
again on every push.

### `allow_same_group`, per lab profile

Whether one student's VMs in this group can talk to each other. On by default.
Set in **Admin → Lab Profiles**.

- **On:** `labnet` switches frames between the group's VMs by destination MAC.
  Broadcasts go to every other VM in the group, so the group looks like one LAN.
- **Off:** every frame between two VMs of the group is dropped as
  `same-group-denied`, ARP included. Each VM still reaches its gateway, the
  egress proxy and Access.

Because a group is one owner on one profile, this never lets two students reach
each other.

### `allow_spoofing`, per lab profile

Whether VMs may use addresses other than their own, for ARP poisoning and
man-in-the-middle exercises. Off by default. It is not in the admin UI or the
API yet: set `lab_profiles.allow_spoofing` in the database.

- **Off:** a VM may only use its own address, in IP and in ARP.
- **On:** frames switched *within the group* may use any host address of the
  group's `/24` (`.2` to `.254`). Anything `labnet` answers or routes (the
  gateway, DHCP, DNS, peering, egress and Access) still needs the VM's exact
  address. A spoofed address never leaves the group and can never take over
  another VM's Access session.

The source MAC is always checked, whatever this flag says. `allow_spoofing`
only has an effect together with `allow_same_group`: with that off, nothing is
switched within the group.

### Allowed web domains, per lab profile

Host names the egress proxy may connect to, edited in **Admin → Lab Profiles**.
Each entry has an `include_subdomains` flag (on by default).

- An entry matches itself, and with `include_subdomains` every name ending in
  `.entry`. Matching is on dot boundaries: `evilexample.com` never matches
  `example.com`.
- Entries are host names, not URLs or patterns: no scheme, port, path or `*`,
  at least two labels, and the last label not all digits. The backend refuses
  anything `labnet` would refuse, because one bad entry would make `labnet`
  reject the whole policy.
- An empty list means no web access. Nothing falls through to another profile.
- At most 500 entries per profile: `labnet` refuses a policy with more.

DNS does not follow the allowlist: a VM can resolve any name, it just cannot
connect to it. See [Open questions](/architecture/labnet-proposal#open-questions).

### Group peerings, between two groups

An undirected link between two groups, created in **Admin → Network**.

- Peered VMs reach each other on any protocol and port, from their own
  addresses.
- It is not transitive, and the peer's gateway address stays unreachable.
- `labnet` checks it on every packet, so removing a peering stops open flows on
  their next packet.
- A peering names groups, not students. When either group is freed (its last VM
  deleted), the peering goes with it, and a new group for the same student and
  profile is not peered.

## Next

- [Where policy is enforced](/architecture/network-policy): how `labnet` decides
  each frame, the egress proxy, Access, and the host guard.
- [The control plane](/architecture/control-plane): how a database change
  becomes `labnet`'s live policy.
- [The labnet proposal](/architecture/labnet-proposal): why it is built this
  way.
