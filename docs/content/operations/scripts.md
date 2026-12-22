---
slug: /operations/scripts
title: Operator scripts
description: What each script does, where it has to run from, and which ones change the host.
---

# Operator scripts

The V2 lab is one Debian 13 host, installed by `install.sh` (see
[Install](/setup/install)). A handful of scripts run it. The most common
mistake is running one in the wrong place, so start with that.

## Where each one runs

| Script | Run it from | How it reaches the target |
| --- | --- | --- |
| `scripts/lab-remote.sh` | Workstation | SSH to the lab host, then `sudo` in the checkout |
| `install.sh` | Lab host, as root, in the checkout | Local |
| `runUpdateThisStack.sh` | Lab host, in the checkout | Local `git` and Docker (uses `sudo` when not root) |
| `scripts/backup.sh` | Lab host, as root | Local; also nightly from `virtual-lab-backup.timer` |
| `scripts/import-template.sh` | Lab host, as root | Local Incus, project `lab` |
| `scripts/import-iso.sh` | Lab host, as root | Local Incus, project `lab` |
| `scripts/publish-template.sh` | Lab host, as root | Local Incus, project `lab` |
| `scripts/update-labnet.sh` | Lab host, as root | Local Docker build, `labnet.service` |
| `scripts/matrix/` | Inside a container on the lab host | Compose profile `matrix`, started by `lab-remote.sh matrix` |
| `labnet/spike/save-template.sh` | Workstation | The scratch VM, and `dev-remote.sh` for the disk |
| `scripts/dev-remote.sh` | Workstation | SSH to a **V1** Proxmox host, then `pct exec` into LXC 201 |

The checkout on the lab host is `/srv/virtual-lab`.

## `lab-remote.sh` — the remote entry point

Every command is one reviewable remote action, so access can be granted
narrowly instead of handing out a shell. Prefer it over hand-written `ssh`
lines.

```bash
export LAB_REMOTE_HOST=<host>
./scripts/lab-remote.sh status
```

| Setting | Default | Meaning |
| --- | --- | --- |
| `LAB_REMOTE_HOST` | none, required | The lab host |
| `LAB_REMOTE_USER` | `debian` | SSH user; needs passwordless `sudo` |
| `LAB_REMOTE_ROOT` | `/srv/virtual-lab` | The checkout on the host |
| `LAB_REMOTE_KEY` | the SSH agent's keys | An SSH key file to use instead |

SSH runs in batch mode, so a password prompt fails rather than waits. A new
host key is accepted the first time and checked after that. No command prints
`.env`.

**Read-only**, safe to run any time:

| Command | Prints |
| --- | --- |
| `status` | Compose containers with their images and health; whether `virtual-lab-guard`, `labnet`, `incus` and the backup timer are active; `labnet`'s policy revision, generation and VM port count; the VMs in project `lab` |
| `check` | `install.sh --check`: the preflight and the four readiness checks |
| `logs <service>` | The last 200 lines of a `virtual-lab-*` Compose service, or of `labnet`'s journal with `logs labnet` |
| `labnet-log <id>` | `labnet`'s decisions and flows for the port of instance `<id>`. The VM must be running |
| `report` | A daily summary: readiness, restarts of `labnet` and each container, `labnet` drops by reason, the backend's `labnet` sync errors and Incus counters, backend error lines in the last 24 hours, pool, memory and disk use |

**Changing:**

| Command | Does |
| --- | --- |
| `clone [ref]` | First time only: installs `git` if missing and clones the repository at `ref` (default `V2`) into the checkout. Does nothing if a checkout is there |
| `install [args...]` | `sudo ./install.sh args...` |
| `deploy` | `git pull --ff-only`, then `./runUpdateThisStack.sh` |
| `import-template <dir>` | Sends a `v2-templates/<name>` folder from the workstation to `/srv/templates/<name>` on the host, runs `import-template.sh` on it, then deletes the copy |
| `import-iso <file.iso>` | Sends an installer ISO to `/srv/templates/` on the host, runs `import-iso.sh` on it, then deletes the copy |
| `publish-template <id> <alias>` | Runs `publish-template.sh`: stops instance `<id>` and publishes its disk as image `<alias>` |
| `backup` | Runs `scripts/backup.sh` now |
| `matrix` | Runs the [isolation matrix](#the-isolation-matrix) |

A new host, from nothing to a running lab:

```bash
export LAB_REMOTE_HOST=<host>
./scripts/lab-remote.sh clone
./scripts/lab-remote.sh install --domain <domain> --pool-disk /dev/sdb --admin <vu id>
./scripts/lab-remote.sh import-template v2-templates/attacker-kali-template
./scripts/lab-remote.sh status
```

`deploy` pulls first, so a pushed commit is picked up. It never passes
`--allow-dirty`.

## `install.sh` — install, repair, restore

Full instructions are on [Install](/setup/install). In short:

```bash
sudo ./install.sh --domain D --pool-disk /dev/X --admin VU_ID [--acme-email E] [--dns IP]
sudo ./install.sh --check
sudo ./install.sh --domain D --pool-disk /dev/X --restore _DATA/backups/<date>
```

| Flag | Meaning |
| --- | --- |
| `--domain` | The site's name. Required on the first run; later runs read it from `.env` |
| `--pool-disk` | An empty disk for the ZFS pool. Required only until the pool exists |
| `--admin` | The VU id of the first admin. Used only when there is no admin yet |
| `--acme-email` | Let's Encrypt account. Without it the site uses Caddy's own CA (a test host) |
| `--dns` | The resolver `labnet` forwards the lab's DNS to. Without it, the first run takes the first IPv4 `nameserver` in `/etc/resolv.conf` and later runs keep `/etc/default/labnet` |
| `--check` | Preflight only, plus the readiness checks on an installed host. Changes nothing |
| `--restore <dir>` | Restore a `backup.sh` folder onto a fresh host |

**It is safe to run again.** Every step checks what is there first. It never
overwrites `.env`, the ZFS pool, the backend's Incus certificate or the admin
account. It restarts `labnet` and the host guard only when their files
changed. On a host that `runUpdateThisStack.sh` has deployed, it keeps the
deployed images and builds nothing.

**A restore can be resumed.** It refuses to run when `.env` already exists.
Until it finishes, `_DATA/.restore-pending` holds the backup's path and a
plain run refuses to start; run again with the same `--restore`.

The last step is the readiness checks. A failing one makes the script exit
non-zero, with the lab otherwise up.

## `runUpdateThisStack.sh` — the deploy

Run from the checkout on the lab host, after `git pull`. Or from the
workstation, with `lab-remote.sh deploy`, which does both.

```bash
git pull --ff-only && ./runUpdateThisStack.sh
```

It refuses a checkout with uncommitted, staged or untracked changes. Then, in
order:

1. Validates the Compose model.
2. Starts PostgreSQL and writes a compressed dump to
   `_DATA/deployment-backups/postgres-<tag>-<time>.sql.gz`.
3. Builds `virtual-lab-backend`, `virtual-lab-endpoint` and
   `virtual-lab-ssh-bridge`, tagged with the first twelve characters of the
   Git SHA.
4. Runs `scripts/update-labnet.sh`.
5. Warns if `deploy/labnet.service`, `deploy/virtual-lab-guard.service`,
   `deploy/host.nft` or `labnet/host-guard.nft` differ from the copies on the
   host. It does not install them: run `install.sh` again to apply them.
6. Starts the new revision and waits for the health checks. The backend
   applies new migrations when it starts; a failing one rolls back its own
   transaction and the backend exits.

If step 6 fails, the previous backend and endpoint images are started again.
**Database changes are not reversed**; the script prints the dump's path.

`--allow-dirty` permits an uncommitted checkout and tags the images
`<sha>-rehearsal-<time>`. It is for experiments, not for production.

**Documentation ships with a deploy.** The endpoint image builds `docs/` and
serves it, the same way it serves the web app. A docs change goes live with
the next deploy; there is no other path.

:::danger A bare `docker compose up -d` downgrades the stack
The backend, endpoint and ssh-bridge images are named
`virtual-lab-*:${VIRTUAL_LAB_IMAGE_TAG:-local}`. The deploy sets that
variable; a plain `docker compose up -d` does not, so it replaces the deployed
containers with `:local` images: whatever `install.sh` built at install time,
or a fresh build of the checkout.

To restart or apply a `.env` change, run `sudo ./install.sh` again. It reads
the deployed tag from the running backend and keeps it. Commands that do not
create containers (`docker compose ps`, `logs`, `exec`) are safe.
:::

## `backup.sh` — the nightly backup

Runs at 03:00 from `virtual-lab-backup.timer`. A night the host was off runs
at the next boot. To run it now:

```bash
sudo ./scripts/backup.sh          # or: ./scripts/lab-remote.sh backup
```

| Path | Holds |
| --- | --- |
| `_DATA/backups/<date>/postgres.sql.gz` | The database |
| `_DATA/backups/<date>/env` | `.env`, with its secrets (mode 0600) |
| `_DATA/backups/<date>/images.txt` | `<alias> <fingerprint>` for each template image |
| `_DATA/backups/images/<fingerprint>*` | Each image, exported once and shared by every day that lists it |

Day folders older than `KEEP_DAYS` (default 14) are deleted, then every image
no remaining day lists. A second run while one is going exits without doing
anything. An interrupted run leaves a `.partial` folder that the next run
removes.

Student VMs are not backed up. Backups stay on the host's disk; copy
`_DATA/backups` elsewhere if losing that disk matters. To restore, see
[Backups and restore](/setup/install#backups-and-restore).

## `import-template.sh` — template images

Imports a disk into Incus project `lab` as an image. A template's `image`
field names its alias.

```bash
sudo ./scripts/import-template.sh v2-templates/attacker-kali-template
sudo ./scripts/import-template.sh disk.qcow2 my-template --legacy-bios --description "Ubuntu 24.04 lab"
```

- **A folder** from `save-template.sh` holds `<name>.qcow2`,
  `<name>.metadata.yaml` and `<name>.SHA256SUMS`. The checksums are checked
  first; the alias is `<name>`.
- **A qcow2 file** takes the alias as the second argument.
  `--legacy-bios` is for disks that boot SeaBIOS, which is everything saved
  from Proxmox: the backend then turns CSM on and Secure Boot off for each VM
  made from it.

Aliases are lowercase letters, digits and dashes. An existing alias is never
replaced; delete it first:

```bash
sudo incus image delete <alias> --project lab
```

From the workstation, `lab-remote.sh import-template <folder>` copies the
folder over and runs this.

## `import-iso.sh` — installer ISOs

```bash
sudo ./scripts/import-iso.sh debian-13-netinst.iso
LAB_REMOTE_HOST=<host> ./scripts/lab-remote.sh import-iso debian-13-netinst.iso
```

Imports the ISO as a custom volume of type `iso` in the pool, in project
`lab`, where **New VM from ISO** in the admin UI lists it. The name defaults
to the file's, lowercased with dashes, without `.iso`; a second argument
names it. Remove one with
`incus storage volume delete default <name> --project lab`.

## `publish-template.sh` — a VM to a template image

```bash
sudo ./scripts/publish-template.sh <instance id> <alias> [--description TEXT]
```

The host-side twin of the admin UI's **Save as template**, without creating
the template: register it in the admin UI afterwards. The instance id is the
`#` in the admin UI. It refuses an alias that exists, stops the VM if it is
running, and publishes its disk with `incus publish`. The image is marked
with the VM's firmware (`legacy-bios` for a VM with `security.csm`,
`uefi-no-secureboot` for one with Secure Boot off), as the backend does, so
VMs from it boot the same way. See [Linux templates](/templates/linux).

## `update-labnet.sh` — the `labnet` binary

Builds `labnet` in Docker (no Go on the host) and compares it with
`/usr/local/bin/labnet`. If it differs, it installs it and restarts
`labnet.service`. If not, it prints `unchanged` and stops.

```bash
sudo ./scripts/update-labnet.sh
```

A restart pauses all lab traffic for about a second, and cuts connections
through the egress proxy. If the new binary does not start, the previous one
is put back and restarted, and the script fails. `install.sh` and
`runUpdateThisStack.sh` both run it; running it alone is rarely needed.

## The isolation matrix

`scripts/matrix/matrix.mjs` checks the isolation rules on the real host,
with real VMs from a real template, through the real backend:

```bash
./scripts/lab-remote.sh matrix
```

It runs in its own container (Compose profile `matrix`) on the backend's
network and on `lab-access`, where the ssh-bridge sits. It creates its own
users, a small copy of an SSH template, two lab profiles and five VMs, probes
from inside the VMs over SSH and prints a table: DHCP, gateway, DNS, same
group, cross group, peering, egress, the host's addresses, the session port
and spoofing. It removes everything it made, also when a row fails, and exits
0 only when every row passes.

| Variable | Default | Meaning |
| --- | --- | --- |
| `MATRIX_IMAGE` | `attacker-kali-template` | The image the test template uses. It must be imported |
| `MATRIX_ALLOWED` | `www.kali.org` | An allowlisted domain, probed as reachable |
| `MATRIX_HOST_IP` | empty | The host's campus address, probed as blocked. Empty skips that row |

Set them in the host's `.env`: `lab-remote.sh` passes no environment through.

## Saving templates from V1

The templates come from production's Proxmox host. On the workstation,
`labnet/spike/save-template.sh` turns one into a folder that
`import-template.sh` takes:

```bash
./labnet/spike/save-template.sh <vmid> <virtual-size> <name> [--v2v | --from-image]
```

`<virtual-size>` is like `32G`; the disk keeps its size. It streams the disk
from production with `dev-remote.sh export-disk` (or, with `--from-image`,
takes the Incus image `tpl-<vmid>` already in the scratch VM), runs
`virt-v2v` for `--v2v` (Windows 7), then `virt-sparsify`, compresses the
qcow2 with zstd, writes `metadata.yaml` with `firmware: legacy-bios`, and
copies the result to `v2-templates/<name>/` with its `SHA256SUMS`. The work
happens in the scratch VM from `labnet/spike/scratch-vm.sh`, which must be up
and have about twice the disk's real data free. `--v2v` also needs
`/srv/work/iso/virtio-win-0.1.173.iso` there. `v2-templates/` is
git-ignored. See [Migrating templates](/architecture/labnet-proposal#migrating-templates)
for each template's settings.

## `dev-remote.sh` — V1 only, until the cutover

Production still runs V1 on Proxmox. This script reaches those hosts: SSH as
root to the Proxmox host, then `pct exec` into the API LXC. It goes away with
V1. For the cutover, three of its commands matter:

| Command | Does |
| --- | --- |
| `export-disk <vmid>` | Streams a guest's boot disk to stdout, zstd-compressed. Activates a deactivated template volume for the read and deactivates it again. Writes nothing |
| `template-configs` | Prints the boot-relevant `qm config` lines (firmware, machine, disk, NIC) of every template and `1xx` build image, and the LVs behind them |
| `dump-config` | Prints production's templates, lab profiles, their templates and allowed domains, and the admins, as SQL inserts. Read-only |

```bash
DEV_REMOTE_HOST=<production Proxmox host> ./scripts/dev-remote.sh dump-config > v2-templates/production-config/config.sql
```

`dump-config` output holds the admins' password hashes: keep it out of git.
The cutover loads it into V2 instead of copying the database; students come
back on their first SSO login.

| Setting | Default | Meaning |
| --- | --- | --- |
| `DEV_REMOTE_HOST` | `172.16.0.34` | Proxmox host to reach |
| `DEV_REMOTE_CTID` | `201` | API LXC id |
| `DEV_REMOTE_INSTALL_ROOT` | `/srv/virtual-proxmox-lab` | Checkout path inside the LXC |

Its other commands inspect V1 (`status`, `templates`, `instances`,
`settings`, `groups`, `readiness` and more; run it with no arguments for the
list). Its `deploy` runs `runUpdateThisStack.sh --allow-dirty` inside the V1
LXC and does not pull: it is a development command and has nothing to do
with the V2 host.
