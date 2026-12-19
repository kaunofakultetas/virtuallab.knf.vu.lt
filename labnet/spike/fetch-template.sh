#!/usr/bin/env bash
#
# Stage 0: copy one Proxmox template from production into the scratch VM as an
# Incus image, through the restricted s0 certificate. Run on the workstation.
#
#   ./labnet/spike/fetch-template.sh <vmid> <virtual-size> <name> [--keep]
#   ./labnet/spike/fetch-template.sh 9001 32G win7-ransomware-template --keep
#
# --keep leaves the qcow2 in /srv/work and does not import it, for disks that
# need converting first (Windows 7 needs virtio drivers before Incus boots it).
#
# The disk streams straight into a fresh qcow2 through qemu-nbd, and dd skips
# zero blocks, so only real data is written: no raw intermediate file, which
# would not fit next to the qcow2. Prototype of the proposal's
# scripts/import-template.sh.

set -Eeuo pipefail

(( $# == 3 || $# == 4 )) || { sed -n '3,15p' "$0" >&2; exit 2; }
readonly ID="$1" SIZE="$2" NAME="$3"
[[ "$ID" =~ ^[0-9]+$ && "$SIZE" =~ ^[0-9]+G$ && "$NAME" =~ ^[a-z0-9-]+$ && "${4:---keep}" == --keep ]] || { echo "bad arguments" >&2; exit 2; }

here=$(cd "$(dirname "$0")" && pwd)
vm() { "$here/scratch-vm.sh" ssh "$@"; }
readonly QCOW="/srv/work/tpl-$ID.qcow2"

vm "set -e
    sudo zfs list default/work >/dev/null 2>&1 || { sudo zfs create -o mountpoint=/srv/work -o compression=lz4 default/work; sudo chown debian /srv/work; }
    sudo modprobe nbd max_part=0
    qemu-img create -q -f qcow2 $QCOW $SIZE
    sudo qemu-nbd -c /dev/nbd0 -f qcow2 $QCOW" </dev/null

DEV_REMOTE_HOST=172.16.0.122 "$here/../../scripts/dev-remote.sh" export-disk "$ID" |
    vm "zstd -d | sudo dd of=/dev/nbd0 bs=1M conv=sparse iflag=fullblock status=none; sudo qemu-nbd -d /dev/nbd0 >/dev/null"

if [[ "${4:-}" == --keep ]]; then
    vm "qemu-img info $QCOW | grep -E 'virtual|disk size'" </dev/null
    exit 0
fi

vm "set -e
    export INCUS_CONF=~/s0/conf
    d=\$(mktemp -d)
    printf 'architecture: x86_64\ncreation_date: %s\nproperties:\n  description: %s (prod %s)\n' \$(date +%s) $NAME $ID >\$d/metadata.yaml
    tar -cJf \$d/meta.tar.xz -C \$d metadata.yaml
    qemu-img info $QCOW | grep -E 'virtual|disk size'
    incus image import \$d/meta.tar.xz $QCOW --alias tpl-$ID --quiet
    rm -rf $QCOW \$d
    incus image list -c lfs" </dev/null
