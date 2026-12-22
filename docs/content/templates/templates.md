---
slug: /templates
title: VM Templates
description: What a template is in V2, the four production templates, and how one goes from a disk to a VM students can build.
---

# Templates

A template is what a student's VM is built from. In V2 it has two parts:

- **An Incus image** in the project `lab`, imported under an alias such as
  `attacker-kali-template`. The image's `firmware` property says how it boots.
- **A row in the `templates` table**, edited in the admin UI under
  **Templates**. It names the image alias and says how big the VM is and how
  a student connects to it.

Several templates may share one image, for example with different connection
settings.

## Template settings

| Field | Meaning |
| --- | --- |
| Name, Description | What students and admins see |
| Type | `student_vm` or `lab_vm` |
| Image alias | The Incus image the VM is built from. The form lists the images on the host |
| CPU, Memory (MiB) | The VM's size. Defaults: 2 CPUs and 4096 MiB |
| Connection type | How a student reaches the VM (below) |
| Visible to students | Off for a new template. Turn it on in **Edit** |

| Connection type | Label in the UI | What the student gets |
| --- | --- | --- |
| `console` | Screen (SPICE) | The VM's own screen, through the Incus API. The student logs in at the VM's login screen. No network path or remote-desktop server is involved. Settings: the login username and password, which the **Password** buttons copy |
| `ssh` | SSH terminal | A terminal in the browser over real SSH, through `ssh-bridge`. Settings: port (default 22), and the login username and password |

The login is "The VM's own" by default: user `user` with the VM's generated
password, which cloud-init sets. An image that ignores cloud-init, such as
Windows, needs its fixed login set as **Custom** instead.
| `web` | Web UI | The VM's web interface through the `:8888` proxy. Settings: protocol (`https` by default, or `http`) and port (default 443, or 80 for `http`) |

Every VM also has a serial console (`ttyS0`) on the console page, as a
fallback when its network is broken. It needs a login on the serial port in
the guest; see the [Linux guide](/templates/linux).

## What every VM gets

The backend builds each VM itself; templates cannot add devices.

| Piece | Value |
| --- | --- |
| Root disk | A copy-on-write clone of the image on the ZFS pool |
| NIC | One virtio NIC. Its address comes from `labnet`'s DHCP |
| Cloud-init | A NoCloud seed: user `user` with a random password per VM, a serial-port login, and DHCP on the NIC's MAC address |
| Firmware | UEFI with Secure Boot, unless the image has `firmware: legacy-bios`. Then CSM is on and Secure Boot off, so the disk boots with SeaBIOS |
| Machine | q35, virtio-scsi disk. Incus has no SATA disk and no e1000 NIC |

## Production templates

V1 had four templates on Proxmox. Each was exported to a folder in the
git-ignored `v2-templates/` on 2026-12-19, and is imported under the folder's
name, which is the alias migration 003 gives the template.

| Template | V1 VM | Image alias | Login | Notes |
| --- | --- | --- | --- | --- |
| Kali Linux | 9000 | `attacker-kali-template` | `user`, the VM's password from cloud-init | Checked end to end in V2: screen, serial console, SSH terminal |
| OpenVAS | 9002 | `openvas-template` | Its web UI | Imported in stage 4. No cloud-init drive in V1 |
| Windows 10 Vulnerable | 9004 | `win10-vulnbox-template` | Fixed `knf`/`knf` | Boots on q35 unchanged, takes a DHCP lease |
| Windows 7 Ransomware (hidden) | 9001 | `win7-ransomware-template` | Fixed `knf`/`knf` | Converted with `virt-v2v` from SATA and e1000 to virtio |

All four boot with SeaBIOS and carry `firmware: legacy-bios`.

## Lifecycle

1. **Export** the disk from the V1 Proxmox host into a `v2-templates/<name>`
   folder: a qcow2, its `metadata.yaml` and a `SHA256SUMS` file.
   `labnet/spike/save-template.sh` does this, and the Windows 7 conversion.
2. **Import** the folder on the V2 host:
   ```bash
   # On the host
   sudo ./scripts/import-template.sh v2-templates/<name>
   # Or from the workstation
   LAB_REMOTE_HOST=<host> ./scripts/lab-remote.sh import-template v2-templates/<name>
   ```
3. **Register** it in the admin UI: **Templates** → **Create template**, pick
   the image alias, set the size and the connection type. A new template is
   added to every default lab profile.
4. **Validate** it from the template's page. This checks that the image alias
   is on the Incus host, and warns if the image has no `firmware` property.
5. **Test** it with the end-to-end template checks, then turn on **Visible to
   students**.

The guides have the details for each step:

- [Linux templates](/templates/linux)
- [Windows templates](/templates/windows)

:::note
Building a **new** template from an installer on the V2 host is not
documented yet. The supported path is the one above: prepare the guest on the
V1 Proxmox host, export it, and import it.
:::

## Related

- [Install](/setup/install): installing the host, importing templates, backups
- [Operator scripts](/operations/scripts)
- [Migrating templates](/architecture/labnet-proposal#migrating-templates) in the V2 proposal
