#!/usr/bin/env bash
#
# Turns a prepared VM into a template image (project "lab"): the way to change
# a template, or to make one from a VM installed from an ISO. Run as root on
# the lab host. The admin UI's "Save as template" does the same and also
# creates the template; after this script, create it in the admin UI.
#
#   publish-template.sh INSTANCE_ID ALIAS [--description TEXT]
#
# Clean the guest first (infra/templates/linux_cleanup.sh). The VM is stopped
# and stays. The image is marked with the VM's firmware (legacy BIOS, or UEFI
# without Secure Boot), so VMs made from it boot the same way.

set -Eeuo pipefail

fail() { printf 'publish-template: %s\n' "$*" >&2; exit 1; }
usage() { sed -n '8p' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }

(( EUID == 0 )) || fail "run as root (sudo)"
(( $# >= 2 )) || usage
id="$1" alias="$2"; shift 2
description="$alias"
while (( $# )); do
	case "$1" in
		--description) description="${2:?}"; shift 2 ;;
		*) usage ;;
	esac
done

[[ "$id" =~ ^[0-9]+$ ]] || fail "the instance id is a number (the # in the admin UI)"
[[ "$alias" =~ ^[a-z0-9][a-z0-9-]{0,62}$ ]] || fail "alias must be lowercase letters, digits and dashes"
if incus image alias list --project lab --format csv </dev/null | cut -d, -f1 | grep -qx "$alias"; then
	fail "an image with the alias $alias exists; pick another or delete it (incus image delete $alias --project lab)"
fi

# lab-<id in base 36>, as the backend names VMs (backend/src/labnet.ts incusName).
digits=0123456789abcdefghijklmnopqrstuvwxyz n="$id" b36=""
while (( n > 0 )); do b36="${digits:n % 36:1}$b36"; n=$(( n / 36 )); done
vm="lab-${b36:-0}"
incus info "$vm" --project lab >/dev/null 2>&1 </dev/null || fail "no VM $vm (instance $id)"

props=("description=$description")
# As the backend's firmwareOf (backend/src/incus.ts).
if [[ "$(incus config get "$vm" security.csm --project lab </dev/null)" == true ]]; then
	props+=(firmware=legacy-bios)
elif [[ "$(incus config get "$vm" security.secureboot --project lab </dev/null)" == false ]]; then
	props+=(firmware=uefi-no-secureboot)
fi

if [[ "$(incus list "$vm" --project lab --format csv -c s </dev/null)" != STOPPED ]]; then
	echo "Stopping $vm"
	incus stop "$vm" --project lab </dev/null
fi
echo "Publishing $vm as $alias (a large disk takes minutes)"
incus publish "$vm" --project lab --alias "$alias" "${props[@]}" </dev/null
incus image list "$alias" --project lab -c lfpsd </dev/null
