#!/usr/bin/env bash
#
# Turns a fresh Debian 13 host into a running virtual lab, or repairs and
# upgrades one: every step checks what is there first, and nothing that
# exists is overwritten (secrets, the ZFS pool, the Incus certificate, the
# admin account). See docs/content/setup/install.md.
#
#   sudo ./install.sh --domain D --pool-disk /dev/X --admin VU_ID [--acme-email E] [--dns IP]
#   sudo ./install.sh --check                   preflight, and the readiness checks if installed
#   sudo ./install.sh --domain D --pool-disk /dev/X --restore _DATA/backups/<date>
#
# The steps, in order: preflight, packages, the host guard (nftables, the
# lab-api address, sysctls, systemd units), labnet, Incus (pool, project
# "lab", the backend's restricted certificate), .env, [restore], the Compose
# stack, the first admin, the backup timer, then the readiness checks.

set -Eeuo pipefail

readonly ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT_DIR"

readonly INCUS_API=10.10.13.1:8443
readonly CERTS="$ROOT_DIR/_DATA/incus"
readonly BACKEND_UID=1001 # the nodejs user in backend/Dockerfile
readonly PENDING="$ROOT_DIR/_DATA/.restore-pending" # holds the backup's path until a restore finishes

DOMAIN="" POOL_DISK="" ADMIN="" ACME_EMAIL="" DNS="" RESTORE="" CHECK=false

log() { printf '[install] %s\n' "$*"; }
warn() { printf '[install] WARNING: %s\n' "$*" >&2; }
fail() { printf '[install] ERROR: %s\n' "$*" >&2; exit 1; }
usage() { sed -n '8,10p' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }

while (( $# )); do
	case "$1" in
		--domain) DOMAIN="${2:?}"; shift 2 ;;
		--pool-disk) POOL_DISK="${2:?}"; shift 2 ;;
		--admin) ADMIN="${2:?}"; shift 2 ;;
		--acme-email) ACME_EMAIL="${2:?}"; shift 2 ;;
		--dns) DNS="${2:?}"; shift 2 ;;
		--restore) RESTORE="$(cd "${2:?}" && pwd)"; shift 2 ;;
		--check) CHECK=true; shift ;;
		*) usage ;;
	esac
done

(( EUID == 0 )) || fail "run as root (sudo)"

compose() { docker compose --project-directory "$ROOT_DIR" "$@"; }
installed() { [[ -f .env ]] && command -v incus >/dev/null && systemctl is-enabled --quiet labnet 2>/dev/null; }
env_value() { sed -n "s/^$1=//p" .env | tail -1; }

# Copies a file into place; returns 0 when it changed.
put() {
	local src="$1" dst="$2" mode="${3:-0644}"
	cmp -s "$src" "$dst" && return 1
	install -D -m "$mode" "$src" "$dst"
}

# Whether a unit is down, or started before one of these files last changed.
# A rerun then still restarts what an interrupted run updated, and a run that
# changed nothing restarts nothing (a labnet restart pauses the lab).
stale() {
	local unit="$1" since f; shift
	systemctl is-active --quiet "$unit" || return 0
	since="$(date -d "$(systemctl show -P ActiveEnterTimestamp "$unit")" +%s)"
	for f in "$@"; do
		(( $(stat -c %Y "$f") > since )) && return 0
	done
	return 1
}




# ---- preflight ------------------------------------------------------------------

preflight() {
	local os; os="$(. /etc/os-release && echo "$ID $VERSION_ID")"
	[[ "$os" == "debian 13" ]] || fail "needs Debian 13, found $os"
	[[ -c /dev/kvm ]] || fail "no /dev/kvm: turn on nested virtualization for this VM"
	local mem; mem=$(awk '/MemTotal/ {print int($2 / 1024 / 1024)}' /proc/meminfo)
	(( mem >= 7 )) || fail "needs at least 8 GiB of RAM, found ${mem} GiB"
	$CHECK && return

	[[ -n "$DOMAIN" ]] || { [[ -f .env ]] && DOMAIN="$(env_value DOMAIN)"; }
	[[ -n "$DOMAIN" ]] || fail "--domain is required"
	if ! incus storage show default >/dev/null 2>&1 </dev/null; then
		[[ -n "$POOL_DISK" ]] || fail "--pool-disk is required (an empty disk for the VMs)"
		[[ -b "$POOL_DISK" ]] || fail "$POOL_DISK is not a block device"
		(( $(lsblk -n -o NAME "$POOL_DISK" | wc -l) == 1 )) || fail "$POOL_DISK has partitions; give an empty disk"
		# wipefs lists every signature, including ones blkid calls ambivalent.
		[[ -z "$(wipefs -n --noheadings "$POOL_DISK" 2>&1)" ]] || fail "$POOL_DISK holds a filesystem or signature; give an empty disk"
	fi
	getent hosts "$DOMAIN" >/dev/null || warn "$DOMAIN does not resolve here; ACME and students need it to"
	if [[ -n "$RESTORE" ]]; then
		[[ -f "$RESTORE/postgres.sql.gz" && -f "$RESTORE/env" ]] || fail "$RESTORE is not a backup (see scripts/backup.sh)"
		[[ ! -f .env || -f "$PENDING" ]] || fail "restore onto a fresh host: .env already exists"
	elif [[ -f "$PENDING" ]]; then
		fail "a restore did not finish: run again with --restore $(cat "$PENDING")"
	fi
}




# ---- packages -------------------------------------------------------------------

# ZFS comes from contrib and is built against the running kernel's headers.
install_packages() {
	local sources=/etc/apt/sources.list.d/debian.sources
	[[ -f "$sources" ]] && sed -i '/^Components:/{/contrib/!s/$/ contrib/}' "$sources"
	local pkgs=(linux-headers-"$(uname -r)" zfs-dkms zfsutils-linux incus genisoimage qemu-utils
		docker.io docker-compose nftables zstd xz-utils curl openssl)
	local p missing=()
	for p in "${pkgs[@]}"; do
		dpkg-query -W -f='${db:Status-Status}' "$p" 2>/dev/null | grep -qx installed || missing+=("$p")
	done
	if (( ${#missing[@]} == 0 )); then
		log "packages: present"
	else
		log "packages: installing ${missing[*]} (ZFS builds for this kernel: a few minutes)"
		apt-get update -q >/dev/null
		DEBIAN_FRONTEND=noninteractive apt-get install -y -q "${missing[@]}" >/dev/null
	fi
	modprobe zfs
	systemctl enable --now docker >/dev/null
}




# ---- the host guard and labnet ---------------------------------------------------

install_guard() {
	getent group labnet >/dev/null || groupadd --system labnet
	put labnet/host-guard.nft /etc/virtual-lab/host-guard.nft || true
	put deploy/host.nft /etc/virtual-lab/host.nft || true
	put deploy/virtual-lab-guard.service /etc/systemd/system/virtual-lab-guard.service || true
	put deploy/90-virtual-lab.conf /etc/sysctl.d/90-virtual-lab.conf || true
	sysctl -q --system
	for unit in incus.service incus-startup.service; do
		put deploy/incus-after-labnet.conf "/etc/systemd/system/$unit.d/labnet.conf" || true
	done
	put deploy/labnet.service /etc/systemd/system/labnet.service || true
	systemctl daemon-reload
	systemctl enable --quiet virtual-lab-guard
	if stale virtual-lab-guard /etc/virtual-lab/host-guard.nft /etc/virtual-lab/host.nft \
		/etc/systemd/system/virtual-lab-guard.service; then
		systemctl restart virtual-lab-guard
		log "guard: loaded"
	else
		log "guard: unchanged"
	fi
}

install_labnet() {
	if [[ -n "$DNS" || ! -f /etc/default/labnet ]]; then
		local dns tmp
		dns="${DNS:-$(awk '/^nameserver/ && $2 ~ /^[0-9.]+$/ {print $2; exit}' /etc/resolv.conf)}"
		[[ -n "$dns" ]] || fail "no IPv4 nameserver in /etc/resolv.conf; pass --dns"
		tmp="$(mktemp)"
		printf '# The resolver labnet forwards the lab'"'"'s DNS to (ip:port).\nLABNET_DNS=%s:53\n' "$dns" >"$tmp"
		put "$tmp" /etc/default/labnet || true
		rm -f "$tmp"
	fi
	./scripts/update-labnet.sh
	systemctl enable --quiet labnet
	if systemctl is-active --quiet labnet && stale labnet /etc/default/labnet /etc/systemd/system/labnet.service; then
		log "labnet: its settings changed; restarting (lab traffic pauses for about a second)"
		systemctl restart labnet
	fi
	systemctl start labnet
}




# ---- Incus -----------------------------------------------------------------------

# The API listens only on lab-api (10.10.13.1), which deploy/host.nft opens to
# the stack's exit container alone. Images are stored on the pool, not the
# root disk. The project "lab" refuses every NIC with a parent or network
# (restricted.networks.access names none), so only p2p taps are possible.
setup_incus() {
	if ! incus storage show default >/dev/null 2>&1 </dev/null; then
		log "incus: initialising (ZFS pool on $POOL_DISK)"
		incus admin init --preseed <<EOF
config:
  core.https_address: "$INCUS_API"
storage_pools:
- name: default
  driver: zfs
  config:
    source: $POOL_DISK
EOF
	fi
	[[ "$(incus config get core.https_address </dev/null)" == "$INCUS_API" ]] ||
		incus config set core.https_address "$INCUS_API" </dev/null
	incus storage volume show default images >/dev/null 2>&1 </dev/null ||
		incus storage volume create default images </dev/null
	[[ "$(incus config get storage.images_volume </dev/null)" == default/images ]] ||
		incus config set storage.images_volume default/images </dev/null
	if ! incus project show lab >/dev/null 2>&1 </dev/null; then
		incus project create lab </dev/null \
			-c restricted=true -c restricted.devices.nic=allow -c restricted.networks.access=none \
			-c features.images=true -c features.profiles=true -c features.storage.volumes=true
	fi

	# _DATA holds the Incus key, the database and the backups: root only.
	# Docker mounts from it as root; in the container only the mount counts.
	install -d -m 0700 "$ROOT_DIR/_DATA"
	chmod 0700 "$ROOT_DIR/_DATA"
	install -d -m 0750 "$CERTS"
	if [[ ! -f "$CERTS/client.crt" ]]; then
		log "incus: creating the backend's certificate (project lab only)"
		openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:secp384r1 -nodes -days 3650 \
			-subj /CN=virtuallab-backend -addext extendedKeyUsage=clientAuth \
			-keyout "$CERTS/client.key" -out "$CERTS/client.crt" 2>/dev/null
	fi
	# Trusted by fingerprint: a regenerated certificate replaces the old entry.
	local fp
	fp="$(openssl x509 -in "$CERTS/client.crt" -noout -fingerprint -sha256 | cut -d= -f2 | tr -d : | tr 'A-F' 'a-f')"
	if ! incus config trust show "$fp" >/dev/null 2>&1 </dev/null; then
		local old
		for old in $(incus config trust list --format csv -c nf </dev/null | awk -F, '$1 == "backend" {print $2}'); do
			incus config trust remove "$old" </dev/null
		done
		incus config trust add-certificate "$CERTS/client.crt" --restricted --projects lab --name backend </dev/null
	fi
	cp /var/lib/incus/server.crt "$CERTS/server.crt"
	chown -R "$BACKEND_UID:$BACKEND_UID" "$CERTS"
	chmod 0600 "$CERTS/client.key"
	log "incus: ready (API on $INCUS_API)"
}




# ---- .env --------------------------------------------------------------------------

secret() { openssl rand -hex 32; }

write_env() {
	local gid; gid="$(getent group labnet | cut -d: -f3)"
	if [[ ! -f .env ]]; then
		log ".env: generating secrets"
		umask 077
		cat >.env <<EOF
# Written by install.sh. Secrets are random; keep this file (backups copy it).
NODE_ENV=production
DOMAIN=$DOMAIN
PUBLIC_ORIGIN=https://$DOMAIN
CADDY_TLS=${ACME_EMAIL:-internal}
POSTGRES_USER=postgres
POSTGRES_DB=backend_db
POSTGRES_PASSWORD=$(secret)
BACKEND_JWT_SECRET=$(secret)
METRICS_TOKEN=$(secret)
LABNET_GID=$gid
EOF
		umask 022
	else
		# A restored .env may come from a host where the group had another id.
		if [[ "$(env_value LABNET_GID)" != "$gid" ]]; then
			sed -i '/^LABNET_GID=/d' .env
			echo "LABNET_GID=$gid" >>.env
		fi
		[[ -z "$ACME_EMAIL" || "$(env_value CADDY_TLS)" == "$ACME_EMAIL" ]] ||
			warn ".env keeps CADDY_TLS=$(env_value CADDY_TLS); edit it to change the certificate"
		log ".env: kept"
	fi
	chmod 0600 .env
}




# ---- restore -----------------------------------------------------------------------

# From a scripts/backup.sh folder: its .env (the same secrets, so passwords
# and sessions survive), its template images, and its database. Student VMs
# are not in backups, so their rows and groups are dropped.
# Resumable: _DATA/.restore-pending stays until restore_data finishes, a
# plain run refuses to start the site meanwhile, and the database loads in
# one transaction, so a failed load leaves it empty for the next try.
restore_env() {
	[[ -f "$PENDING" ]] && return
	log "restore: .env from $RESTORE"
	install -d -m 0700 "$ROOT_DIR/_DATA"
	install -m 0600 "$RESTORE/env" .env
	echo "$RESTORE" >"$PENDING"
}

restore_data() {
	local images="$RESTORE/../images"
	local alias fp files
	while read -r alias fp; do
		[[ -n "$alias" ]] || continue
		if incus image show "$alias" --project lab >/dev/null 2>&1 </dev/null; then
			log "restore: image $alias already present"
		elif incus image show "$fp" --project lab >/dev/null 2>&1 </dev/null; then
			incus image alias create "$alias" "$fp" --project lab </dev/null   # a second alias
		else
			log "restore: image $alias"
			# incus image export writes <fp> (metadata) and, for a split image
			# such as every VM template, <fp>.root (the disk).
			files=("$images/$fp")
			[[ -f "$images/$fp.root" ]] && files+=("$images/$fp.root")
			incus image import "${files[@]}" --alias "$alias" --project lab </dev/null
		fi
	done <"$RESTORE/images.txt"

	log "restore: database"
	mkdir -p _DATA/postgres
	compose up -d --wait virtual-lab-postgres
	local tables
	tables="$(compose exec -T virtual-lab-postgres sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Atc "SELECT count(*) FROM pg_tables WHERE schemaname = '"'public'"'"')"
	if (( tables == 0 )); then
		gunzip -c "$RESTORE/postgres.sql.gz" |
			compose exec -T virtual-lab-postgres sh -c 'psql -q -1 -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB"' >/dev/null
	else
		log "restore: the database was loaded by an earlier run"
	fi
	compose exec -T virtual-lab-postgres sh -c 'psql -q -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "DELETE FROM instances; DELETE FROM network_groups;"' </dev/null
	rm -f "$PENDING"
}




# ---- the stack and the first admin -------------------------------------------------

# A host that runUpdateThisStack.sh deployed keeps that revision's images;
# only a new host (or one still on :local) builds here.
start_stack() {
	mkdir -p _DATA/postgres _LOGS
	touch _LOGS/access.log
	local tag
	tag="$(docker inspect -f '{{.Config.Image}}' virtual-lab-backend 2>/dev/null | sed -n 's/^virtual-lab-backend://p' || true)"
	if [[ -n "$tag" && "$tag" != local ]]; then
		log "stack: keeping the deployed revision ($tag)"
		VIRTUAL_LAB_IMAGE_TAG="$tag" compose up -d --wait --quiet-pull --no-build
	else
		log "stack: building and starting"
		compose build --quiet
		compose up -d --wait --quiet-pull
	fi
}

ensure_admin() {
	local admins
	admins="$(compose exec -T virtual-lab-postgres sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Atc "SELECT count(*) FROM users WHERE role = '"'admin'"'"')"
	if (( admins > 0 )); then
		log "admin: present"
		return
	fi
	[[ -n "$ADMIN" ]] || { warn "there is no admin account: run again with --admin <vu id>"; return; }
	local password; password="$(openssl rand -base64 18)"
	compose exec -T -e ADMIN_PASSWORD="$password" virtual-lab-backend npm run --silent create-admin -- --vu-id "$ADMIN" >/dev/null
	printf '\n  Admin account %s, password (shown once): %s\n\n' "$ADMIN" "$password"
}

# The unit names the repository's path; it is written for wherever this is.
enable_backups() {
	local unit; unit="$(mktemp)"
	sed "s#/srv/virtual-lab#$ROOT_DIR#g" deploy/virtual-lab-backup.service >"$unit"
	put "$unit" /etc/systemd/system/virtual-lab-backup.service || true
	rm -f "$unit"
	put deploy/virtual-lab-backup.timer /etc/systemd/system/virtual-lab-backup.timer || true
	systemctl daemon-reload
	systemctl enable --now --quiet virtual-lab-backup.timer
	log "backups: nightly at 03:00 into _DATA/backups"
}




# ---- readiness ---------------------------------------------------------------------

# The proposal's four checks. Prints each and returns non-zero if any fails.
verify() {
	local ok=true domain; domain="$(env_value DOMAIN)"
	check() {
		local what="$1"; shift
		if "$@" >/dev/null 2>&1; then printf '  ok    %s\n' "$what"; else printf '  FAIL  %s\n' "$what"; ok=false; fi
	}
	incus_ok() {
		curl -sk --cert "$CERTS/client.crt" --key "$CERTS/client.key" "https://$INCUS_API/1.0?project=lab" | grep -q '"auth":"trusted"' &&
			incus storage show default </dev/null | grep -qx 'driver: zfs'
	}
	labnet_ok() {
		curl -sf --unix-socket /run/labnet/api.sock http://labnet/status >/dev/null || return 1
		for _ in $(seq 20); do   # the backend pushes within 10 s of starting
			curl -sf --unix-socket /run/labnet/api.sock http://labnet/policy >/dev/null && return 0
			sleep 1
		done
		return 1
	}
	guard_ok() { nft list table inet labnet_guard && nft list table arp labnet_guard && nft list table inet virtuallab_host; }
	site_ok() { curl -sfk --resolve "$domain:443:127.0.0.1" "https://$domain/api/health" | grep -q ok; }
	log "readiness:"
	check "Incus answers the backend's certificate; the pool is ZFS" incus_ok
	check "labnet is forwarding and has the backend's policy" labnet_ok
	check "the host guard is loaded" guard_ok
	check "https://$domain answers" site_ok
	$ok
}




# ---- main --------------------------------------------------------------------------

preflight
if $CHECK; then
	log "preflight: ok"
	installed || { log "not installed yet"; exit 0; }
	verify
	exit
fi

install_packages
install_guard
install_labnet
setup_incus
[[ -n "$RESTORE" ]] && restore_env
write_env
[[ -n "$RESTORE" ]] && restore_data
start_stack
ensure_admin
enable_backups
verify || fail "the lab is up, but a readiness check failed (above)"
log "done: https://$(env_value DOMAIN)"
