#!/usr/bin/env bash
#
# Builds labnet (labnet/Dockerfile, no Go on the host) and, when the binary
# differs from /usr/local/bin/labnet, installs it and restarts labnet.service.
# A restart pauses all lab traffic for about a second; connections through
# the egress proxy are cut. Run as root.
#
# Used by install.sh and runUpdateThisStack.sh.

set -Eeuo pipefail

readonly ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly TARGET=/usr/local/bin/labnet

(( EUID == 0 )) || { echo "update-labnet: run as root" >&2; exit 1; }

out="$(mktemp -d)"
trap 'rm -rf "$out"' EXIT

docker build --quiet --target bin --output "type=local,dest=$out" "$ROOT_DIR/labnet" >/dev/null

if cmp -s "$out/labnet" "$TARGET"; then
	echo "[labnet] unchanged"
	exit 0
fi

# The old binary comes back if the new one does not start, so the lab keeps
# its network, and a rerun tries the new one again rather than "unchanged".
[[ -e "$TARGET" ]] && cp -p "$TARGET" "$TARGET.prev"
install -m 0755 "$out/labnet" "$TARGET.new"
mv "$TARGET.new" "$TARGET"
if systemctl is-enabled --quiet labnet 2>/dev/null; then
	echo "[labnet] installed a new binary; restarting (lab traffic pauses for about a second)"
	if ! systemctl restart labnet; then
		if [[ -e "$TARGET.prev" ]]; then
			mv "$TARGET.prev" "$TARGET"
			systemctl restart labnet || true
			echo "[labnet] ERROR: the new binary did not start; the previous one is back" >&2
		fi
		exit 1
	fi
else
	echo "[labnet] installed"
fi
rm -f "$TARGET.prev"
