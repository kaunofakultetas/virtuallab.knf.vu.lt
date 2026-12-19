// -----------------------------------------------------------
//  [*] Utils — the metrics poll loop
//
//  Refreshes every gauge in metrics.ts that mirrors external
//  state: Postgres row counts, the lab VMs in Incus, and
//  Guacamole sessions. The three sources run in parallel and
//  fail independently — one dead source logs a warning and
//  leaves its gauges stale (visible through the per-source
//  last-success timestamp) while the others keep updating.
//
//  Used by:
//    - index.ts — schedules pollMetrics() on an interval
//      via toad-scheduler
// -----------------------------------------------------------

import { incus } from "@/incus";
import { guacamole } from "@/guacamole";
import { pool } from "@/utils/db";
import { logger } from "@/utils/logger";
import {
    guacamoleActiveSessions,
    guacamoleConnectionsTotal,
    guacamoleUsersTotal,
    metricsPollDurationSeconds,
    metricsPollLastSuccessTimestamp,
    incusUp,
    incusVmCpuSecondsTotal,
    incusVmDiskBytes,
    incusVmMemBytes,
    incusVmsTotal,
    vlabInstancesTotal,
    vlabTemplatesTotal,
    vlabUsersTotal,
} from "@/utils/metrics";








// -----------------------------------------------------------
// recordSource
// -----------------------------------------------------------
//
// Wraps one source's poll in its own timer and last-success
// stamp, and swallows its failure — a broken Incus API
// must not stop the Postgres gauges from refreshing.
//
// Used by:
//   - pollMetrics (below) — once per source
// -----------------------------------------------------------

const recordSource = async (source: string, fn: () => Promise<void>) => {
    const stopTimer = metricsPollDurationSeconds.startTimer({ source });
    try {
        await fn();
        metricsPollLastSuccessTimestamp.set(
            { source },
            Math.floor(Date.now() / 1000),
        );
    } catch (err) {
        logger.warn({ err, source }, "metrics poll source failed");
    } finally {
        stopTimer();
    }
};








// -----------------------------------------------------------
// pollPostgres
// -----------------------------------------------------------
//
// Row counts grouped by role/status/type. Gauges are reset
// before re-set so a group that dropped to zero disappears
// instead of freezing at its last value.
//
// Used by:
//   - pollMetrics (below)
// -----------------------------------------------------------

const pollPostgres = async () => {
    const [users, instances, templates] = await Promise.all([
        pool.query<{ role: string; count: string }>(
            `SELECT role::text AS role, COUNT(*) AS count FROM users GROUP BY role`,
        ),
        pool.query<{ status: string; count: string }>(
            `SELECT status::text AS status, COUNT(*) AS count FROM instances GROUP BY status`,
        ),
        pool.query<{ type: string; count: string }>(
            `SELECT type::text AS type, COUNT(*) AS count FROM templates GROUP BY type`,
        ),
    ]);

    vlabUsersTotal.reset();
    for (const row of users.rows) {
        vlabUsersTotal.set({ role: row.role }, Number(row.count));
    }

    vlabInstancesTotal.reset();
    for (const row of instances.rows) {
        vlabInstancesTotal.set({ status: row.status }, Number(row.count));
    }

    vlabTemplatesTotal.reset();
    for (const row of templates.rows) {
        vlabTemplatesTotal.set({ type: row.type }, Number(row.count));
    }
};


// -----------------------------------------------------------
// pollIncus
// -----------------------------------------------------------
//
// Per-VM gauges from one GET /1.0/instances?recursion=2.
// Reset-then-set, so deleted VMs vanish from the export.
// Without incus-agent in the guest, Incus reports CPU and
// memory as 0 (checked on 6.0.4), so zeros are left out
// rather than exported as a VM doing nothing; disk usage
// comes from the pool and is always real.
//
// Used by:
//   - pollMetrics (below)
// -----------------------------------------------------------

const pollIncus = async () => {
    let vms;
    try {
        vms = await incus().listInstances();
    } catch (err) {
        incusUp.set(0);
        throw err;
    }
    incusUp.set(1);

    incusVmCpuSecondsTotal.reset();
    incusVmMemBytes.reset();
    incusVmDiskBytes.reset();
    incusVmsTotal.reset();
    const statusCounts: Record<string, number> = {};
    for (const vm of vms) {
        statusCounts[vm.status] = (statusCounts[vm.status] ?? 0) + 1;
        const state = vm.state;
        if (!state) continue;
        if (typeof state.cpu?.usage === "number" && state.cpu.usage > 0) {
            incusVmCpuSecondsTotal.set({ vm: vm.name }, state.cpu.usage / 1e9);
        }
        if (typeof state.memory?.usage === "number" && state.memory.usage > 0) {
            incusVmMemBytes.set({ vm: vm.name, kind: "used" }, state.memory.usage);
        }
        if (typeof state.memory?.total === "number" && state.memory.total > 0) {
            incusVmMemBytes.set({ vm: vm.name, kind: "total" }, state.memory.total);
        }
        if (typeof state.disk?.root?.usage === "number") {
            incusVmDiskBytes.set({ vm: vm.name }, state.disk.root.usage);
        }
    }
    for (const [status, count] of Object.entries(statusCounts)) {
        incusVmsTotal.set({ status }, count);
    }
};








// -----------------------------------------------------------
// pollGuacamole
// -----------------------------------------------------------
//
// User/connection totals and the live session sum. Uses the
// cached connection list with forceRefresh, so the poll is
// what keeps that cache warm for the rest of the app.
//
// Used by:
//   - pollMetrics (below)
// -----------------------------------------------------------

const pollGuacamole = async () => {
    const [users, connections] = await Promise.all([
        guacamole.getUsers(),
        guacamole.getConnectionCache(true),
    ]);

    guacamoleUsersTotal.set(Object.keys(users).length);
    const connList = Object.values(connections);
    guacamoleConnectionsTotal.set(connList.length);
    guacamoleActiveSessions.set(
        connList.reduce((sum, c) => sum + (c.activeConnections ?? 0), 0),
    );
};








// -----------------------------------------------------------
// pollMetrics
// -----------------------------------------------------------
//
// One tick of the loop: all three sources in parallel, each
// isolated by recordSource. Never rejects.
//
// Used by:
//   - index.ts — the scheduled poll job
// -----------------------------------------------------------

export const pollMetrics = async () => {
    await Promise.all([
        recordSource("postgres", pollPostgres),
        recordSource("incus", pollIncus),
        recordSource("guacamole", pollGuacamole),
    ]);
};
