#!/usr/bin/env bash
#
# The lab's backup, run nightly by virtual-lab-backup.timer (deploy/). Local
# only: it protects against a bad deploy or a mistake, not against losing the
# host's disk (an accepted limit, see the labnet proposal).
#
#   _DATA/backups/<date>/postgres.sql.gz   the database (pg_dump)
#   _DATA/backups/<date>/env               .env, with its secrets (mode 0600)
#   _DATA/backups/<date>/images.txt        "<alias> <fingerprint>" per template image
#   _DATA/backups/images/<fingerprint>.*   each image, exported once: images
#                                          rarely change and are gigabytes each
#
# Day folders older than KEEP_DAYS (14) go, and then every image no remaining
# day lists. Student VMs are not backed up. Restore on a fresh host with
# install.sh --restore _DATA/backups/<date>. Run as root.

set -Eeuo pipefail

readonly ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly DEST="$ROOT_DIR/_DATA/backups"
readonly KEEP_DAYS="${KEEP_DAYS:-14}"

log() { printf '[backup] %s\n' "$*"; }
(( EUID == 0 )) || { echo "backup: run as root" >&2; exit 1; }
cd "$ROOT_DIR"

# One at a time: the timer and a manual run share the folders below.
exec 9>/run/lock/virtual-lab-backup.lock
flock -n 9 || { log "another backup is running"; exit 0; }

day="$DEST/$(date +%Y-%m-%d)"
partial="$day.partial"
install -d -m 0700 "$DEST" "$DEST/images"
rm -rf "$DEST"/*.partial "$DEST/images/.partial"   # what an interrupted run left
install -d -m 0700 "$partial"

log "database"
docker compose --project-directory "$ROOT_DIR" exec -T virtual-lab-postgres \
	sh -c 'pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB"' | gzip >"$partial/postgres.sql.gz"
install -m 0600 .env "$partial/env"

# Every alias in the lab project, with the full fingerprint it points at.
incus image alias list --project lab --format csv </dev/null | while IFS=, read -r alias fp _; do
	fp="$(incus image info "$fp" --project lab </dev/null | sed -n 's/^Fingerprint: //p')"
	printf '%s %s\n' "$alias" "$fp" >>"$partial/images.txt"
	# <fp> (the metadata) arrives last, by rename, so its presence means the
	# export finished; an interrupted one is redone next time.
	[[ -e "$DEST/images/$fp" ]] && continue
	log "image $alias ($fp): exporting"
	stage="$DEST/images/.partial"
	install -d -m 0700 "$stage"
	incus image export "$fp" "$stage/$fp" --project lab </dev/null >/dev/null
	[[ -e "$stage/$fp.root" ]] && mv "$stage/$fp.root" "$DEST/images/"
	mv "$stage/$fp" "$DEST/images/"
	rmdir "$stage"
done
touch "$partial/images.txt"

rm -rf "$day"
mv "$partial" "$day"
log "wrote $day"

find "$DEST" -mindepth 1 -maxdepth 1 -type d -name '20??-??-??' -mtime +"$KEEP_DAYS" -exec rm -rf {} +
for f in "$DEST"/images/*; do
	[[ -e "$f" ]] || continue
	fp="$(basename "$f")"; fp="${fp%%.*}"
	grep -qs " $fp\$" "$DEST"/20??-??-??/images.txt || { log "dropping unused $(basename "$f")"; rm -f "$f"; }
done
