// -----------------------------------------------------------
//  [*] Idle stop — free the RAM of VMs nobody is using
//
//  Once a minute: a running VM that nobody has used for
//  settings.instances.idleStopMinutes (0 turns it off) is
//  stopped, and the reason is kept on its row for its owner.
//  Stopped, not deleted: the disk stays and Connect starts it
//  again.
//
//  "Used" means a session is open:
//    - a screen or serial console (sessions.ts), or
//    - an SSH terminal or web UI, both of which reach the VM
//      through labnet's Access port: labnet counts the frames
//      Access sends each VM, and a moving count is activity.
//      The ssh-bridge's 15 s keepalive keeps an open terminal
//      moving; a web page counts while it makes requests.
//
//  The last activity is kept in memory: a backend restart
//  gives every running VM a fresh window, which errs towards
//  running. When labnet's counters cannot be read, nothing is
//  stopped.
//
//  Used by:
//    - index.ts — every minute
// -----------------------------------------------------------

import { Instances } from "@/controllers/instances.controller";
import { labnetEnabled, labnetMetrics, tapName } from "@/labnet";
import { instancesWithSessions } from "@/sessions";
import { pool } from "@/utils/db";
import { logger } from "@/utils/logger";
import { metadata } from "@/utils/metadata";

// Instance id → its Access frame count and when that last moved.
const seen = new Map<number, { frames: number; at: number }>();

// labnet_access_frames_total{port="lnt-…"} N, by tap.
export function accessFrames(text: string): Map<string, number> {
    const out = new Map<string, number>();
    for (const m of text.matchAll(/^labnet_access_frames_total\{port="([^"]+)"\} (\d+)$/gm)) {
        out.set(m[1], Number(m[2]));
    }
    return out;
}

// The ids it stopped.
export async function stopIdleInstances(now = Date.now(), readMetrics = labnetMetrics): Promise<number[]> {
    if (!labnetEnabled) return [];
    const minutes = (await metadata.get<number>("settings.instances.idleStopMinutes")) ?? 60;
    const text = await readMetrics();
    if (!text) return [];
    const frames = accessFrames(text);
    const consoles = instancesWithSessions();
    const running = (await pool.query<{ id: number }>(
        `SELECT id FROM instances WHERE status = 'running' AND provisioning_started_at IS NULL`,
    )).rows.map((r) => r.id);

    const idle: number[] = [];
    for (const id of running) {
        const count = frames.get(tapName(id)) ?? 0;
        const last = seen.get(id);
        if (!last || last.frames !== count || consoles.has(id)) {
            seen.set(id, { frames: count, at: now });
        } else if (minutes > 0 && now - last.at >= minutes * 60_000) {
            idle.push(id);
        }
    }
    for (const id of seen.keys()) if (!running.includes(id)) seen.delete(id);

    const stopped: number[] = [];
    for (const id of idle) {
        try {
            await Instances.power(id, "stop");
            await pool.query(`UPDATE instances SET stopped_reason = $2 WHERE id = $1`, [
                id, `Stopped after ${minutes} min idle`,
            ]);
            seen.delete(id);
            stopped.push(id);
        } catch (err) {
            logger.error({ err, instanceId: id }, "Could not stop an idle VM");
        }
    }
    return stopped;
}
