#!/usr/bin/env bash
#
# The V2 lab host's operations, from the workstation: each subcommand is one
# reviewable remote action, so it can be granted narrowly instead of allowing
# arbitrary remote shell (the V1 hosts have scripts/dev-remote.sh).
#
#   LAB_REMOTE_HOST=<ip> ./scripts/lab-remote.sh <command>
#
# Read-only:
#   status                 stack images and health, labnet and Incus at a glance
#   check                  install.sh --check: preflight and the readiness checks
#   logs <service>         the last 200 lines of a Compose service, or "labnet"
#   labnet-log <id>        labnet's decisions and flows for instance <id>'s port
#   report                 the soak summary: readiness, restarts, drops, errors, capacity
#
# Changing:
#   clone [ref]            first time: git clone the repository (default ref V2)
#   install [args...]      sudo ./install.sh args...
#   deploy                 git pull --ff-only, then ./runUpdateThisStack.sh
#   import-template <dir>  stream a v2-templates/<name> folder from here and import it
#   import-iso <file.iso>  stream an installer ISO from here and import it
#   publish-template <id> <alias>
#                          stop instance <id> and publish it as a template image
#   backup                 run scripts/backup.sh now
#   matrix                 the isolation matrix on real VMs (scripts/matrix)
#
# Settings: LAB_REMOTE_HOST (required), LAB_REMOTE_USER (default debian, with
# passwordless sudo), LAB_REMOTE_ROOT (default /srv/virtual-lab),
# LAB_REMOTE_KEY (an SSH key; default: the agent's). No command prints .env.

set -Eeuo pipefail

readonly REPO_URL="https://github.com/kaunofakultetas/virtuallab.knf.vu.lt.git"
readonly HOST="${LAB_REMOTE_HOST:?Set LAB_REMOTE_HOST to the lab host}"
readonly USER_="${LAB_REMOTE_USER:-debian}"
readonly ROOT="${LAB_REMOTE_ROOT:-/srv/virtual-lab}"

fail() { printf 'lab-remote: %s\n' "$*" >&2; exit 1; }
usage() { sed -n '6,26p' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }

ssh_opts=(-o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 -o StrictHostKeyChecking=accept-new)
[[ -n "${LAB_REMOTE_KEY:-}" ]] && ssh_opts+=(-i "$LAB_REMOTE_KEY" -o IdentitiesOnly=yes)

# Runs bash on the host as root, in the checkout: the script comes on stdin,
# so it needs no quoting. Remote commands that read stdin get </dev/null.
# Arguments become $1... there.
on_host() {
	ssh "${ssh_opts[@]}" "$USER_@$HOST" sudo bash -s -- "$ROOT" "$@"
}
readonly PRELUDE='ROOT="$1"; shift; cd "$ROOT" 2>/dev/null || true; compose() { docker compose --project-directory "$ROOT" "$@"; }'

cmd_status() {
	on_host <<EOF
$PRELUDE
compose ps --format 'table {{.Name}}\t{{.Image}}\t{{.Status}}' </dev/null
echo
for u in virtual-lab-guard labnet incus virtual-lab-backup.timer; do printf '%-26s %s\n' "\$u" "\$(systemctl is-active "\$u")"; done
echo
curl -s --unix-socket /run/labnet/api.sock http://labnet/status | python3 -c '
import json, sys
s = json.load(sys.stdin)
print("labnet revision", s["revision"][:12] or "(no policy)", "generation", s["generation"], "VM ports", len(s["ports"]) - 1)'
echo
incus list --project lab -c ns4 </dev/null
EOF
}

cmd_check() {
	on_host <<EOF
$PRELUDE
./install.sh --check </dev/null
EOF
}

cmd_logs() {
	local svc="${1:-}"
	[[ "$svc" == labnet || "$svc" =~ ^virtual-lab-[a-z0-9-]+$ ]] || fail "logs <virtual-lab-* service | labnet>"
	on_host "$svc" <<EOF
$PRELUDE
if [ "\$1" = labnet ]; then journalctl -u labnet -n 200 --no-pager; else compose logs --tail 200 --no-color "\$1" </dev/null; fi
EOF
}

base36() {
	local n="$1" digits=0123456789abcdefghijklmnopqrstuvwxyz out=""
	(( n == 0 )) && { echo 0; return; }
	while (( n > 0 )); do out="${digits:n % 36:1}$out"; n=$(( n / 36 )); done
	echo "$out"
}

cmd_labnet_log() {
	local id="${1:-}"
	[[ "$id" =~ ^[0-9]+$ ]] || fail "labnet-log <instance id>"
	on_host "lnt-$(base36 "$id")" <<EOF
$PRELUDE
curl -sf --unix-socket /run/labnet/api.sock "http://labnet/ports/\$1/log" | python3 -m json.tool ||
	echo "labnet has no port \$1 (is the VM running?)"
EOF
}

# The soak's daily summary. An incident is a connection that should work and
# doesn't (or the reverse), a labnet restart that was not a deploy, a failed
# policy push, or lost readiness: the counters below point at the last three.
cmd_report() {
	on_host <<'EOF'
ROOT="$1"; shift; cd "$ROOT"
compose() { docker compose --project-directory "$ROOT" "$@"; }
echo "== $(hostname) $(date -u +%FT%TZ)"
./install.sh --check </dev/null | sed -n '/readiness/,$p'

echo; echo "== restarts"
echo "labnet: $(systemctl show -P NRestarts labnet) since $(systemctl show -P ActiveEnterTimestamp labnet)"
for c in $(docker ps --format '{{.Names}}' | grep '^virtual-lab-' | sort); do
	echo "$c: $(docker inspect -f '{{.RestartCount}} restarts, up since {{.State.StartedAt}}' "$c")"
done

echo; echo "== labnet drops by reason, since it started"
curl -s --unix-socket /run/labnet/api.sock http://labnet/metrics | python3 -c '
import re, sys, collections
n = collections.Counter()
for line in sys.stdin:
    m = re.match(r"labnet_drops_total\{.*reason=\"([^\"]+)\".*\} (\d+)", line)
    if m: n[m[1]] += int(m[2])
for r, c in sorted(n.items()): print(f"{r:24} {c}")'

echo; echo "== backend"
token="$(sed -n 's/^METRICS_TOKEN=//p' .env)"
compose exec -T virtual-lab-backend node -e '
fetch("http://127.0.0.1:3000/metrics", { headers: { authorization: "Bearer " + process.argv[1] } })
  .then((r) => r.text())
  .then((t) => t.split("\n").filter((l) => /^(labnet_sync_errors_total|incus_up|incus_vms_total|incus_api_errors_total)/.test(l)).forEach((l) => console.log(l)))' "$token" </dev/null 2>/dev/null
echo "error lines in the last 24 h: $(compose logs --since 24h --no-color virtual-lab-backend </dev/null 2>/dev/null | grep -c '"level":50' || true)"

echo; echo "== capacity"
zpool list -H -o name,size,alloc,free,capacity default
free -h | sed -n 2p
df -h / | tail -1
EOF
}

cmd_clone() {
	local ref="${1:-V2}"
	[[ "$ref" =~ ^[A-Za-z0-9._/-]+$ ]] || fail "clone [ref]"
	on_host "$REPO_URL" "$ref" <<'EOF'
ROOT="$1"; url="$2"; ref="$3"
command -v git >/dev/null || { apt-get update -q >/dev/null && DEBIAN_FRONTEND=noninteractive apt-get install -y -q git >/dev/null; } </dev/null
if [ -d "$ROOT/.git" ]; then echo "$ROOT is already a checkout"; else git clone -q --branch "$ref" "$url" "$ROOT" </dev/null && echo "cloned $ref into $ROOT"; fi
EOF
}

cmd_install() {
	on_host "$@" <<EOF
$PRELUDE
./install.sh "\$@" </dev/null
EOF
}

cmd_deploy() {
	on_host <<EOF
$PRELUDE
git -c safe.directory="\$ROOT" pull --ff-only </dev/null && ./runUpdateThisStack.sh </dev/null
EOF
}

cmd_import_template() {
	local dir="${1:-}"
	[[ -d "$dir" ]] || fail "import-template <v2-templates/name folder>"
	local name; name="$(basename "$dir")"
	[[ "$name" =~ ^[a-z0-9][a-z0-9-]*$ ]] || fail "unexpected template name: $name"
	echo "Sending $name ($(du -sh "$dir" | cut -f1)); a large one takes a while"
	tar -c -C "$(dirname "$dir")" "$name" |
		ssh "${ssh_opts[@]}" "$USER_@$HOST" sudo sh -c "'mkdir -p /srv/templates && tar -x -C /srv/templates'"
	on_host "$name" <<EOF
$PRELUDE
./scripts/import-template.sh "/srv/templates/\$1" </dev/null && rm -rf "/srv/templates/\$1"
EOF
}

cmd_import_iso() {
	local file="${1:-}"
	[[ -f "$file" ]] || fail "import-iso <file.iso>"
	local name; name="$(basename "$file")"
	[[ "$name" =~ ^[A-Za-z0-9._-]+\.iso$ ]] || fail "unexpected ISO name: $name"
	echo "Sending $name ($(du -h "$file" | cut -f1)); a large one takes a while"
	ssh "${ssh_opts[@]}" "$USER_@$HOST" sudo sh -c "'mkdir -p /srv/templates && cat > /srv/templates/$name'" <"$file"
	on_host "$name" <<EOF
$PRELUDE
./scripts/import-iso.sh "/srv/templates/\$1" </dev/null && rm -f "/srv/templates/\$1"
EOF
}

cmd_publish_template() {
	[[ "${1:-}" =~ ^[0-9]+$ && "${2:-}" =~ ^[a-z0-9][a-z0-9-]*$ ]] || fail "publish-template <instance id> <alias>"
	on_host "$1" "$2" <<EOF
$PRELUDE
./scripts/publish-template.sh "\$1" "\$2" </dev/null
EOF
}

cmd_backup() {
	on_host <<EOF
$PRELUDE
./scripts/backup.sh </dev/null
EOF
}

cmd_matrix() {
	on_host <<EOF
$PRELUDE
compose --profile matrix run --rm --build virtual-lab-matrix </dev/null
EOF
}

case "${1:-}" in
	status) cmd_status ;;
	check) cmd_check ;;
	logs) shift; cmd_logs "$@" ;;
	labnet-log) shift; cmd_labnet_log "$@" ;;
	report) cmd_report ;;
	clone) shift; cmd_clone "$@" ;;
	install) shift; cmd_install "$@" ;;
	deploy) cmd_deploy ;;
	import-template) shift; cmd_import_template "$@" ;;
	import-iso) shift; cmd_import_iso "$@" ;;
	publish-template) shift; cmd_publish_template "$@" ;;
	backup) cmd_backup ;;
	matrix) cmd_matrix ;;
	*) usage ;;
esac
