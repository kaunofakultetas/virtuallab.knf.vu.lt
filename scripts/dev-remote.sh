#!/usr/bin/env bash

set -Eeuo pipefail

# Fixed entry point for the development Proxmox host operations that the
# network-architecture work needs to repeat. Each subcommand is a single,
# reviewable remote action so it can be granted narrowly instead of allowing
# arbitrary remote shell access.

readonly DEFAULT_HOST="172.16.0.34"
readonly DEFAULT_CTID="201"
readonly DEFAULT_INSTALL_ROOT="/srv/virtual-proxmox-lab"

readonly HOST="${DEV_REMOTE_HOST:-$DEFAULT_HOST}"
readonly CTID="${DEV_REMOTE_CTID:-$DEFAULT_CTID}"
readonly INSTALL_ROOT="${DEV_REMOTE_INSTALL_ROOT:-$DEFAULT_INSTALL_ROOT}"

usage() {
    cat <<'EOF'
Usage:
  ./scripts/dev-remote.sh <command>

Commands:
  deploy            Run runUpdateThisStack.sh --allow-dirty inside the API LXC.
  preflight-tokens  Run the secret-safe Proxmox network token lifecycle preflight.
  attempt-status    Print the newest reconciliation attempt summary.
  attempt-detail    Print the newest attempt's revision, actions, and checks.
  attempt-timings   Per-step apply durations over the last 14 days.
  configure-gateway <mgmt> <trunk> <uplink> <resolvers>
                    Record the Gateway guest interface names and resolvers.
  settings          List persisted settings (metadata) keys and values.
  groups            List persisted network groups and their allocations.
  group-errors      Non-active groups with last_error, and failed apply attempts.
  templates         List templates and how students connect to them.
  dump-config       Templates, lab profiles and admins as SQL inserts, for V2 (stdout).
  template-configs  Firmware, machine, disk and NIC lines of templates and build images.
  export-disk <vmid>
                    Stream a guest's boot disk to stdout, zstd-compressed.
  instances         List live instances with their template and address.
  guacd-logs        Tail the Guacamole/guacd log from the Access LXC (200).
  vnets             List Proxmox SDN VNets and zones.
  status            Print Compose service state.

Environment overrides:
  DEV_REMOTE_HOST          Proxmox host (default: 172.16.0.34)
  DEV_REMOTE_CTID          API LXC id (default: 201)
  DEV_REMOTE_INSTALL_ROOT  Checkout path (default: /srv/virtual-proxmox-lab)

No command prints secrets, .env contents, or token values.
EOF
}

fail() {
    printf 'Error: %s\n' "$*" >&2
    exit 1
}

# Runs a command on the Proxmox host itself.
on_host() {
    ssh -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 \
        "root@${HOST}" "$@"
}

# Runs a shell snippet inside the API LXC, rooted at the checkout.
in_ct() {
    on_host "pct exec ${CTID} -- sh -c 'cd ${INSTALL_ROOT} && $1'"
}

cmd_deploy() {
    in_ct "./runUpdateThisStack.sh --allow-dirty"
}

cmd_preflight_tokens() {
    in_ct "docker compose exec -T virtual-lab-backend npm run preflight-network-tokens"
}

cmd_attempt_status() {
    in_ct "docker compose exec -T virtual-lab-postgres sh -c '\''psql -x -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" -c \"SELECT id, mode, status, phase, applied_revision, error_code, created_at FROM network_reconciliation_attempts ORDER BY id DESC LIMIT 1\"'\''"
}

# Prints the newest attempt's desired revision, planned actions, and checks, so
# an apply decision can be reviewed before it is made. The SQL deliberately
# contains no single quotes, which keeps the nested shell quoting readable.
cmd_attempt_detail() {
    in_ct "docker compose exec -T virtual-lab-postgres sh -c '\''psql -x -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" -c \"SELECT id, desired_revision, jsonb_array_length(checks) AS n_checks, jsonb_array_length(actions) AS n_actions FROM network_reconciliation_attempts ORDER BY id DESC LIMIT 1\" -c \"SELECT jsonb_pretty(actions) AS actions FROM network_reconciliation_attempts ORDER BY id DESC LIMIT 1\" -c \"SELECT jsonb_pretty(checks) AS checks FROM network_reconciliation_attempts ORDER BY id DESC LIMIT 1\"'\''"
}

# How long each provisioning/teardown step takes, from the attempt log. The
# SQL travels over stdin rather than through the nested shell quoting, so it can
# use ordinary string literals. Access-trunk attempts carry component "access"
# like the Access policy, so they are told apart by their own check key.
cmd_attempt_timings() {
    in_ct "docker compose exec -T virtual-lab-postgres sh -c '\''psql -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\"'\''" <<'SQL'
SELECT
    CASE WHEN checks @> '[{"key": "access-trunk-live"}]' THEN 'access-trunk'
         ELSE checks->0->>'component' END AS step,
    status,
    count(*) AS n,
    round(avg(extract(epoch FROM finished_at - started_at))::numeric, 1) AS avg_s,
    round(max(extract(epoch FROM finished_at - started_at))::numeric, 1) AS max_s
FROM network_reconciliation_attempts
WHERE mode = 'apply' AND finished_at > now() - interval '14 days'
GROUP BY 1, 2
ORDER BY 1, 2;
SQL
}

# Records the Gateway guest's observed interface names and upstream resolvers.
# Values are passed as environment variables so no shell quoting reaches the SQL
# or JavaScript layer.
cmd_configure_gateway() {
    local management="${1:?management interface required}"
    local trunk="${2:?trunk interface required}"
    local uplink="${3:?uplink interface required}"
    local resolvers="${4:?comma-separated resolvers required}"
    in_ct "docker compose exec -T \
        -e GATEWAY_MANAGEMENT_INTERFACE=${management} \
        -e GATEWAY_TRUNK_INTERFACE=${trunk} \
        -e GATEWAY_UPLINK_INTERFACE=${uplink} \
        -e GATEWAY_UPSTREAM_RESOLVERS=${resolvers} \
        virtual-lab-backend npm run --silent set-gateway-settings"
}

# Lists every setting. The SQL carries no single quotes on purpose; filter the
# output locally rather than complicating the nested shell quoting.
cmd_settings() {
    in_ct "docker compose exec -T virtual-lab-postgres sh -c '\''psql -Atq -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" -c \"SELECT key, value FROM metadata ORDER BY key\"'\''"
}

# Every group not active, with its recorded error, plus the failed apply
# attempts of the last 14 days — where stuck teardowns record themselves.
cmd_group_errors() {
    in_ct "docker compose exec -T virtual-lab-postgres sh -c '\''psql -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\"'\''" <<'SQL'
\x on
SELECT id, owner_id, profile_id, vlan_tag, state, applied_revision, created_at, updated_at, last_error
FROM network_groups WHERE state <> 'active' ORDER BY id;
\x off
SELECT id, status, phase, checks->0->>'component' AS component, error_code,
       left(error_detail, 120) AS error_detail, started_at,
       round(extract(epoch FROM finished_at - started_at)::numeric, 1) AS secs
FROM network_reconciliation_attempts
WHERE mode = 'apply' AND started_at > now() - interval '14 days'
  AND (status <> 'succeeded' OR checks->0->>'component' = 'access')
ORDER BY id;
SELECT id, error_detail FROM network_reconciliation_attempts
WHERE mode = 'apply' AND status <> 'succeeded' ORDER BY id DESC LIMIT 1;
SQL
}

cmd_groups() {
    in_ct "docker compose exec -T virtual-lab-postgres sh -c '\''psql -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" -c \"SELECT id, owner_id, profile_id, vlan_tag, vnet_name, subnet_cidr, state FROM network_groups ORDER BY id\"'\''"
}

# Authenticated read-only readiness report, minted with a short-lived admin JWT
# inside the backend container so no secret is passed through the shell.
cmd_templates() {
    in_ct "docker compose exec -T virtual-lab-postgres sh -c '\''psql -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" -c \"SELECT id, type, name, proxmox_id, nic_model, visible_to_students, connection_type, connection_config FROM templates ORDER BY id\"'\''"
}

# What V2 takes from production instead of the whole database: templates,
# lab profiles, which templates each profile offers, its allowed web domains,
# and the admins (with their password hash; SSO admins have none). Students
# come back on their first SSO login. Data only, as inserts. Read-only; the
# output holds password hashes, so keep it out of git.
cmd_dump_config() {
    in_ct "docker compose exec -T virtual-lab-postgres sh -c '\''pg_dump -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" --data-only --column-inserts --no-owner -t templates -t lab_profiles -t lab_profile_templates -t allowed_web_domains'\''"
    in_ct "docker compose exec -T virtual-lab-postgres sh -c '\''psql -At -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\"'\''" <<'SQL'
SELECT format('INSERT INTO public.users (vu_id, password, role) VALUES (%L, %L, ''admin'') ON CONFLICT (vu_id) DO UPDATE SET role = ''admin'';', vu_id, password)
FROM users WHERE role = 'admin' ORDER BY vu_id;
SQL
}

# The qm config lines that decide how a template boots elsewhere, for every
# template and every 1xx build image, plus the LVs behind them. Read-only.
cmd_template_configs() {
    on_host bash -s <<'EOF'
for id in $(qm list | awk 'NR>1{print $1}'); do
    cfg=$(qm config "$id") || continue
    if (( id >= 100 && id <= 199 )) || grep -q '^template: 1' <<<"$cfg"; then
        echo "=== $id ==="
        grep -E '^(name|bios|machine|scsihw|(net|scsi|sata|ide|virtio)[0-9]+|boot|ostype|efidisk0|cpu):' <<<"$cfg"
    fi
done
echo "=== lvs ==="
lvs -o lv_name,vg_name,lv_size,lv_attr,pool_lv,origin | grep -E '(base|vm)-(1[0-9]{2}|9[0-9]{3})-'
EOF
}

# Streams a guest's boot disk to stdout as zstd, for stage 0 of the labnet
# proposal. Nothing else may reach stdout. Proxmox keeps template base volumes
# deactivated, so the LV is activated for the read and deactivated again
# afterwards, but only if this command activated it. The data is never written.
cmd_export_disk() {
    local vmid="${1:?vmid required}"
    [[ "$vmid" =~ ^[0-9]+$ ]] || fail "vmid must be numeric: $vmid"
    on_host bash -s -- "$vmid" <<'EOF'
set -euo pipefail
id=$1
command -v zstd >/dev/null || { echo "zstd not installed on host" >&2; exit 1; }
cfg=$(qm config "$id")
# Same rule as backend/src/proxmox/storage.ts: first boot-order entry, then scsi0.
disk=""
for dev in $(sed -n 's/^boot:.*order=\([^, ]*\).*/\1/p' <<<"$cfg" | tr ';' ' ') scsi0; do
    line=$(sed -n "s/^${dev}: //p" <<<"$cfg")
    [[ -n $line && $dev != net* && $line != *media=cdrom* ]] || continue
    disk=${line%%,*}
    break
done
[[ -n $disk ]] || { echo "no boot disk found for $id" >&2; exit 1; }
path=$(pvesm path "$disk")
if [[ ! -e $path ]]; then
    lvchange -ay -K "${path#/dev/}" >&2
    trap 'lvchange -an "${path#/dev/}" >&2' EXIT
fi
echo "exporting $disk ($path, $(blockdev --getsize64 "$path") bytes)" >&2
nice ionice -c3 zstd -T0 -3 -c <"$path"
EOF
}

cmd_instances() {
    in_ct "docker compose exec -T virtual-lab-postgres sh -c '\''psql -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" -c \"SELECT i.id, i.proxmox_id, i.name, i.template_id, t.connection_type, i.network_group_id, i.run_until FROM instances i LEFT JOIN templates t ON t.id = i.template_id ORDER BY i.id\"'\''"
}

# Guacamole and guacd share one container on the Access LXC, so guacd's RDP
# failure reasons land in that container's log. Read-only.
cmd_guacd_logs() {
    on_host "pct exec 200 -- sh -c 'cd ${INSTALL_ROOT}/infra/guacamole && docker compose logs --tail 200 --no-color guacamole'"
}

cmd_readiness() {
    in_ct "docker compose exec -T virtual-lab-backend node -e \"const jwt=require('\''jsonwebtoken'\'');const t=jwt.sign({vu_id:process.env.SMOKE_USER||'\''admin'\'',role:'\''admin'\''},process.env.BACKEND_JWT_SECRET,{expiresIn:'\''2m'\''});fetch('\''http://localhost:3000/network/readiness'\'',{headers:{authorization:'\''Bearer '\''+t}}).then(r=>r.json()).then(b=>{console.log('\''mode='\''+b.mode,'\''ready_for_active='\''+b.ready_for_active);for(const c of b.checks)if(c.status!=='\''pass'\'')console.log(c.status.toUpperCase(),c.key,'\''|'\'',c.detail);}).catch(e=>{console.error(e.message);process.exit(1)})\""
}

cmd_vnets() {
    on_host 'echo "=== VNETS ==="; pvesh get /cluster/sdn/vnets --output-format json; echo; echo "=== ZONES ==="; pvesh get /cluster/sdn/zones --output-format json'
}

cmd_status() {
    in_ct 'docker compose ps --format "{{.Service}} {{.State}} {{.Image}}"'
}

main() {
    (( $# >= 1 )) || { usage >&2; exit 2; }
    local command="$1"
    shift
    # Only configure-gateway and export-disk take arguments; the rest stay arity-checked.
    if [[ "$command" != "configure-gateway" && "$command" != "export-disk" ]] && (( $# > 0 )); then
        fail "$command takes no arguments"
    fi
    case "$command" in
        configure-gateway) cmd_configure_gateway "$@" ;;
        deploy) cmd_deploy ;;
        preflight-tokens) cmd_preflight_tokens ;;
        attempt-status) cmd_attempt_status ;;
        attempt-detail) cmd_attempt_detail ;;
        attempt-timings) cmd_attempt_timings ;;
        settings) cmd_settings ;;
        groups) cmd_groups ;;
        group-errors) cmd_group_errors ;;
        templates) cmd_templates ;;
        dump-config) cmd_dump_config ;;
        template-configs) cmd_template_configs ;;
        export-disk) cmd_export_disk "$@" ;;
        instances) cmd_instances ;;
        guacd-logs) cmd_guacd_logs ;;
        readiness) cmd_readiness ;;
        vnets) cmd_vnets ;;
        status) cmd_status ;;
        --help | -h | help) usage ;;
        *) fail "unknown command: $command" ;;
    esac
}

main "$@"
