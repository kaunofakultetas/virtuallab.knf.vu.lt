---
slug: /architecture
title: Architecture
description: How Virtual Lab is put together, from the one Debian host down to a single student VM.
---

# Architecture

Virtual Lab runs offensive-security exercises on one Debian host. Every
student gets their own virtual machines, on their own isolated network, with a
filtered path to the internet and no path to anybody else.

This section explains how that is built. It starts wide and narrows down.

```mermaid
flowchart LR
    student(["Student browser"])
    app["Compose stack<br/>endpoint, backend, PostgreSQL,<br/>session proxies"]
    inc["Incus<br/>student VMs"]
    ln["labnet<br/>the lab network"]
    internet(["Internet"])

    student -->|"web app, screen,<br/>SSH terminal, web UI"| app
    app -.->|"creates and runs VMs"| inc
    app -.->|"pushes policy"| ln
    app -->|"SSH and web sessions"| ln
    inc ---|"one tap per VM"| ln
    ln -->|"allowlisted web only"| internet
```

## Where to start

| If you are | Read |
| --- | --- |
| New to the project | [Infrastructure overview](/architecture/infrastructure) |
| A student or instructor asking what a lab VM can reach | [The lab network](/architecture/lab-network) |
| Debugging a connection that is blocked or unexpectedly open | [Where policy is enforced](/architecture/network-policy) |
| Operating the backend, or changing how VMs and policy are handled | [Control plane](/architecture/control-plane) |
| Asking why it is built this way, or what V1 was | [The labnet proposal](/architecture/labnet-proposal) |

## The short version

- **One host, no infrastructure guests.** Incus runs the student VMs on a ZFS
  pool and nothing else. The application is one Docker Compose stack. The lab
  network is one Go daemon, `labnet`, run by systemd.
- **`labnet` is the whole lab network.** Every VM's NIC is a tap that only
  `labnet` reads and writes. It switches frames within a group, answers DHCP
  and DNS, routes between peered groups, proxies allowlisted web traffic out,
  and admits session traffic from Access. There are no VLANs or bridges.
- **One /24 per group.** A group is one student on one lab profile. It gets a
  slot, and its subnet is `10.200.<slot>.0/24`. A VM's address, MAC and tap are
  derived from its group and its number, fixed when it is created.
- **Sessions in the browser.** A VM's screen (SPICE) and serial console come
  through the Incus API via the backend, with no network path. SSH templates
  get a terminal over real SSH, and web templates their own UI on `:8888`,
  both through `labnet`'s Access port.
- **Nothing to reconcile.** The database is the desired state. The backend
  pushes the whole network policy to `labnet` as one snapshot, over a Unix
  socket, whenever it differs from the database. Nothing else writes it.
- **One command to install.** `install.sh` turns a fresh Debian 13 VM into a
  running lab, and rebuilds one from a backup.

## Related sections

- [Install](/setup/install): installing, updating, backups and restore.
- [Operations](/operations): running and recovering the lab.
