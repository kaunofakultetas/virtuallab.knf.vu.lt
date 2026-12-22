---
slug: /templates/windows
title: Windows
description: Building a Windows template on the lab host from an installer ISO.
---

# Windows templates

A Windows template is built on the lab host: install Windows from an ISO
(or start from an existing template), prepare it, then **Save as template**.
Production has two, which came from the V1 Proxmox host once, at the
migration
([Migrating templates](/architecture/labnet-proposal#migrating-templates)):

| Template | Image alias | Firmware | How it came across |
| --- | --- | --- | --- |
| Windows 10 Vulnerable | `win10-vulnbox-template` | Legacy BIOS | Booted on q35 unchanged and took a DHCP lease |
| Windows 7 Ransomware (hidden) | `win7-ransomware-template` | Legacy BIOS | Converted with `virt-v2v` from a SATA disk and an e1000 NIC to virtio |

Both log in with the fixed account `knf`/`knf`. [Templates](/templates)
explains what a template is.

## What the guest needs

| Need | Why | What to do |
| --- | --- | --- |
| **VirtIO SCSI driver**, boot-start | Incus has no SATA. The disk is virtio-scsi | Load it during Setup from the virtio-win ISO (below) |
| **VirtIO network driver** | Incus NICs are virtio only. No e1000 | Install the drivers from the virtio-win ISO after Setup |
| **DHCP on the NIC** | `labnet` gives each VM its address by DHCP | Leave the adapter on automatic addressing |
| **A login at the screen** | Students use the VM's own screen over SPICE | A local account. The production templates use `knf`/`knf` |
| **The firmware it was installed with** | A VM boots the way the image's `firmware` property says | Nothing: Save as template marks the image with the build VM's firmware. Windows 11 needs UEFI with Secure Boot; Windows 7 needs legacy BIOS |

No longer needed:

- **RDP.** Sessions do not use it. Remote Desktop settings in the guest no
  longer matter.
- **The QEMU guest agent.** Addresses come from `labnet`.
- **cloudbase-init.** The Windows templates do not use cloud-init. The
  backend sends every VM a cloud-init seed with user `user` and a random
  password, but Windows ignores it. So the template carries the fixed login
  (`knf`/`knf`, set by migration 006 for the production templates), and the
  **Password** buttons copy that one.

The serial view on the console page has no login on Windows: the serial
login comes from cloud-init, which Windows does not run.

If random passwords are ever extended to Windows, the build images will need
cloudbase-init with `NoCloudConfigDriveService` and `UserDataPlugin`. That is
not done or tested.

## Install from an ISO

Put the Windows ISO and the
[virtio-win ISO](https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/stable-virtio/virtio-win.iso)
on the host (for Windows 7, virtio-win 0.1.173, the last release with
Windows 7 drivers):

```bash
LAB_REMOTE_HOST=<host> ./scripts/lab-remote.sh import-iso Win10_22H2_English_x64.iso
LAB_REMOTE_HOST=<host> ./scripts/lab-remote.sh import-iso virtio-win.iso
```

In **Admin → Instances**, **New VM from ISO**: the Windows ISO as the
installer, virtio-win as the second ISO, the firmware (UEFI with Secure Boot
for Windows 10 and 11, legacy BIOS for Windows 7), at least 4 GiB of memory
and a disk of 40 GiB or more. Then, on the VM's **Screen**:

1. At "Where do you want to install Windows?", click **Load driver**, browse
   the virtio-win drive to `vioscsi\<version>\amd64` and load the **VirtIO
   SCSI** driver, so the disk shows up.
2. After Setup, run `virtio-win-guest-tools.exe` from the virtio-win drive.
   It installs the network and the other VirtIO drivers; the NIC then gets
   its address from `labnet`.
3. Create the local account students will use (the production templates use
   `knf`/`knf`) and prepare the lab.

A VM from an ISO does not expire, but the idle stop applies: keep its screen
open during a long install or update. It reaches the internet only for the
domains its lab profile allows.

To change an existing template instead, create a VM from it and work in it.

## Save as template

Shut Windows down, then use the VM's **Save as template** button in **Admin →
Instances**. For a VM installed from an ISO, set the connection type to
**Screen (SPICE)** and the fixed login to the account above: Windows ignores
cloud-init, so the VM's generated password is not its login. A template
saved from a VM of an existing template keeps that template's settings,
login included. The new template is hidden from students. The [Linux
guide](/templates/linux#save-as-template) has the details and the host-side
script.

[windows_cleanup.ps1](https://github.com/kaunofakultetas/virtuallab.knf.vu.lt/blob/main/infra/templates/windows_cleanup.ps1)
runs Sysprep with cloudbase-init's `Unattend.xml`, so it only fits a guest
that has cloudbase-init. The production templates keep their fixed account
instead and are not sysprepped.

## Register it

Only for an image imported with `import-template.sh`. In the admin UI, **Templates** → **Create template**: pick the image alias,
set **Connection type** to **Screen (SPICE)**, set **Login username** and
**Login password** to **Custom** with the image's account (for example
`knf`/`knf`), and size the VM (2 CPUs and 4096 MiB unless set). The template is hidden from students until **Visible
to students** is turned on in **Edit**.

## Test it

1. **Validate**, on the template's page: the image alias must be on the
   host, and the image should have a `firmware` property.
2. **The end-to-end check**, from `vite/` on a machine that reaches the site:

   ```bash
   E2E_BASE_URL=https://<host> E2E_ADMIN_USER=<vu id> E2E_ADMIN_PASSWORD=<password> \
   E2E_TEMPLATES=<template name>:screen \
   npx playwright test e2e/templates.spec.ts
   ```

   It builds a VM from the template, checks that it runs and shows its
   screen, waits 90 seconds for the login screen and attaches a screenshot
   of it, checks that the serial console attaches, and deletes the VM. Look at the screenshot:
   the check cannot tell a login screen from a boot error.
3. **By hand:** create a VM, open its screen, and log in as `knf`/`knf`.

## Related

- [Templates](/templates)
- [Linux templates](/templates/linux)
- [Install](/setup/install)
- [Migrating templates](/architecture/labnet-proposal#migrating-templates) and
  [Stage 0 results](/architecture/labnet-proposal#stage-0-results)
