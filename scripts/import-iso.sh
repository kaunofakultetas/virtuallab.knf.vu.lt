#!/usr/bin/env bash
#
# Puts an installer ISO on the lab host as an Incus volume (project "lab"),
# where the admin UI's "New VM from ISO" lists it. Run as root on the lab host.
#
#   import-iso.sh FILE.iso [NAME]
#
# NAME defaults to the file's name, lowercased, without .iso. Remove one with
# incus storage volume delete default NAME --project lab.

set -Eeuo pipefail

fail() { printf 'import-iso: %s\n' "$*" >&2; exit 1; }
usage() { sed -n '6p' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }

(( EUID == 0 )) || fail "run as root (sudo)"
(( $# >= 1 && $# <= 2 )) || usage
file="$1"
[[ -f "$file" ]] || fail "$file: no such file"
name="${2:-$(basename "$file" .iso | tr 'A-Z_. ' 'a-z---')}"
[[ "$name" =~ ^[a-z0-9][a-z0-9-]{0,62}$ ]] || fail "name must be lowercase letters, digits and dashes: $name"

echo "Importing $name ($(du -h "$file" | cut -f1))"
incus storage volume import default "$file" "$name" --type=iso --project lab </dev/null
incus storage volume list default --project lab -c ntc </dev/null
