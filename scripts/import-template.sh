#!/usr/bin/env bash
#
# Imports a VM disk into Incus as a template image (project "lab"), under the
# alias a template's "image" field names. Run as root on the lab host.
#
#   import-template.sh v2-templates/<name>       a saved template folder: <name>.qcow2,
#                                                <name>.metadata.yaml, checked against
#                                                <name>.SHA256SUMS; the alias is <name>
#   import-template.sh disk.qcow2 ALIAS [--legacy-bios] [--description TEXT]
#
# --legacy-bios marks the image firmware: legacy-bios, for disks that boot
# SeaBIOS (everything saved from Proxmox): the backend then turns CSM on and
# Secure Boot off for each VM made from it.

set -Eeuo pipefail

fail() { printf 'import-template: %s\n' "$*" >&2; exit 1; }
usage() { sed -n '6,9p' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }

(( EUID == 0 )) || fail "run as root (sudo)"
(( $# >= 1 )) || usage

src="$1"; shift
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

if [[ -d "$src" ]]; then
	name="$(basename "$src")"
	alias="${1:-$name}"
	(( $# <= 1 )) || usage
	[[ -f "$src/$name.qcow2" && -f "$src/$name.metadata.yaml" ]] || fail "$src has no $name.qcow2 and $name.metadata.yaml"
	if [[ -f "$src/$name.SHA256SUMS" ]]; then
		echo "Checking $name against its SHA256SUMS"
		(cd "$src" && sha256sum --quiet -c "$name.SHA256SUMS") || fail "checksum mismatch"
	fi
	disk="$src/$name.qcow2"
	cp "$src/$name.metadata.yaml" "$work/metadata.yaml"
else
	[[ -f "$src" ]] || fail "$src: no such file or folder"
	alias="${1:-}"; [[ -n "$alias" ]] || usage; shift
	firmware="" description="$alias"
	while (( $# )); do
		case "$1" in
			--legacy-bios) firmware=legacy-bios; shift ;;
			--description) description="${2:?}"; shift 2 ;;
			*) usage ;;
		esac
	done
	qemu-img info "$src" | grep -q '^file format: qcow2$' || fail "$src is not a qcow2 disk"
	disk="$src"
	{
		printf 'architecture: x86_64\ncreation_date: %s\nproperties:\n  description: "%s"\n' "$(date +%s)" "$description"
		[[ -z "$firmware" ]] || printf '  firmware: %s\n' "$firmware"
	} >"$work/metadata.yaml"
fi

[[ "$alias" =~ ^[a-z0-9][a-z0-9-]{0,62}$ ]] || fail "alias must be lowercase letters, digits and dashes"
if incus image alias list --project lab --format csv </dev/null | cut -d, -f1 | grep -qx "$alias"; then
	fail "an image with the alias $alias exists; delete it first (incus image delete $alias --project lab)"
fi

tar -cJf "$work/metadata.tar.xz" -C "$work" metadata.yaml
echo "Importing $alias (a large disk takes minutes)"
incus image import "$work/metadata.tar.xz" "$disk" --alias "$alias" --project lab --quiet </dev/null
incus image list "$alias" --project lab -c lfpsd </dev/null
