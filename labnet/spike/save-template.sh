#!/usr/bin/env bash
#
# Saves one production template as a V2-ready image in v2-templates/<name>/:
# a sparsified, zstd-compressed qcow2, its metadata.yaml and a SHA256SUMS file.
# That folder is what V2's import-template.sh takes. Run on the workstation;
# the work happens in the scratch VM, which needs about twice the disk's real
# data free.
#
#   ./labnet/spike/save-template.sh <vmid> <virtual-size> <name> [--v2v | --from-image]
#
#   --v2v         convert to virtio with virt-v2v first (Windows 7: SATA + e1000)
#   --from-image  take the disk from the Incus image tpl-<vmid> instead of
#                 streaming it from production again
#
# The virtual disk size is kept: qcow2 and ZFS clones only store used blocks,
# so shrinking it would save no space and take free space from students.

set -Eeuo pipefail

(( $# == 3 || $# == 4 )) || { sed -n '3,16p' "$0" >&2; exit 2; }
readonly ID="$1" SIZE="$2" NAME="$3" MODE="${4:-}"
[[ "$ID" =~ ^[0-9]+$ && "$NAME" =~ ^[a-z0-9-]+$ && "$MODE" =~ ^(|--v2v|--from-image)$ ]] || { echo "bad arguments" >&2; exit 2; }

here=$(cd "$(dirname "$0")" && pwd)
vm() { "$here/scratch-vm.sh" ssh "$@"; }
readonly QCOW="/srv/work/tpl-$ID.qcow2" OUT="/srv/work/out/$NAME.qcow2"
readonly DEST="$here/../../v2-templates/$NAME"

# 1. Get the disk into the scratch VM, unless a previous run left it there.
if vm "test -f $QCOW" </dev/null; then
    echo "reusing $QCOW from a previous run"
elif [[ "$MODE" == --from-image ]]; then
    vm "set -e
        export INCUS_CONF=~/s0/conf
        d=/srv/work/export-$ID; rm -rf \$d; mkdir -p \$d
        incus image export tpl-$ID \$d/ >/dev/null
        mv \$(ls -S \$d/* | head -1) $QCOW
        rm -rf \$d" </dev/null
else
    "$here/fetch-template.sh" "$ID" "$SIZE" "$NAME" --keep
fi

# 2. Windows 7 only: make the existing virtio drivers boot-start.
if [[ "$MODE" == --v2v ]]; then
    vm "set -e
        export VIRTIO_WIN=/srv/work/iso/virtio-win-0.1.173.iso LIBGUESTFS_BACKEND=direct
        rm -rf /srv/work/v2v-$ID; mkdir -p /srv/work/v2v-$ID
        virt-v2v -q -i disk $QCOW -on v2v -o local -os /srv/work/v2v-$ID -of qcow2 --block-driver virtio-scsi
        mv /srv/work/v2v-$ID/v2v-sda $QCOW
        rm -rf /srv/work/v2v-$ID" </dev/null
fi

# 3. Drop deleted-file blocks, compress, describe.
vm "set -e
    export LIBGUESTFS_BACKEND=direct
    virt-sparsify -q --in-place $QCOW
    mkdir -p /srv/work/out
    qemu-img convert -O qcow2 -c -o compression_type=zstd $QCOW $OUT
    rm -f $QCOW
    printf 'architecture: x86_64\ncreation_date: %s\nproperties:\n  description: %s (prod %s)\n  source: proxmox-%s%s\n  firmware: legacy-bios\n' \
        \$(date +%s) $NAME $ID $ID '$([[ "$MODE" == --v2v ]] && echo ", converted with virt-v2v and virtio-win 0.1.173")' >/srv/work/out/$NAME.metadata.yaml
    cd /srv/work/out && sha256sum $NAME.qcow2 $NAME.metadata.yaml >$NAME.SHA256SUMS
    qemu-img info $NAME.qcow2 | grep -E 'virtual size|disk size'" </dev/null

# 4. Pull to the workstation, check, and free the scratch VM.
mkdir -p "$DEST"
for f in "$NAME.qcow2" "$NAME.metadata.yaml" "$NAME.SHA256SUMS"; do
    vm "cat /srv/work/out/$f" </dev/null >"$DEST/$f"
done
(cd "$DEST" && sha256sum -c --quiet "$NAME.SHA256SUMS")
vm "rm -f /srv/work/out/$NAME.*" </dev/null
ls -l --block-size=M "$DEST"
