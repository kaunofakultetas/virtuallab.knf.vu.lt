---
slug: /architecture/infrastructure
title: Infrastructure overview
sidebar_position: 1
description: The one Debian host, what runs on it, the networks between the pieces, and the paths a student's traffic takes.
---

# Infrastructure overview

Everything runs on one Debian 13 host, a Hyper-V VM with nested
virtualization. Three things run on it:

- **Incus** runs the student VMs, in the project `lab`, on a ZFS pool. It runs
  nothing else.
- **`labnet`**, a Go daemon run by systemd, is the lab network. Every VM's NIC
  is a tap that only `labnet` reads and writes.
- **One Docker Compose stack** runs the application: the Caddy endpoint, the
  backend, PostgreSQL, the session proxies and the exit container.

There are no infrastructure guests, no VLANs and no bridges for the lab. A
fresh host is set up by `install.sh` ([Install](/setup/install)).

## The whole picture

```mermaid
flowchart LR
    campus(["Campus network<br/>and internet"])

    subgraph host["Debian 13 host"]
        direction LR

        ep["virtual-lab-endpoint<br/>Caddy: 80, 443, 8888"]
        exit["virtual-lab-exit<br/>caddy-l4"]
        be["virtual-lab-backend"]
        pg[("virtual-lab-postgres")]
        sb["virtual-lab-ssh-bridge"]
        wp["virtual-lab-web-proxy"]

        api["lab-api<br/>10.10.13.1:8443"]
        inc["Incus<br/>project lab, ZFS pool"]
        vms["Student VMs<br/>one tap lnt-* each"]

        ln["labnet<br/>systemd service"]
        la["labnet-access<br/>10.200.255.2/30"]
    end

    campus -->|"published ports"| ep
    ep -->|"isolated"| be
    ep -->|"isolated: /ssh/*"| sb
    ep -->|"isolated: :8888"| wp
    be -->|"isolated"| pg
    be -->|"isolated"| exit
    exit -->|"external"| api
    exit -->|"external: sso.vu.lt,<br/>logs.knf.vu.lt"| campus
    api --- inc
    inc --- vms
    be -.->|"policy snapshots over<br/>/run/labnet/api.sock"| ln
    sb -->|"lab-access"| la
    wp -->|"lab-access"| la
    la --- ln
    vms ===|"taps"| ln
    ln -->|"egress proxy, from<br/>the host's own address"| campus
```

## What runs where

| Piece | Runs as | Does |
| --- | --- | --- |
| `virtual-lab-endpoint` | Container (Caddy) | TLS, the VU-only source allowlist, the frontend and these docs (`/docs`), `/api/*` to the backend, `/ssh/*` to the ssh-bridge, `:8888` to the web proxy |
| `virtual-lab-backend` | Container (Node) | The API, the Incus client, the policy snapshot it pushes to `labnet`, the console websockets, the background jobs |
| `virtual-lab-postgres` | Container (PostgreSQL 17) | All state: users, templates, profiles, groups, instances. Data in `_DATA/postgres` |
| `virtual-lab-ssh-bridge` | Container | The SSH client behind the browser terminal |
| `virtual-lab-web-proxy` | Container (Caddy) | Forwards `:8888` requests to the VM named in `X-Target-Host`, stripping the lab's own cookies |
| `virtual-lab-exit` | Container (caddy-l4) | The only way out of the `isolated` network: `sso.vu.lt` and `logs.knf.vu.lt` by TLS server name, and TCP 8443 passed through to the Incus API |
| `virtual-lab-notfound404` | Container | Answers any hostname the stack does not serve |
| `virtual-lab-fluentbit` | Container, `logging` profile | Ships the endpoint's access log to Loki through the exit |
| `labnet` | systemd, `labnet.service` | The lab network: switching, DHCP, DNS, the egress proxy, peering, the Access path, rate limits, drop counters, the per-port decision log |
| Incus | systemd, `incus.service` | The student VMs. Starts after `labnet` (`deploy/incus-after-labnet.conf`) |
| Host guard | systemd oneshot, `virtual-lab-guard.service` | At boot, before Docker, Incus and `labnet`: loads `host-guard.nft` and `host.nft`, adds the `unreachable 10.200.0.0/16` route and the `lab-api` address |
| Backups | systemd timer, `virtual-lab-backup.timer` | `scripts/backup.sh` every night at 03:00 |

`labnet` is a host service rather than a container because it writes
`/proc/sys`, needs `/dev/net/tun` and the host's network, and must be
forwarding before Incus restarts any VM at boot. It runs as root with only the
`NET_ADMIN` and `NET_RAW` capabilities.

## The networks

| Network | Interface | Addresses | On it | For |
| --- | --- | --- | --- | --- |
| `vl-external` | `br-vl-external` | `10.10.12.0/24` | endpoint, exit | The published ports and the internet. The exit's path to the Incus API |
| `vl-isolated` | Docker bridge, `internal` | `10.10.11.0/24` | every container; the exit at `10.10.11.30`, alias `exit` | Everything between containers. No route out |
| `vl-lab-access` | `br-lab-access` | `10.10.14.0/24` | ssh-bridge, web proxy (and the on-demand `matrix` container) | The only network the host routes into the lab |
| `labnet-access` | A TAP that `labnet` creates and owns | Host `10.200.255.2/30`, `labnet` `10.200.255.1` | The host and `labnet` | Session traffic into the lab. The host routes `10.200.0.0/16` through it |
| `lab-api` | Dummy interface | `10.10.13.1/32` | The Incus API, port 8443 | Reachable only from the host and `br-vl-external` (`deploy/host.nft`) |
| `lnt-*` | One TAP per VM, created by Incus | None on the host | One student VM each | Read and written only by `labnet` |

Lab VMs live in `10.200.<slot>.0/24`, one /24 per group; slot 255 is reserved
for Access. See [The lab network](/architecture/lab-network).

Two nft files hold the host's side of the isolation. Both are static and
replace only their own tables, so Docker's rules are untouched:

- **`labnet/host-guard.nft`** drops everything from `lnt-*`, accepts only
  replies from `labnet-access`, lets only `br-lab-access` send into the lab,
  keeps lab addresses off every other interface, masquerades traffic into the
  lab to `10.200.255.2`, and rejects the egress proxy's marked connections to
  private and host addresses.
- **`deploy/host.nft`** lets only the host and `br-vl-external` reach
  `10.10.13.1`, and drops new connections into `br-vl-external` that Docker
  did not publish.

[Where policy is enforced](/architecture/network-policy) covers both in
detail.

## Journeys

### A student opens the web app

```mermaid
sequenceDiagram
    participant B as Browser
    participant C as virtual-lab-endpoint
    participant A as virtual-lab-backend
    participant X as virtual-lab-exit
    B->>C: HTTPS to the host (Docker publishes 443)
    C->>C: Refuse sources outside VU networks
    C-->>B: The frontend from /srv/frontend
    B->>C: /api/*
    C->>A: virtual-lab-backend:3000, /api stripped
    A->>X: SAML login: sso.vu.lt
    A-->>B: Dashboard, instances, settings
```

The backend has no route out of `isolated`. Its `extra_hosts` pin `sso.vu.lt`
and `logs.knf.vu.lt` to the exit, and `INCUS_URL` is `https://exit:8443`.

### A student opens a VM session

Connect (`POST /instances/:id/session`) starts the VM and returns the
template's connection type. What opens next depends on it:

| Session | Path | Uses the lab network? |
| --- | --- | --- |
| **Screen** (SPICE) or **serial console** | `POST /api/instances/:id/console` returns a session id, then the browser opens `ws /api/instances/:id/console/:sid`. The backend checks the owner and pipes it to the Incus console API with its own certificate | No |
| **SSH terminal** | `ws /ssh/<id>`. The endpoint asks the backend (`/instances/ssh-auth`), which answers with the VM's address and login. The ssh-bridge then opens real SSH to the VM | Yes, through `lab-access` |
| **Web UI** | `https://<domain>:8888/.virtual-lab/enter`. On every request the endpoint asks the backend (`/instances/proxy-auth`), which reads the signed, HttpOnly `webTargetMachine` cookie and answers with the VM's address. The web proxy forwards to it | Yes, through `lab-access` |

The browser never talks to Incus: Incus accepts a console's websockets only
from the certificate that opened it. Every VM has a screen and a serial
console, whatever its template says.

SSH and web sessions take the same network path:

```mermaid
sequenceDiagram
    participant P as ssh-bridge or web proxy
    participant H as Host kernel
    participant L as labnet
    participant V as Student VM
    P->>H: To the VM's address, via br-lab-access
    H->>H: host-guard.nft: only br-lab-access may send in
    H->>L: Masqueraded to 10.200.255.2, out labnet-access
    L->>L: Only the VM's session port, or ICMP echo
    L->>V: Onto the VM's tap
    V-->>P: Replies only: labnet drops a bare SYN from a VM
```

A VM's session port is its template's SSH or web port. A screen-only
(`console`) template has none, so Access cannot open a connection to that
VM at all.

### A VM reaches the internet

```mermaid
flowchart TB
    vm(["Student VM<br/>10.200.slot.host"])
    ln["labnet<br/>the VM's gateway 10.200.slot.1"]
    dns["DNS, forwarded to<br/>the host's resolver"]
    proxy["Egress proxy<br/>reads TLS server name or Host"]
    allow{"On the group's<br/>allowlist?"}
    up(["Internet, from<br/>the host's own address"])
    drop["Dropped and counted<br/>with a reason"]

    vm --> ln
    ln -->|"UDP or TCP 53 to the gateway"| dns
    ln -->|"TCP 80 or 443 off-lab"| proxy
    ln -->|"QUIC, other resolvers,<br/>any other port"| drop
    proxy --> allow
    allow -->|"yes: dial the name"| up
    allow -->|"no"| drop
```

The proxy decrypts nothing. It dials the allowlisted *name*, never the address
the VM asked for, and refuses names that resolve to private, campus or host
addresses. Its connections carry a socket mark that `host-guard.nft` checks
again. Lab traffic is never forwarded at the IP layer: only connections
`labnet` opened itself leave the host. [The lab network](/architecture/lab-network)
lists what a VM can reach, and the
[proposal](/architecture/labnet-proposal#egress-proxy) has the proxy's rules.

## Who owns what

| What | Owned by | Changed how |
| --- | --- | --- |
| Packages, the Incus setup (API address, pool, project `lab`), the backend's Incus certificate, `.env` | `install.sh` | Re-run it. It never overwrites what exists |
| `host-guard.nft`, `host.nft`, the fallback route, `lab-api` | `virtual-lab-guard.service`, from `labnet/` and `deploy/` | Re-run `install.sh` after a change. `runUpdateThisStack.sh` says when |
| The `labnet` binary, `labnet.service`, `/etc/default/labnet` | `install.sh`; the binary also `runUpdateThisStack.sh` | `runUpdateThisStack.sh` restarts `labnet` only if the binary changed |
| `labnet-access` and its route | `labnet`, at start | Never changes |
| Lab policy: groups, VMs, allowlists, peerings, session ports | The backend, from PostgreSQL | Pushed to `labnet` automatically ([control plane](/architecture/control-plane)) |
| Student VMs | The backend, through the Incus API | Automatically, on create, power actions, expiry and idle stop |
| Template images | `scripts/import-template.sh` | Import, then pick the image in the admin UI |
| The application containers | `docker-compose.yml` | `git pull && ./runUpdateThisStack.sh` |

Nothing on the host is configured by hand, and nothing else writes `labnet`'s
policy, so there is nothing to reconcile.

## Next

- [The lab network](/architecture/lab-network): groups, addressing, and what a
  VM can reach.
- [Where policy is enforced](/architecture/network-policy): where `labnet` and
  the host guard enforce each rule.
- [Control plane](/architecture/control-plane): how the backend runs VMs and
  keeps `labnet`'s policy in step with the database.
