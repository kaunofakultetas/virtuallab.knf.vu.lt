---
slug: /setup/install
title: Install
sidebar_position: 1
description: One command turns a fresh Debian 13 VM into a running virtual lab. Templates, updates, backups and restore.
---

# Install

The V2 lab runs on one Debian 13 host: Incus for the student VMs, `labnet`
for their network, and one Docker Compose stack for the application. The
[proposal](/architecture/labnet-proposal) describes the design. This page is
how to run it. Production still runs V1 until the cutover; its runbooks are on the `main` branch.

## What the host needs

- **Debian 13**, as a VM with nested virtualization turned on (`/dev/kvm`
  must exist inside it). Hyper-V MAC spoofing is not needed.
- **At least 8 GiB of RAM**, plus about 4 GiB for every VM that runs at once.
- **One empty disk** for the VMs and the template images. It becomes a ZFS
  pool. Nothing else may be on it.
- **DNS** for the lab's name pointing at the host, if the certificate comes
  from Let's Encrypt.

## Preparing a Hyper-V VM

Both lab hosts are Hyper-V VMs. For a new one, in Hyper-V Manager and an
elevated PowerShell on the Hyper-V host:

1. **Create the VM:** Generation 2, **static** memory of 24–32 GiB (dynamic
   memory and nested virtualization do not mix), 8 virtual processors, one
   network adapter on the campus vSwitch (MAC address spoofing is not
   needed), a 64 GB OS disk, and a **second** VHDX of 300 GB or more for the
   ZFS pool.
2. **Security:** keep Secure Boot on with the template "Microsoft UEFI
   Certificate Authority" (Debian's shim is signed with it).
3. **Nested virtualization**, with the VM off:
   ```powershell
   Set-VMProcessor -VMName <vm> -ExposeVirtualizationExtensions $true
   ```
4. **Debian 13** from the netinst image: a static campus address, the
   software selection reduced to "SSH server" and "standard system
   utilities", and a user `debian`.
5. **Access**, as root on the new VM:
   ```bash
   echo 'debian ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/debian
   install -d -m 700 -o debian -g debian ~debian/.ssh
   echo '<the workstation's public key>' >> ~debian/.ssh/authorized_keys
   chown debian:debian ~debian/.ssh/authorized_keys
   ```

From the workstation, `scripts/lab-remote.sh` then does the rest; each
command is one remote action:

```bash
export LAB_REMOTE_HOST=<the VM's address>
./scripts/lab-remote.sh clone                 # the repository, at /srv/virtual-lab
./scripts/lab-remote.sh install --domain $LAB_REMOTE_HOST --pool-disk /dev/sdb --admin <vu id>
./scripts/lab-remote.sh import-template v2-templates/attacker-kali-template
./scripts/lab-remote.sh status
```

## Install

```bash
git clone <this repository> /srv/virtual-lab && cd /srv/virtual-lab
sudo ./install.sh --domain virtuallab.knf.vu.lt --pool-disk /dev/sdb \
    --admin <vu id> --acme-email admin@knf.vu.lt
```

It prints the first admin's password once. Without `--acme-email`, the site
uses Caddy's own certificate authority, which browsers warn about: use that
only for a test host.

`install.sh` can run again at any time. It repairs and upgrades, and never
overwrites what exists: `.env` and its secrets, the ZFS pool, the backend's
Incus certificate, the admin account. It restarts `labnet` only when its
binary or settings changed. `sudo ./install.sh --check` runs only the
preflight and, on an installed host, the readiness checks:

```
  ok    Incus answers the backend's certificate; the pool is ZFS
  ok    labnet is forwarding and has the backend's policy
  ok    the host guard is loaded
  ok    https://virtuallab.knf.vu.lt answers
```

### What it sets up

| Piece | Where |
| --- | --- |
| Packages: Incus, ZFS, Docker, nftables, `genisoimage` (cloud-init seeds) | Debian's repositories (`contrib` for ZFS) |
| The host guard: `labnet/host-guard.nft`, `deploy/host.nft`, the `unreachable 10.200.0.0/16` route, the `lab-api` dummy interface (`10.10.13.1`, the Incus API's address) | `virtual-lab-guard.service`, at boot before Docker, Incus and `labnet` |
| `labnet`, built in Docker (no Go on the host) | `/usr/local/bin/labnet`, `labnet.service`, settings in `/etc/default/labnet` (`LABNET_DNS`), policy in `/var/lib/labnet`, socket `/run/labnet/api.sock` (group `labnet`) |
| Incus: the API on `10.10.13.1:8443` only, the ZFS pool `default` (template images too), the restricted project `lab` | `incus.service`, which starts after `labnet` |
| The backend's client certificate, restricted to project `lab`, and the pinned server certificate | `_DATA/incus/` |
| Secrets and settings | `.env` (mode 0600) |
| The application: endpoint, backend, PostgreSQL, ssh-bridge, web proxy, exit | `docker-compose.yml` |
| Nightly backups | `virtual-lab-backup.timer` |

`labnet` is a systemd service, not part of the Compose stack. It writes
`/proc/sys`, needs `/dev/net/tun` and the host's network, and must be
forwarding before Incus restarts any VM at boot.

## Logs

The backend logs to Loki when `.env` names one, and the `logging` Compose
profile ships the endpoint's access log through Fluent Bit. To turn both on,
put the Loki CA certificate at `certs/logs.knf.vu.lt.crt`, add to `.env`:

```bash
LOGGING_LOKI_URL=https://logs.knf.vu.lt
LOGGING_LOKI_USER=...
LOGGING_LOKI_PASS=...
CADDY_LOKI_USER=...
CADDY_LOKI_PASS=...
LOG_ENVIRONMENT=dev-v2        # the label in Grafana; hosts all run NODE_ENV=production
COMPOSE_PROFILES=logging
```

and run `sudo ./install.sh` again. Without them, logs stay in the containers
(`docker compose logs`).

## Templates

A template's `image` names an Incus image alias. Import a disk saved with
`labnet/spike/save-template.sh` (a folder with the qcow2, its metadata and
checksums), or any qcow2:

```bash
sudo ./scripts/import-template.sh v2-templates/attacker-kali-template
sudo ./scripts/import-template.sh disk.qcow2 my-template --legacy-bios --description "Ubuntu 24.04 lab"
```

`--legacy-bios` is for disks that boot SeaBIOS, which is everything saved from
Proxmox. The template form in the admin UI then lists the image.

Linux images get their login from cloud-init: user `user` with the VM's own
password, which students copy from the instance list. cloud-init also turns
on a login on the serial port, for the console page's serial view.

## Updates

```bash
git pull && ./runUpdateThisStack.sh
```

This backs up the database, rebuilds the images, starts the new revision and
rolls the application back if it fails to start. It rebuilds `labnet` too,
but restarts it only if the binary changed, which pauses lab traffic for
about a second. When something in `deploy/` changed, the script says so: run
`install.sh` again to apply it.

## Backups and restore

Every night at 03:00, `scripts/backup.sh` writes:

- `_DATA/backups/<date>/` holding the database (`postgres.sql.gz`), `.env`
  (`env`, with its secrets) and the template images' list;
- each template image under `_DATA/backups/images/`, exported once: images
  are gigabytes and rarely change.

It keeps 14 days. Backups stay on the host: they protect against a bad
deploy or a mistake, not against losing the host's disk. Copy
`_DATA/backups` elsewhere if that matters.

To rebuild a host, install Debian, copy the backups folder over and run:

```bash
sudo ./install.sh --domain virtuallab.knf.vu.lt --pool-disk /dev/sdb \
    --restore _DATA/backups/<date>
```

Users, lab profiles, templates and their images come back, with the same
secrets, so passwords and sessions survive. Student VMs are not backed up;
their records are dropped and students create new ones.
