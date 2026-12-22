---
slug: /templates/linux
title: Linux
description: Building a Linux template on the lab host, from a template, a cloud image or an installer ISO.
---

# Linux templates

A template is built on the lab host itself: start from a VM, prepare it,
then **Save as template**. [Templates](/templates) explains what a template
is. The four production templates came from the V1 Proxmox host once, at the
migration ([Migrating templates](/architecture/labnet-proposal#migrating-templates));
nothing is prepared there any more.

## What the guest needs

| Need | Why | What to do |
| --- | --- | --- |
| **cloud-init** | The backend sends every VM a NoCloud seed: user `user` with the VM's own password, password login over SSH, a serial-port login, and DHCP on the NIC's MAC | Install it. The seed arrives as a disk labelled `cidata`; Kali's cloud-init picks it up as it is |
| **DHCP** | `labnet` gives each VM its address by DHCP | Nothing, as long as cloud-init applies its network-config, which the backend always sends |
| **SSH server** | The SSH terminal (`ssh` templates) logs in over real SSH as `user` | Install `openssh-server` and enable it. cloud-init turns on password login |
| **A serial login** | The console page's serial view, for when the network is broken | Nothing: cloud-init enables `serial-getty@ttyS0` on first boot |
| **A graphical login**, for desktops | The screen view shows the VM's own display over SPICE | Nothing extra. The student logs in at the VM's login screen |
| **virtio drivers** | Incus gives a virtio-scsi disk and a virtio NIC on q35 | Nothing: every current Linux kernel has them |

Not needed: xrdp (sessions do not use RDP), the QEMU guest agent (addresses
come from `labnet`).

## Start from a VM

Pick whichever fits. All of them end with a VM in **Admin → Instances**.

- **Change an existing template.** Create a VM from it, as a student would.
- **A distribution's cloud image** (Debian, Ubuntu and Kali publish them).
  They already have cloud-init and an SSH server, and boot UEFI:

  ```bash
  sudo ./scripts/import-template.sh debian-13-genericcloud-amd64.qcow2 debian-13-base
  ```

  Register it as a template (below), keep it hidden, and create a VM from it.
- **Install from an ISO.** Put the installer on the host, then in **Admin →
  Instances**, **New VM from ISO**:

  ```bash
  LAB_REMOTE_HOST=<host> ./scripts/lab-remote.sh import-iso debian-13-netinst.iso
  ```

  Pick the ISO, the firmware (most Linux ISOs boot UEFI with Secure Boot;
  Kali's needs **UEFI without Secure Boot**), the size and a lab profile. The
  VM boots the installer; install through its **Screen**. The disk boots first
  once it has a system on it, so the VM does not loop back into the installer.
  A VM from an ISO does not expire, but the idle stop applies: keep its screen
  open during a long install.
- **Built elsewhere.** Any qcow2, made with virt-manager or similar, imports
  the same way as a cloud image; add `--legacy-bios` for a disk that boots
  SeaBIOS.

**Network while building.** The VM reaches the internet only through
`labnet`'s egress proxy, for the web domains its lab profile allows. Give the
build VM a profile whose allowed domains are the package mirrors (for
example `deb.debian.org`, `security.debian.org`, `http.kali.org`), and point
`apt` at them over HTTP or HTTPS.

## Prepare the guest

Install the tools, cloud-init and the SSH server:

```bash
sudo apt install -y cloud-init openssh-server
sudo systemctl enable --now ssh
```

Then run
[linux_cleanup.sh](https://github.com/kaunofakultetas/virtuallab.knf.vu.lt/blob/main/infra/templates/linux_cleanup.sh)
in it, for example pasted into the SSH terminal or the screen:

```bash
bash linux_cleanup.sh
```

It resets cloud-init state, removes the SSH host keys, empties the
machine-id, clears logs, the package cache and shell history, then powers
the VM off. **Do not start it again before saving it**: the next boot would
regenerate what the script removed.

## Save as template

In **Admin → Instances**, the VM's **Save as template** button: a template
name and a new image alias. For a VM installed from an ISO, also the
connection type and, if the image ignores cloud-init, a fixed login. The VM
is stopped, its disk is published as the new image, and a template is
created with the source template's settings, hidden from students. It takes
minutes for a large disk; the VM's row says when it is done, or why it
failed. The VM itself stays; delete it when the template works.

From the host, the same without creating the template (then register it,
below):

```bash
LAB_REMOTE_HOST=<host> ./scripts/lab-remote.sh publish-template <instance id> <alias>
```

The image keeps the VM's firmware: a VM that booted legacy BIOS or UEFI
without Secure Boot gives an image marked so, and VMs from it boot the same
way.

## Import it

`import-template.sh` takes an image folder (the migration's
`v2-templates/<name>`, with its checksums) or a plain qcow2:

```bash
sudo ./scripts/import-template.sh disk.qcow2 my-template --legacy-bios --description "Ubuntu 24.04 lab"
LAB_REMOTE_HOST=<host> ./scripts/lab-remote.sh import-template v2-templates/attacker-kali-template
```

Aliases are lowercase letters, digits and dashes. The script refuses an alias
that exists: import under a new alias and change the template's image in the
admin UI, or delete the old image first
(`incus image delete <alias> --project lab`).

## Register it

Only for an imported image (Save as template creates the template). In the
admin UI, **Templates** → **Create template**:

- **Image alias:** pick the image. The list shows its firmware and size.
- **CPU, Memory (MiB):** 2 and 4096 unless set.
- **Connection type:** **SSH terminal** for a shell, **Screen (SPICE)** for a
  desktop. Leave **Login username** and **Login password** at "The VM's
  own": user `user` with the password cloud-init sets.

The template is hidden from students until **Visible to students** is turned
on in **Edit**.

## Test it

1. **Validate**, on the template's page: the image alias must be on the host.
   A warning that the image has no `firmware` property means VMs will boot
   UEFI with Secure Boot: right for a cloud image or a UEFI install, wrong
   for a disk that boots SeaBIOS.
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
