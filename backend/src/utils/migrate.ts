// -----------------------------------------------------------
//  [*] Utils — numbered SQL migrations
//
//  Applies backend/migrations/NNN_*.sql in order, each in its
//  own transaction, and records it in schema_migrations, so
//  every file runs exactly once. A file never changes after
//  it is merged; a change is a new file.
//
//  001_initial.sql is the old schema.sql, which was idempotent
//  and ran on every boot: a database from before migrations
//  simply runs it once more and records it.
//
//  ponytail: no advisory lock, there is one backend process;
//  take pg_advisory_lock here if a second migrator appears.
//
//  Used by:
//    - index.ts — on boot, before anything touches the DB
// -----------------------------------------------------------

import fs from "fs";
import path from "path";
import type { Pool } from "pg";
import { logger } from "@/utils/logger";

const DEFAULT_DIR = path.join(__dirname, "..", "..", "migrations");

export async function migrate(pool: Pool, dir = DEFAULT_DIR): Promise<number[]> {
    const files = fs.readdirSync(dir).filter((f) => /^\d{3}_.+\.sql$/.test(f)).sort();
    const versions = files.map((f) => Number(f.slice(0, 3)));
    if (new Set(versions).size !== versions.length) {
        throw new Error(`migrations: duplicate version number in ${dir}`);
    }

    await pool.query(`CREATE TABLE IF NOT EXISTS schema_migrations (
        version INT PRIMARY KEY,
        name TEXT NOT NULL,
        applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`);
    const done = new Set(
        (await pool.query<{ version: number }>("SELECT version FROM schema_migrations")).rows.map((r) => r.version),
    );

    const applied: number[] = [];
    for (const [i, file] of files.entries()) {
        if (done.has(versions[i])) continue;
        const sql = fs.readFileSync(path.join(dir, file), "utf-8");
        const client = await pool.connect();
        try {
            await client.query("BEGIN");
            await client.query(sql);
            await client.query("INSERT INTO schema_migrations (version, name) VALUES ($1, $2)", [versions[i], file]);
            await client.query("COMMIT");
        } catch (err) {
            await client.query("ROLLBACK");
            throw new Error(`migration ${file} failed: ${(err as Error).message}`);
        } finally {
            client.release();
        }
        logger.info({ migration: file }, "migration applied");
        applied.push(versions[i]);
    }
    return applied;
}
