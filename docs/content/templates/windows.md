---
slug: /templates/windows
title: Windows
description: Preparing a Windows template and bringing it into V2.
---

# Windows templates

A Windows template is a disk prepared on the V1 Proxmox host, exported to a
qcow2, imported into Incus and registered in the admin UI. Production has
two:

| Template | V1 VM | Image alias | V1 hardware | Into V2 |
| --- | --- | --- | --- | --- |
| Windows 10 Vulnerable | 9004 | `win10-vulnbox-template` | SeaBIOS, virtio-scsi, virtio NIC | Boots on q35 unchanged and takes a DHCP lease |
| Windows 7 Ransomware (hidden) | 9001 | `win7-ransomware-template` | SeaBIOS, **SATA disk**, **e1000 NIC** | Converted with `virt-v2v`, then boots on virtio and takes a DHCP lease |

Both log in with the fixed account `knf`/`knf`. [Templates](/templates)
explains what a template is.

:::note
Building a new Windows template from an installer on the V2 host is not
documented yet. Prepare the guest on the V1 Proxmox host, as below.
:::

## What the guest needs

| Need | Why | What to do |
| --- | --- | --- |
| **VirtIO SCSI driver**, boot-start | Incus has no SATA. The disk is virtio-scsi | Install Windows on a virtio-scsi disk, or convert with `virt-v2v` (below) |
| **VirtIO network driver** | Incus NICs are virtio only. No e1000 | Install the drivers from the virtio-win ISO, or convert with `virt-v2v` |
| **DHCP on the NIC** | `labnet` gives each VM its address by DHCP | Leave the adapter on automatic addressing |
| **A login at the screen** | Students use the VM's own screen over SPICE | A local account. The production templates use `knf`/`knf` |
| **Legacy BIOS** | Disks from Proxmox boot SeaBIOS | Nothing in the guest. The image's `firmware: legacy-bios` makes each VM boot with CSM on and Secure Boot off |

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

## Prepare the guest

On the V1 Proxmox host, keep the build VM on a virtio-scsi disk and a virtio
NIC, as Windows 10 already is.

- **New install:** attach the
  [virtio-win ISO](https://fedorapeople.org/groups/virt/virtio-win/direct-downloads/stable-virtio/virtio-win.iso)
  as a second CD. At "Where do you want to install Windows?", click **Load
  driver**, browse the ISO to `amd64\<version>` and load the **VirtIO SCSI**
  driver so the disk shows up.
- **After install:** run `virtio-win-guest-tools.exe` from the ISO. It
  installs the network and other VirtIO drivers.
- **Windows 7:** use virtio-win 0.1.173, the last release with Windows 7
  drivers.

The V1
[windows_cleanup.ps1](https://github.com/kaunofakultetas/virtuallab.knf.vu.lt/blob/main/infra/templates/windows_cleanup.ps1)
runs Sysprep with cloudbase-init's `Unattend.xml`, so it only fits a guest
that has cloudbase-init. The production templates keep their fixed `knf`
account instead.

## Export it

Check how the template's disk and NIC are attached:

```bash
DEV_REMOTE_HOST=<proxmox host> ./scripts/dev-remote.sh template-configs
```

A `scsi0` disk with a `virtio` NIC exports as it is:

```bash
./labnet/spike/save-template.sh 9004 50G win10-vulnbox-template
```

A `sata0` disk or an `e1000` NIC needs `--v2v`:

```bash
./labnet/spike/save-template.sh 9001 32G win7-ransomware-template --v2v
```

Arguments: the V1 VM ID, its virtual disk size, and the image name. The
script streams the disk from the production Proxmox host with
`dev-remote.sh export-disk`, sparsifies and zstd-compresses it, and writes
`v2-templates/<name>/` with the qcow2, its `metadata.yaml`
(`firmware: legacy-bios`) and a `SHA256SUMS` file. The work happens in the
scratch VM (`labnet/spike/scratch-vm.sh up`), which needs about twice the
disk's real data free.

### The virt-v2v conversion

`--v2v` runs, in the scratch VM:

```bash
export VIRTIO_WIN=/srv/work/iso/virtio-win-0.1.173.iso LIBGUESTFS_BACKEND=direct
virt-v2v -i disk tpl-9001.qcow2 -on v2v -o local -os <out dir> -of qcow2 --block-driver virtio-scsi
```

The template already had virtio drivers; `virt-v2v` makes them boot-start, in
under a minute. The scratch VM needs, and `scratch-vm.sh` does not install:

- `virt-v2v` and `virt-sparsify`;
- `virtio-win-0.1.173.iso` in `/srv/work/iso/`;
- `rhsrvany.exe` in `/usr/share/virt-tools`. Debian does not ship it, and
  `virt-v2v` cannot convert Windows without it. Fedora's `mingw32-srvany`
  package has it.

## Import it

On the V2 host, or from the workstation:

```bash
sudo ./scripts/import-template.sh v2-templates/win10-vulnbox-template
LAB_REMOTE_HOST=<host> ./scripts/lab-remote.sh import-template v2-templates/win10-vulnbox-template
```

The checksums are verified first, and the alias is the folder's name. A
plain qcow2 needs `--legacy-bios` if it boots SeaBIOS:

```bash
sudo ./scripts/import-template.sh disk.qcow2 my-windows --legacy-bios --description "Windows 10 lab"
```

The [Linux guide](/templates/linux#import-it) covers aliases and replacing
an image.

## Register it

In the admin UI, **Templates** → **Create template**: pick the image alias,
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
