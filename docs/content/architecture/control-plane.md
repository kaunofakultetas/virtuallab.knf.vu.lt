---
slug: /architecture/control-plane
title: Control plane
sidebar_position: 4
description: How the backend turns database rows into labnet's policy and pushes it, how it runs a VM's life on Incus, its background jobs, and what operators look at.
---

# Control plane

The backend is the only thing that changes the lab. PostgreSQL holds what
should exist. The backend builds VMs through the Incus API and pushes the
lab's network policy to `labnet` as one snapshot. Nothing else writes either,
so there is no drift to repair.

```mermaid
flowchart LR
    db[("PostgreSQL<br/>groups, profiles, domains,<br/>peerings, instances")]
    be["Backend"]
    ln["labnet<br/>policy in memory,<br/>saved to disk"]
    inc["Incus<br/>project lab"]

    be -->|"reads, commits"| db
    be -->|"PUT /policy<br/>full snapshot"| ln
    be -->|"GET /policy<br/>compare"| ln
    be -->|"REST API,<br/>restricted certificate"| inc
```

## The policy snapshot

`backend/src/labnet.ts` reads everything `labnet` needs in one
`REPEATABLE READ` transaction and turns it into one JSON document. The
contract is `labnet/testdata/snapshot.json`.

| In the snapshot | From |
| --- | --- |
| `generation` | `nextval('labnet_generation')`, read in the same transaction |
| Each group: `id`, `slot`, `allow_same_group`, `allow_spoofing`, `allowed_domains` | `network_groups`, its profile in `lab_profiles`, and `allowed_web_domains` |
| Each VM: `tap`, `mac`, `ipv4`, `session_ports` | `instances` (id, group, `ip_host`) and its template's connection type and config |
| `peerings` | `group_peerings` |

A VM's address, MAC, tap and Incus name are derived, never stored, so they can
never disagree with its group:

| Value | Derived as |
| --- | --- |
| Address | `10.200.<slot>.<ip_host>` |
| MAC | `02:00:0a:c8:<slot>:<ip_host>`, in hex |
| Tap | `lnt-<id in base 36>` |
| Incus name | `lab-<id in base 36>` |

Session ports come from the template: the SSH port (22 by default) for `ssh`,
the web port for `web` (443, or 80 for `http`, unless configured), and none
for `console`. A template whose ports cannot be read costs its own VMs their
sessions, not the whole lab its policy.

The snapshot includes VMs still being built: `labnet` must know a tap before
the VM boots and asks for DHCP.

## Pushing it

`labnet` listens on a Unix socket, `/run/labnet/api.sock`, mode 0660, group
`labnet`. The backend container bind-mounts `/run/labnet` and joins that group
(`LABNET_GID`). `labnet` never fetches anything; the backend pushes.

```mermaid
sequenceDiagram
    participant API as Backend
    participant DB as PostgreSQL
    participant LN as labnet

    API->>LN: GET /policy
    API->>DB: Read the snapshot, with a new generation
    alt groups and peerings are the same
        API->>API: Nothing to do
    else they differ
        API->>LN: PUT /policy
        LN->>LN: Validate, save to disk, swap atomically
        LN-->>API: 200, with revision and generation
    end
```

- **Compare, then push.** Each sync reads `labnet`'s live policy and pushes
  only when its groups and peerings differ from the database. The backend
  keeps no state of its own about what is live.
- **When.** At boot and every 10 seconds, and right after each change:
  instance create (before the VM starts) and delete, an allowlist edit, a
  peering edit, a profile's flags, a template's connection settings. Most
  changes do not wait for that push; if it fails, the next tick retries.
  Removing an allowed domain or a peering does wait, so a revocation is in
  `labnet` before the API answers.
- **One at a time.** Syncs are chained, so an older snapshot is never pushed
  after a newer one.
- **Generation.** `labnet` refuses a different snapshot whose generation is
  not newer than the live one (409). After a database restore the sequence is behind
  `labnet`'s saved generation, so the backend moves the sequence past it and
  pushes.
- **Revision.** `labnet` names each policy by the SHA-256 of the document.
  The push is logged with both.
- **Fail closed.** `labnet` validates every snapshot (unique ids, slots,
  taps, MACs and addresses; valid domain names; known groups in peerings). A
  rejected one leaves the previous policy live and the push fails.
- **Saved before it goes live.** `labnet` writes each accepted snapshot to
  `/var/lib/labnet/policy.json` (temp file, fsync, rename) and loads it on
  start. A `labnet` restart while the backend is down keeps the lab's policy.
  With no saved policy, or an invalid one, it forwards nothing until the
  backend pushes.
- **Live effects.** A new policy re-attaches taps and re-checks every open
  egress-proxy connection, closing those whose name left the allowlist.

What `labnet` does with the snapshot is in
[Where policy is enforced](/architecture/network-policy).

## The instance lifecycle

`backend/src/controllers/instances.controller.ts` owns it. The backend talks
to Incus over HTTPS with a client certificate restricted to the project `lab`
and a pinned server certificate, through the exit container
(`INCUS_URL=https://exit:8443`). It never uses the Incus socket.

### Create

```mermaid
flowchart TB
    img["Find the template's image<br/>alias in Incus"]
    res["Reserve, in one transaction:<br/>quota, group and slot,<br/>host number, password"]
    vm["Create the VM, stopped"]
    sync["Push labnet's policy"]
    start["Start the VM"]
    done["Mark the row running"]
    undo["Delete the VM, then the row<br/>(and the group if it was the last)"]

    img --> res --> vm --> sync --> start --> done
    vm -.->|"any failure"| undo
    sync -.->|"labnet unavailable: 503"| undo
    start -.-> undo
```

- **Reserve.** Under a per-owner advisory lock: the VM limit
  (`settings.limits.vmPerStudent`, not applied to admins), then the owner's
  group for that profile, or a new group with the lowest free slot from 0 to
  254 (under a second, global lock). Then the lowest free host number from 2
  to 254 in that group, a random password, and `run_until` from
  `settings.instances.defaultRuntimeHours`. The row is committed before the VM
  exists, with `provisioning_started_at` set. No free slot answers 503; no free
  address in the group answers 409.
- **Build.** `createVm` builds every device itself: the root disk on the pool
  `default`, the `cloud-init:config` seed disk, and one NIC, a p2p tap with the
  derived name and MAC and `mtu=1500`. Callers cannot pass devices. The config
  sets `limits.cpu` and `limits.memory` from the template, cloud-init's user
  `user` with the VM's password, a serial login, and DHCP on that MAC. An image
  with `firmware: legacy-bios` gets `security.csm=true` and
  `security.secureboot=false`.
- **Push, then start.** The policy goes to `labnet` before the VM starts.
- **Undo.** Any failure deletes the VM first, then the row. A VM that cannot
  be deleted keeps its row, and with it the quota and the address, for the
  expiry sweep.

### Power, renewal and delete

- **Start and stop** are idempotent; stop is forced. **Reboot** is graceful,
  then forced if the guest does not react. The row's status is updated at
  once, and any idle-stop reason is cleared.
- **Connect** (`POST /instances/:id/session`) starts the VM before opening a
  session.
- **Renew** sets `run_until` to now plus the default runtime, capped for
  students at `settings.limits.maxRuntimeHours` (24 by default) from the VM's
  creation. Admins renew without a cap and can make a VM non-expiring.
- **Delete** removes the VM first, then the row and, if it was the group's
  last VM, the group. Then the policy is pushed.

### Background jobs

Started in `backend/src/index.ts` with toad-scheduler. Each job skips a run
while the previous one is still going.

| Every | Job | Does |
| --- | --- | --- |
| 10 s | labnet policy sync | The compare-and-push above. Failures count in `vlab_labnet_sync_errors_total` |
| 15 s | Status sync | Lists the lab's Incus VMs and copies their status to the rows (`Running`, `Stopped`, `Frozen` to `running`, `stopped`, `suspended`). Deletes any `lab-*` VM that has no row |
| 15 s | Metrics poll | Refreshes the `vlab_*` and `incus_*` gauges |
| 1 min | Expiry sweep | Deletes instances past `run_until`, and reservations stuck in provisioning for over 15 minutes |
| 1 min | Idle stop | Stops running VMs nobody has used for `settings.instances.idleStopMinutes` |

**Orphans.** The status sync lists Incus first and the rows second. Since a
row is always committed before its VM exists, a VM without a row really is a
leftover (a failed create, or one deleted mid-create) and is removed. A row
without a VM is left alone, so an Incus hiccup cannot wipe the lab.

**Idle stop** (`backend/src/idle.ts`). A VM counts as used while a screen or
serial console is open, or while `labnet_access_frames_total` for its tap
keeps moving: the frames Access sent it, which an SSH terminal (the bridge
sends a keepalive every 15 seconds) or a web page in use keeps raising. After
`idleStopMinutes` (60 by default, 0 turns it off) without either, the VM is
stopped, not deleted, and `stopped_reason` tells its owner why. Connect starts
it again. Last activity is kept in memory, so a backend restart gives every
VM a fresh window. When `labnet`'s counters cannot be read, nothing is
stopped.

## Startup and migrations

At boot the backend refuses to start without a strong `BACKEND_JWT_SECRET`,
then applies the numbered SQL files in `backend/migrations/` in order. Each
runs once in its own transaction and is recorded in `schema_migrations`. A
merged migration never changes; a change is a new file. Then it starts the
jobs above and listens on port 3000.

## What operators look at

**Readiness.** `sudo ./install.sh --check` (or `scripts/lab-remote.sh check`
from the workstation) runs four checks:

| Check | Passes when |
| --- | --- |
| Incus | The backend's certificate is trusted for project `lab`, and the pool `default` is ZFS |
| `labnet` | `GET /status` answers, and `GET /policy` returns a policy within 20 seconds |
| Host guard | The tables `inet labnet_guard`, `arp labnet_guard` and `inet virtuallab_host` are loaded |
| Site | `https://<domain>/api/health` answers `ok` |

**Day to day:**

| Look at | For |
| --- | --- |
| `scripts/lab-remote.sh status` | Stack images and health, `labnet` and Incus at a glance |
| `scripts/lab-remote.sh logs <service>` | A Compose service's last lines, or `labnet`'s |
| The admin UI's traffic view, or `scripts/lab-remote.sh labnet-log <id>` | `labnet`'s recent decisions and flows for one VM's port (`GET /ports/{tap}/log`) |
| The backend's `/metrics` (bearer `METRICS_TOKEN`) | The backend's metrics followed by `labnet`'s: `labnet_drops_total{port,reason}`, frame counters, `labnet_access_frames_total`, `labnet_proxy_connections` |
| Backend logs | `labnet policy pushed` with generation and revision; sync and Incus errors. They go to Loki when `.env` names one |

`labnet`'s socket also answers `GET /status`: the live revision and
generation, and per port its ifindex, frame counts and drops by reason.

## Next

- [Infrastructure overview](/architecture/infrastructure): what runs where.
- [Where policy is enforced](/architecture/network-policy): what `labnet`
  does with each part of the snapshot.
- [Install](/setup/install): installing, updating, backups and restore.
