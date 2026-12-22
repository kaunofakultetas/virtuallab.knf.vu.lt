---
slug: /templates/linux
title: Linux
description: Preparing a Linux template and bringing it into V2.
---

# Linux templates

A Linux template is a disk prepared on the V1 Proxmox host, exported to a
qcow2, imported into Incus and registered in the admin UI. The Kali template
went this way and works end to end. [Templates](/templates) explains what a
template is.

:::note
Building a new Linux template from an installer on the V2 host is not
documented yet. Prepare the guest on the V1 Proxmox host, as below.
:::

## What the guest needs

| Need | Why | What to do |
| --- | --- | --- |
| **cloud-init** | The backend sends every VM a NoCloud seed: user `user` with the VM's own password, password login over SSH, a serial-port login, and DHCP on the NIC's MAC | Install it. The seed arrives as a disk labelled `cidata`; Kali's cloud-init picks it up as it is |
| **DHCP** | `labnet` gives each VM its address by DHCP | Nothing, as long as cloud-init applies its network-config. Without one, Kali came back on a static address left from Proxmox; the backend now always sends one |
| **SSH server** | The SSH terminal (`ssh` templates) logs in over real SSH as `user` | Install `openssh-server` and enable it. cloud-init turns on password login |
| **A serial login** | The console page's serial view, for when the network is broken | Nothing: cloud-init enables `serial-getty@ttyS0` on first boot |
| **A graphical login**, for desktops | The screen view shows the VM's own display over SPICE | Nothing extra. The student logs in at the VM's login screen |
| **virtio drivers** | Incus gives a virtio-scsi disk and a virtio NIC on q35 | Nothing for a guest that used a virtio-scsi disk and a virtio NIC on Proxmox. Kali moved without a change |

No longer needed:

- **xrdp.** Sessions do not use RDP. A desktop is the VM's own screen.
- **The QEMU guest agent.** Addresses come from `labnet`, not from the guest.
- **The Proxmox cloud-init drive.** The backend attaches its own seed.

## Prepare the guest

On the V1 Proxmox host, work on the build image as before: install the OS,
the tools, cloud-init and the SSH server.

```bash
sudo apt install -y cloud-init openssh-server
sudo systemctl enable --now ssh
```

Then clone the build image to the template, power the clone on and run
[linux_cleanup.sh](https://github.com/kaunofakultetas/virtuallab.knf.vu.lt/blob/main/infra/templates/linux_cleanup.sh)
in it:

```bash
scp infra/templates/linux_cleanup.sh user@<vm-ip>:~
ssh user@<vm-ip> "bash ~/linux_cleanup.sh"
```

It resets cloud-init state, removes the SSH host keys, empties the
machine-id, clears logs, the package cache and shell history, then powers
the VM off. **Do not reboot it; wait for it to shut down.** The V1 runbook
for cloning and converting on Proxmox is on the `main` branch.

## Export it

Check how the template's disk and NIC are attached:

```bash
DEV_REMOTE_HOST=<proxmox host> ./scripts/dev-remote.sh template-configs
```

A `scsi0` disk with a `virtio` NIC needs nothing more. A SATA disk or an
e1000 NIC needs converting; see the [Windows guide](/templates/windows).

Save the template as a V2 image folder. Arguments: the V1 VM ID, its virtual
disk size, and the image name.

```bash
./labnet/spike/save-template.sh 9000 32G attacker-kali-template
```

It streams the disk from the production Proxmox host with
`dev-remote.sh export-disk`, sparsifies and zstd-compresses it, and writes
`v2-templates/<name>/` with:

| File | Content |
| --- | --- |
| `<name>.qcow2` | The disk, at its original virtual size |
| `<name>.metadata.yaml` | Incus image metadata: description, `source: proxmox-<id>`, `firmware: legacy-bios` |
| `<name>.SHA256SUMS` | Checksums of both |

The work happens in the scratch VM (`labnet/spike/scratch-vm.sh up`), which
needs about twice the disk's real data free. `virt-sparsify` must be
installed there; `scratch-vm.sh` does not install it.

## Import it

On the V2 host, or from the workstation:

```bash
sudo ./scripts/import-template.sh v2-templates/attacker-kali-template
LAB_REMOTE_HOST=<host> ./scripts/lab-remote.sh import-template v2-templates/attacker-kali-template
```

The checksums are verified first. The alias is the folder's name; a second
argument imports it under another alias. Aliases are lowercase letters,
digits and dashes.

The script refuses an alias that exists. To replace an image, import the new
one under a new alias and change the template's image in the admin UI, or
delete the old image first:

```bash
incus image delete <alias> --project lab
```

A plain qcow2 works too. `--legacy-bios` is for any disk that boots SeaBIOS,
which is everything from Proxmox:

```bash
sudo ./scripts/import-template.sh disk.qcow2 my-template --legacy-bios --description "Ubuntu 24.04 lab"
```

## Register it

In the admin UI, **Templates** → **Create template**:

- **Image alias:** pick the image. The list shows its firmware and size.
- **CPU, Memory (MiB):** 2 and 4096 unless set.
- **Connection type:** **SSH terminal** for a shell, **Screen (SPICE)** for a
  desktop. For SSH, leave the username and password at their default,
  "Connecting user ID": in V2 it means `user` with the VM's own password.

The template is hidden from students until **Visible to students** is turned
on in **Edit**.

## Test it

1. **Validate**, on the template's page: the image alias must be on the host.
   A warning that the image has no `firmware` property means VMs will boot
   UEFI with Secure Boot, which a disk from Proxmox cannot.
2. **The end-to-end check**, from `vite/` on a machine that reaches the site:

   ```bash
   E2E_BASE_URL=https://<host> E2E_ADMIN_USER=<vu id> E2E_ADMIN_PASSWORD=<password> \
   E2E_TEMPLATES=<template name>:ssh \
   npx playwright test e2e/templates.spec.ts
   ```

   `<template name>` is the name in the admin UI; the kind is `ssh`, `web` or
   `screen`. As the admin, it builds a VM from the template and checks that
   it runs, shows its screen, attaches the serial console and, for `ssh`,
   gives a shell prompt. It attaches a screenshot of the screen, for checking
   the login by eye, and deletes the VM. The template must be in a lab
   profile; a new one is in every default profile.
3. **By hand**, if needed: create a VM, copy its password from the instance
   page, and log in on the screen, the serial console and the SSH terminal.

## Related

- [Templates](/templates)
- [Windows templates](/templates/windows)
- [Install](/setup/install)
- [Migrating templates](/architecture/labnet-proposal#migrating-templates)
