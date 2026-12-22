#!/usr/bin/env bash
#
# Throwaway Debian 13 VM for stage 0 of the labnet proposal, under the
# workstation's existing libvirt. Nothing is installed on the workstation:
# every volume lives in libvirt's default pool and `down` removes all of it.
#
#   ./labnet/spike/scratch-vm.sh up      create and boot labnet-s0
#   ./labnet/spike/scratch-vm.sh up --bare   the same, but plain Debian: nothing
#                                        installed, for testing install.sh from nothing
#   ./labnet/spike/scratch-vm.sh ssh     shell, or `ssh <command>` with stdin passed through
#   ./labnet/spike/scratch-vm.sh incus   set Incus up like V2: project "lab", restricted
#                                        backend certificate, test image and ISO (after up)
#   ./labnet/spike/scratch-vm.sh down    destroy the VM and every volume
#
# Getting the spike in:  tar -c labnet | ./labnet/spike/scratch-vm.sh ssh 'tar -x'
# First boot installs Incus and builds ZFS: watch `cloud-init status --wait`.

set -Eeuo pipefail

readonly NAME="labnet-s0"
readonly POOL="default"
readonly IMAGE_URL="https://cloud.debian.org/images/cloud/trixie/latest/debian-13-generic-amd64.qcow2"
readonly BASE="${NAME}-base.qcow2" ROOT="${NAME}-root.qcow2" ZPOOL="${NAME}-pool.qcow2"
# A dedicated passphrase-less key, so scripted sessions work without an agent.
readonly STATE="${XDG_STATE_HOME:-$HOME/.local/state}/${NAME}"
readonly KEY="$STATE/id_ed25519"

virsh() { command virsh -c qemu:///system "$@"; }
fail() { printf 'Error: %s\n' "$*" >&2; exit 1; }

ssh_key() {
    [[ -f "$KEY" ]] || { mkdir -p "$STATE" && ssh-keygen -q -t ed25519 -N '' -C "$NAME" -f "$KEY"; }
    cat "$KEY.pub"
}

# The generic image runs the stock kernel, which zfs-dkms builds against; the
# cloud image's kernel has no matching headers package. Headers are pinned to
# the running kernel, because linux-headers-amd64 may point at a newer one.
user_data() {
    cat <<EOF
#cloud-config
hostname: ${NAME}
ssh_authorized_keys:
  - $(ssh_key)
EOF
    [[ "${1:-}" == --bare ]] && return
    cat <<EOF
write_files:
  - path: /etc/modprobe.d/zfs.conf
    content: "options zfs zfs_arc_max=2147483648\n"
runcmd:
  - sed -i '/^Components:/{/contrib/!s/\$/ contrib/}' /etc/apt/sources.list.d/debian.sources
  - apt-get update
  - DEBIAN_FRONTEND=noninteractive apt-get install -y linux-headers-\$(uname -r) zfs-dkms zfsutils-linux incus genisoimage qemu-utils zstd golang-go ethtool sysstat ntfs-3g iputils-arping nftables git
  - modprobe zfs
  - usermod -aG incus-admin debian
  - systemctl enable --now fstrim.timer
EOF
}

cmd_up() {
    [[ $# == 0 || "$1" == --bare ]] || fail "up takes only --bare"
    virsh dominfo "$NAME" >/dev/null 2>&1 && fail "$NAME already exists; run down first"

    local dir free
    dir=$(virsh pool-dumpxml "$POOL" | sed -n 's:.*<path>\(.*\)</path>.*:\1:p')
    free=$(df --output=avail -BG "$dir" | tail -1 | tr -dc 0-9)
    (( free >= 80 )) || printf 'Warning: only %sG free under %s; stage 0 may need up to ~70G\n' "$free" "$dir" >&2

    # Global, not local: the EXIT trap runs after this function has returned.
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT
    curl -fL --progress-bar -o "$tmp/base.qcow2" "$IMAGE_URL"
    user_data "$@" >"$tmp/user-data"

    # Raw volume of the exact size, then upload: libvirt probes it as qcow2 on refresh.
    virsh vol-create-as "$POOL" "$BASE" "$(stat -c %s "$tmp/base.qcow2")" --format raw >/dev/null
    virsh vol-upload --pool "$POOL" "$BASE" "$tmp/base.qcow2"
    virsh pool-refresh "$POOL" >/dev/null
    virsh vol-create-as "$POOL" "$ROOT" 50G --format qcow2 \
        --backing-vol "$BASE" --backing-vol-format qcow2 >/dev/null
    virsh vol-create-as "$POOL" "$ZPOOL" 60G --format qcow2 >/dev/null

    # UEFI, because on the workstation's QEMU 11.1 SeaBIOS resets the guest
    # the moment GRUB hands over to the kernel.
    virt-install --connect qemu:///system --import --noautoconsole \
        --name "$NAME" --memory 16384 --vcpus 6 --cpu host-passthrough \
        --osinfo debian13 --graphics none --network network=default --boot uefi \
        --disk "vol=$POOL/$ROOT,bus=virtio,discard=unmap" \
        --disk "vol=$POOL/$ZPOOL,bus=virtio,discard=unmap" \
        --cloud-init "user-data=$tmp/user-data"

    echo "Booting. Then: $0 ssh 'cloud-init status --wait'"
}

vm_ip() {
    virsh domifaddr "$NAME" | awk '/ipv4/ {split($4, a, "/"); print a[1]; exit}'
}

# Host keys are not recorded: the VM is local, NATed and rebuilt at will.
cmd_ssh() {
    local ip
    ip=$(vm_ip)
    [[ -n "$ip" ]] || fail "$NAME has no address yet"
    exec ssh -i "$KEY" -o IdentitiesOnly=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
        "debian@$ip" "$@"
}

# Incus as the V2 host runs it, for the backend's live tests: the HTTPS API,
# a restricted project "lab" and a client certificate that may only use it.
# restricted.networks.access names no real network, so a NIC with a parent
# or network (macvlan, bridged, physical...) is refused while p2p, which has
# neither, is allowed. The certificates land in $STATE/incus.
cmd_incus() {
    "$0" ssh 'sudo bash -s' <<'EOF'
set -Eeuo pipefail
# Every incus command gets </dev/null: several read YAML from a non-tty stdin,
# which here is the rest of this script. Each step is skipped if done.
incus storage show default >/dev/null 2>&1 || incus admin init --preseed <<'PRESEED'
config:
  core.https_address: ":8443"
storage_pools:
- name: default
  driver: zfs
  config:
    source: /dev/vdb
PRESEED
if ! incus project show lab >/dev/null 2>&1 </dev/null; then
    incus project create lab </dev/null \
        -c restricted=true -c restricted.devices.nic=allow -c restricted.networks.access=none \
        -c features.images=true -c features.profiles=true -c features.storage.volumes=true
    incus profile device add default root disk path=/ pool=default size=8GiB --project lab </dev/null
fi
cd /root
if [ ! -f client.crt ]; then
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -nodes -days 3650 \
        -subj /CN=virtuallab-backend -addext extendedKeyUsage=clientAuth \
        -keyout client.key -out client.crt 2>/dev/null
    incus config trust add-certificate client.crt --restricted --projects lab --name backend </dev/null
fi
incus image show t-alpine --project lab >/dev/null 2>&1 </dev/null ||
    incus image copy images:alpine/edge local: --vm --alias t-alpine --target-project lab </dev/null
# A tiny ISO volume, as scripts/import-iso.sh makes them, for the live test.
if ! incus storage volume show default t-iso --project lab >/dev/null 2>&1 </dev/null; then
    mkdir -p /tmp/t-iso && echo test >/tmp/t-iso/README
    genisoimage -quiet -o /tmp/t-iso.iso /tmp/t-iso
    incus storage volume import default /tmp/t-iso.iso t-iso --type=iso --project lab </dev/null
fi
EOF
    mkdir -p "$STATE/incus"
    "$0" ssh 'sudo cat /root/client.crt' >"$STATE/incus/client.crt"
    "$0" ssh 'sudo cat /root/client.key' >"$STATE/incus/client.key"
    "$0" ssh 'sudo cat /var/lib/incus/server.crt' >"$STATE/incus/server.crt"
    chmod 600 "$STATE/incus/client.key"
    echo "INCUS_URL=https://$(vm_ip):8443"
    echo "INCUS_CERT_DIR=$STATE/incus"
}

cmd_down() {
    virsh destroy "$NAME" 2>/dev/null || true
    virsh undefine "$NAME" --nvram --remove-all-storage 2>/dev/null || true
    virsh vol-delete --pool "$POOL" "$BASE" 2>/dev/null || true
    rm -rf "$STATE"
    echo "Removed $NAME and its volumes."
}

case "${1:-}" in
    up) shift; cmd_up "$@" ;;
    ssh) shift; cmd_ssh "$@" ;;
    incus) cmd_incus ;;
    down) cmd_down ;;
    *) sed -n '3,17p' "$0" >&2; exit 2 ;;
esac
