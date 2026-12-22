---
slug: /operations
title: Operations
description: Installing, updating, backing up and checking the lab host.
---

# Operations

Procedures for the people who run the lab rather than use it. The V2 lab is
one Debian 13 host: Incus for the student VMs, `labnet` for their network,
and one Docker Compose stack for the application.

- [Install](/setup/install) — preparing the host, installing it with
  `install.sh`, templates, updates, backups and restore.
- [Operator scripts](/operations/scripts) — what each script does, where it
  runs from, and which ones change the host. Start with `lab-remote.sh`, the
  one command for running the host from the workstation.
- [Architecture](/architecture) — what the system is made of, for when a step
  needs context.

The common tasks, from the workstation:

| Task | Command |
| --- | --- |
| See the host at a glance | `./scripts/lab-remote.sh status` |
| Run the readiness checks | `./scripts/lab-remote.sh check` |
| Deploy the latest commit | `./scripts/lab-remote.sh deploy` |
| Back up now | `./scripts/lab-remote.sh backup` |
| Import a template | `./scripts/lab-remote.sh import-template v2-templates/<name>` |
| Check network isolation | `./scripts/lab-remote.sh matrix` |

Each needs `LAB_REMOTE_HOST=<host>` set. Production still runs V1 on Proxmox
until the cutover; `scripts/dev-remote.sh` reaches it.
