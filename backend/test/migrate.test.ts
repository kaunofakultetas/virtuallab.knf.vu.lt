// -----------------------------------------------------------
//  [*] Tests — numbered migrations
//
//  A fresh database, and one from before migrations (the old
//  schema.sql applied raw), both end up with every migration
//  recorded; a second run applies nothing.
//
//  Covers src/utils/migrate.ts. Needs TEST_DATABASE_URL.
// -----------------------------------------------------------

import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { migrate } from "../src/utils/migrate";
import { freshDatabase, noDatabase } from "./pg-helper";

const dir = path.join(__dirname, "..", "migrations");
const all = fs.readdirSync(dir).filter((f) => /^\d{3}_.+\.sql$/.test(f)).map((f) => Number(f.slice(0, 3)));

test("a fresh database gets every migration, once", { skip: noDatabase }, async () => {
    const db = await freshDatabase();
    try {
        assert.deepEqual(await migrate(db.pool), all);
        assert.deepEqual(await migrate(db.pool), []);
        const rows = await db.pool.query("SELECT version FROM schema_migrations ORDER BY version");
        assert.deepEqual(rows.rows.map((r) => r.version), all);
    } finally {
        await db.drop();
    }
});

test("a database from before migrations is adopted", { skip: noDatabase }, async () => {
    const db = await freshDatabase();
    try {
        // What every boot and deploy did before: the idempotent schema, raw.
        await db.pool.query(fs.readFileSync(path.join(dir, "001_initial.sql"), "utf-8"));
        await db.pool.query("INSERT INTO users (vu_id, role) VALUES ('kept', 'admin')");
        assert.deepEqual(await migrate(db.pool), all);
        const kept = await db.pool.query("SELECT 1 FROM users WHERE vu_id = 'kept'");
        assert.equal(kept.rowCount, 1);
    } finally {
        await db.drop();
    }
});

test("a failing migration leaves nothing behind", { skip: noDatabase }, async () => {
    const db = await freshDatabase();
    const bad = fs.mkdtempSync(path.join(os.tmpdir(), "mig-"));
    try {
        fs.writeFileSync(path.join(bad, "001_ok.sql"), "CREATE TABLE a (x INT);");
        fs.writeFileSync(path.join(bad, "002_bad.sql"), "CREATE TABLE b (x INT); SELECT nope;");
        await assert.rejects(migrate(db.pool, bad), /002_bad.sql/);
        const b = await db.pool.query("SELECT to_regclass('b') AS t");
        assert.equal(b.rows[0].t, null);
        const rows = await db.pool.query("SELECT version FROM schema_migrations");
        assert.deepEqual(rows.rows.map((r) => r.version), [1]);
    } finally {
        fs.rmSync(bad, { recursive: true });
        await db.drop();
    }
});

test("labnet constraints: slots, host numbers, allocation", { skip: noDatabase }, async () => {
    const db = await freshDatabase();
    const q = (sql: string, args: unknown[] = []) => db.pool.query(sql, args);
    try {
        await migrate(db.pool);
        await q("INSERT INTO users (vu_id, role) VALUES ('s1', 'student'), ('s2', 'student'), ('s3', 'student')");
        await q("INSERT INTO lab_profiles (name) VALUES ('p')");
        const group = async (owner: string, vlan: number) => (await q(
            `INSERT INTO network_groups (owner_id, profile_id, state, vlan_tag, vnet_name, subnet_cidr)
             VALUES ($1, (SELECT id FROM lab_profiles WHERE name = 'p'), 'creating', $2::int, 'lab' || $2::text, $3::cidr)
             RETURNING id, slot`, [owner, vlan, `10.200.${vlan - 2000}.0/24`])).rows[0];

        const g = await group("s1", 2005);
        assert.equal(g.slot, 5);
        await assert.rejects(group("s2", 2255), /network_groups_slot_range/);

        // The allocation subquery from instances.controller.ts.
        const alloc = async (groupId: number | null) => (await q(
            `INSERT INTO instances (owner_id, proxmox_id, name, network_group_id, ip_host)
             VALUES ('s1', '0', 'vm', $1::int,
                (SELECT min(h) FROM generate_series(2, 254) h
                  WHERE $1::int IS NOT NULL
                    AND NOT EXISTS (SELECT 1 FROM instances WHERE network_group_id = $1 AND ip_host = h)))
             RETURNING id, ip_host`, [groupId])).rows[0];
        const a = await alloc(g.id), b = await alloc(g.id), c = await alloc(g.id);
        assert.deepEqual([a.ip_host, b.ip_host, c.ip_host], [2, 3, 4]);
        await q("DELETE FROM instances WHERE id = $1", [b.id]);
        assert.equal((await alloc(g.id)).ip_host, 3, "the lowest gap is reused");
        assert.equal((await alloc(null)).ip_host, null, "no group, no address");

        await assert.rejects(q("UPDATE instances SET ip_host = 1 WHERE id = $1", [a.id]), /instances_ip_host_range/);
        await assert.rejects(q("UPDATE instances SET ip_host = 255 WHERE id = $1", [a.id]), /instances_ip_host_range/);
        await assert.rejects(q("UPDATE instances SET ip_host = 4 WHERE id = $1", [a.id]), /instances_group_ip_host_key/);
    } finally {
        await db.drop();
    }
});
