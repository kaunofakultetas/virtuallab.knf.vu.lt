// -----------------------------------------------------------
//  [*] labnet — the policy snapshot the lab network runs on
//
//  labnet (the Go daemon in /labnet) takes the whole lab's
//  network policy as one JSON document: every group with its
//  slot, flags and allowlist, every VM with its tap, MAC,
//  address and session ports, and the peerings. This module
//  reads that document from PostgreSQL. The contract is
//  labnet/testdata/snapshot.json, which labnet's own tests
//  parse and test/labnet-snapshot.test.ts rebuilds.
//
//  Addresses are derived, not stored: a VM keeps only its
//  host number (instances.ip_host), so its address, MAC and
//  tap can never disagree with its group.
//
//    tapName / incusName   — per instance id
//    vmIPv4 / vmMAC        — per slot and host number
//    readSnapshot          — one consistent read, with its generation
//    buildSnapshot         — rows to labnet's JSON
//    syncLabnet / requestSync / labnetMetrics — see "Pushing it"
//
//  Used by:
//    - index.ts — sync at boot and every 10 s
//    - controllers/instances.controller.ts — names and
//      addresses; a sync before each new VM starts
//    - network/policy.ts, lab-profiles and templates controllers
//      — requestSync after a policy change
//    - routes/metrics.route.ts — labnetMetrics
// -----------------------------------------------------------

import type { Pool } from "pg";
import { Agent, fetch } from "undici";
import { pool } from "@/utils/db";
import { logger } from "@/utils/logger";
import { labnetSyncErrorsTotal } from "@/utils/metrics";
import type { ConnectionConfig, ConnectionType } from "@/types/templates";

// labnet accepts taps matching ^lnt-[a-z0-9]{1,11}$; an INT id is at most six
// base-36 digits. Incus instance names follow the same scheme.
export const tapName = (id: number) => `lnt-${id.toString(36)}`;
export const incusName = (id: number) => `lab-${id.toString(36)}`;

export const vmIPv4 = (slot: number, host: number) => `10.200.${slot}.${host}`;

// Locally administered unicast (02:...), unique while the address is held,
// and never labnet's gateway MAC 02:00:0a:c8:ff:01 (slot 255 is reserved).
const hex2 = (n: number) => n.toString(16).padStart(2, "0");
export const vmMAC = (slot: number, host: number) => `02:00:0a:c8:${hex2(slot)}:${hex2(host)}`;

export type GroupRow = {
    id: number;
    slot: number;
    allow_same_group: boolean;
    allow_spoofing: boolean;
    allowed_domains: { domain: string; include_subdomains: boolean }[];
};

export type VMRow = {
    id: number;
    group_id: number;
    ip_host: number;
    connection_type: ConnectionType | null;
    connection_config: ConnectionConfig | null;
};

export type PeeringRow = { group_a_id: number; group_b_id: number };

export type Snapshot = {
    version: 1;
    generation: number;
    groups: {
        id: number;
        slot: number;
        allow_same_group: boolean;
        allow_spoofing: boolean;
        allowed_domains: { domain: string; include_subdomains: boolean }[];
        vms: { id: number; tap: string; mac: string; ipv4: string; session_ports: number[] }[];
    }[];
    peerings: PeeringRow[];
};

// Where a web template's UI listens: https on 443 unless configured.
// The :8888 proxy (proxy-auth) and labnet's session port both use this.
export function webTarget(connectionConfig: ConnectionConfig | null | undefined): { port: number; protocol: "http" | "https" } {
    const config = (connectionConfig ?? {}) as Record<string, unknown>;
    const protocol = config.protocol === "http" ? "http" : "https";
    const port = typeof config.port === "number" ? config.port : protocol === "http" ? 80 : 443;
    return { port, protocol };
}

// The TCP ports Access may open a session on: the configured SSH or web port.
// A screen ("console") is the VM's own display through Incus and needs no
// network path at all. A template with no connection type is refused rather
// than defaulted, so a VM never gets a port it does not use.
export function sessionPortsForTemplate(
    connectionType: ConnectionType | null | undefined,
    connectionConfig: ConnectionConfig | null | undefined,
): number[] {
    const config = (connectionConfig ?? {}) as Record<string, unknown>;
    const configured = typeof config.port === "number" ? config.port : undefined;
    const port = (p: number) => {
        if (!Number.isInteger(p) || p < 1 || p > 65535) {
            throw new Error(`Session port must be 1-65535, received ${p}`);
        }
        return p;
    };
    switch (connectionType) {
        case "console":
            return [];
        case "ssh":
            return [port(configured ?? 22)];
        case "web":
            return [port(webTarget(connectionConfig).port)];
        default:
            throw new Error(`Unsupported connection type: ${String(connectionType)}`);
    }
}

// Every group: a group exists while it has VMs, and always has a slot.
const GROUPS_SQL = `
    SELECT network_group.id, network_group.slot,
           profile.allow_same_group, profile.allow_spoofing,
           COALESCE(
               json_agg(json_build_object('domain', domain.domain,
                                          'include_subdomains', domain.include_subdomains)
                        ORDER BY domain.domain)
                   FILTER (WHERE domain.domain IS NOT NULL),
               '[]'::json) AS allowed_domains
    FROM network_groups network_group
    JOIN lab_profiles profile ON profile.id = network_group.profile_id
    LEFT JOIN allowed_web_domains domain ON domain.profile_id = profile.id
    GROUP BY network_group.id, profile.id
    ORDER BY network_group.id`;

// Every VM, including one still being built: labnet must know its tap
// before it boots.
const VMS_SQL = `
    SELECT instance.id, instance.network_group_id AS group_id, instance.ip_host,
           template.connection_type::text AS connection_type, template.connection_config
    FROM instances instance
    LEFT JOIN templates template ON template.id = instance.template_id
    ORDER BY instance.id`;

const PEERINGS_SQL = `
    SELECT group_a_id, group_b_id FROM group_peerings ORDER BY group_a_id, group_b_id`;

// One consistent read of everything labnet needs, and the generation for it.
// REPEATABLE READ makes the three reads one snapshot; it cannot be READ ONLY
// because nextval writes.
export async function readSnapshot(db: Pool): Promise<Snapshot> {
    const client = await db.connect();
    try {
        await client.query("BEGIN ISOLATION LEVEL REPEATABLE READ");
        const gen = await client.query<{ g: string }>("SELECT nextval('labnet_generation') AS g");
        const groups = (await client.query<GroupRow>(GROUPS_SQL)).rows;
        const vms = (await client.query<VMRow>(VMS_SQL)).rows;
        const peerings = (await client.query<PeeringRow>(PEERINGS_SQL)).rows;
        await client.query("COMMIT");
        return buildSnapshot(Number(gen.rows[0].g), groups, vms, peerings);
    } catch (err) {
        await client.query("ROLLBACK").catch(() => {});
        throw err;
    } finally {
        client.release();
    }
}

// Rows to labnet's document. Every field is mapped by name: labnet rejects
// unknown fields, so nothing from a row is passed through. VMs of groups not
// in the list, and peerings naming such groups, are dropped here, because
// labnet refuses a peering with an unknown group.
export function buildSnapshot(
    generation: number,
    groups: GroupRow[],
    vms: VMRow[],
    peerings: PeeringRow[],
): Snapshot {
    const byId = new Map(groups.map((g) => [g.id, {
        id: g.id,
        slot: g.slot,
        allow_same_group: g.allow_same_group,
        allow_spoofing: g.allow_spoofing,
        allowed_domains: g.allowed_domains.map((d) => ({ domain: d.domain, include_subdomains: d.include_subdomains })),
        vms: [] as Snapshot["groups"][number]["vms"],
    }]));
    for (const vm of vms) {
        const group = byId.get(vm.group_id);
        if (!group) continue;
        let ports: number[] = [];
        try {
            // No template (a VM installed from an ISO): the console only.
            if (vm.connection_type != null) ports = sessionPortsForTemplate(vm.connection_type, vm.connection_config);
        } catch (err) {
            // One broken template costs its VMs their session, not the whole
            // lab its policy.
            logger.error({ err, instance: vm.id }, "labnet: no session ports for instance");
        }
        group.vms.push({
            id: vm.id,
            tap: tapName(vm.id),
            mac: vmMAC(group.slot, vm.ip_host),
            ipv4: vmIPv4(group.slot, vm.ip_host),
            session_ports: ports,
        });
    }
    return {
        version: 1,
        generation,
        groups: [...byId.values()],
        peerings: peerings
            .filter((p) => byId.has(p.group_a_id) && byId.has(p.group_b_id))
            .map((p) => ({ group_a_id: p.group_a_id, group_b_id: p.group_b_id })),
    };
}


// -----------------------------------------------------------
//  Pushing it
//
//  labnet listens on a Unix socket (LABNET_SOCKET). It never
//  fetches; the backend pushes the full snapshot whenever the
//  live one differs from the database. Comparing against
//  labnet's own GET /policy keeps no state here and catches
//  everything: a labnet restart with an older file, a database
//  restore, an edit made outside the app.
//
//    syncLabnet    — serialised compare-and-push; throws on failure
//    requestSync   — fire-and-forget, for after a policy change
//    labnetMetrics — labnet's /metrics text, "" when unavailable
// -----------------------------------------------------------

export type LabnetTarget = { socket: string; db: Pool };

const configured: LabnetTarget | undefined = process.env.LABNET_SOCKET
    ? { socket: process.env.LABNET_SOCKET, db: pool }
    : undefined;

const agents = new Map<string, Agent>();

async function call(
    target: LabnetTarget,
    method: string,
    path: string,
    body?: string,
    timeoutMs = 5000,
): Promise<{ status: number; text: string }> {
    let dispatcher = agents.get(target.socket);
    if (!dispatcher) {
        dispatcher = new Agent({ connect: { socketPath: target.socket } });
        agents.set(target.socket, dispatcher);
    }
    const res = await fetch(`http://labnet${path}`, {
        method,
        body,
        headers: body ? { "Content-Type": "application/json" } : undefined,
        dispatcher,
        signal: AbortSignal.timeout(timeoutMs),
    });
    return { status: res.status, text: await res.text() };
}

// One compare-and-push. "unchanged" when labnet already runs this policy.
async function syncOnce(target: LabnetTarget): Promise<"unchanged" | "pushed"> {
    const live = await call(target, "GET", "/policy");
    if (live.status !== 200 && live.status !== 404) {
        throw new Error(`labnet GET /policy: ${live.status} ${live.text}`);
    }
    const current: Snapshot | undefined = live.status === 200 ? JSON.parse(live.text) : undefined;
    const next = await readSnapshot(target.db);
    const content = (s: Pick<Snapshot, "groups" | "peerings">) => JSON.stringify([s.groups, s.peerings]);
    if (current && content(current) === content(next)) {
        return "unchanged";
    }
    // After a database restore the sequence is behind what labnet saved, and
    // labnet refuses an older generation (409). Move the sequence past it.
    if (current && current.generation >= next.generation) {
        next.generation = current.generation + 1;
        await target.db.query("SELECT setval('labnet_generation', $1)", [next.generation]);
    }
    const put = await call(target, "PUT", "/policy", JSON.stringify(next));
    if (put.status !== 200) {
        throw new Error(`labnet refused the policy: ${put.status} ${put.text.trim()}`);
    }
    logger.info({ generation: next.generation, revision: JSON.parse(put.text).revision }, "labnet policy pushed");
    return "pushed";
}

// Syncs run one at a time, so a newer snapshot is never pushed before an
// older one (labnet would answer 409 and the next tick would fix it anyway).
let chain: Promise<unknown> = Promise.resolve();

export function syncLabnet(target: LabnetTarget | undefined = configured): Promise<"unchanged" | "pushed" | "disabled"> {
    if (!target) return Promise.resolve("disabled");
    const run = chain.then(() => syncOnce(target));
    chain = run.catch(() => {});
    return run;
}

// After a policy change: push now rather than at the next tick. Failures are
// logged and counted; the tick retries.
export function requestSync(target: LabnetTarget | undefined = configured): void {
    syncLabnet(target).catch((err) => {
        labnetSyncErrorsTotal.inc();
        logger.warn({ err }, "labnet sync failed");
    });
}

// A port's recent decisions and the flows its VM started (labnet's
// GET /ports/{tap}/log), as labnet sends them; null for a tap labnet does
// not have. Throws LabnetUnavailableError when labnet cannot answer.
export class LabnetUnavailableError extends Error {}

export async function portLog(tap: string, target: LabnetTarget | undefined = configured): Promise<unknown> {
    if (!target) throw new LabnetUnavailableError("labnet is not configured (LABNET_SOCKET)");
    let res;
    try {
        res = await call(target, "GET", `/ports/${encodeURIComponent(tap)}/log`, undefined, 3000);
    } catch (err) {
        throw new LabnetUnavailableError(`labnet unreachable: ${(err as Error).message}`);
    }
    if (res.status === 404) return null;
    if (res.status !== 200) throw new LabnetUnavailableError(`labnet answered ${res.status}`);
    return JSON.parse(res.text);
}

// labnet's own Prometheus text, appended to the backend's /metrics (labnet
// cannot be scraped on its Unix socket). Never fails the scrape.
export async function labnetMetrics(target: LabnetTarget | undefined = configured): Promise<string> {
    if (!target) return "";
    try {
        const res = await call(target, "GET", "/metrics", undefined, 2000);
        return res.status === 200 ? res.text : "";
    } catch (err) {
        logger.debug({ err }, "labnet metrics unavailable");
        return "";
    }
}

export const labnetEnabled = configured !== undefined;
