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

// A database from before stage 3b: V1 groups, Proxmox instances, the
// production template VMIDs and V1 settings, then everything up to 003.
test("migration 003 takes a V1 database to Incus", { skip: noDatabase }, async () => {
    const db = await freshDatabase();
    const q = (sql: string, args: unknown[] = []) => db.pool.query(sql, args);
    const v1 = fs.mkdtempSync(path.join(os.tmpdir(), "mig-v1-"));
    try {
        for (const f of ["001_initial.sql", "002_labnet.sql"]) fs.copyFileSync(path.join(dir, f), path.join(v1, f));
        await migrate(db.pool, v1);
        await q("INSERT INTO users (vu_id, role) VALUES ('s1', 'student')");
        const profile = (await q("SELECT id FROM lab_profiles WHERE is_default")).rows[0].id;
        await q(`INSERT INTO network_groups (owner_id, profile_id, state, vlan_tag, vnet_name, subnet_cidr)
                 VALUES ('s1', $1, 'active', 2005, 'lab2005', '10.200.5.0/24')`, [profile]);
        await q(`INSERT INTO templates (type, name, proxmox_id) VALUES ('student_vm', 'kali', '9000'), ('student_vm', 'other', '1234')`);
        await q(`INSERT INTO instances (owner_id, template_id, proxmox_id, network_group_id, ip_host)
                 SELECT 's1', min(id), '10001', (SELECT id FROM network_groups), 2 FROM templates`);
        await q(`INSERT INTO metadata (key, value) VALUES ('settings.network.mode', '"active"')`);

        assert.deepEqual(await migrate(db.pool), all.filter((v) => v > 2));

        assert.equal((await q("SELECT count(*)::int AS n FROM instances")).rows[0].n, 0);
        assert.equal((await q("SELECT count(*)::int AS n FROM network_groups")).rows[0].n, 0);
        const templates = (await q("SELECT name, image, cpu, memory_mib FROM templates ORDER BY name")).rows;
        assert.deepEqual(templates, [
            { name: "kali", image: "attacker-kali-template", cpu: 2, memory_mib: 4096 },
            { name: "other", image: "1234", cpu: 2, memory_mib: 4096 },
        ]);
        await q(`INSERT INTO templates (type, name, image) VALUES ('student_vm', 'kali again', 'attacker-kali-template')`);
        assert.equal((await q("SELECT to_regclass('network_reconciliation_attempts') AS t")).rows[0].t, null);
        assert.equal((await q("SELECT count(*)::int AS n FROM metadata WHERE key LIKE 'settings.network.%'")).rows[0].n, 0);
        const slot = (await q(`SELECT is_generated, is_nullable FROM information_schema.columns
                                WHERE table_name = 'network_groups' AND column_name = 'slot'`)).rows[0];
        assert.deepEqual(slot, { is_generated: "NEVER", is_nullable: "NO" });
    } finally {
        fs.rmSync(v1, { recursive: true });
        await db.drop();
    }
});

// Up to 003, a Guacamole (RDP) template with credentials and a user with a
// Guacamole password; then 004.
test("migration 004 makes RDP templates screens and forgets Guacamole", { skip: noDatabase }, async () => {
    const db = await freshDatabase();
    const q = (sql: string, args: unknown[] = []) => db.pool.query(sql, args);
    const v3 = fs.mkdtempSync(path.join(os.tmpdir(), "mig-v3-"));
    try {
        for (const f of ["001_initial.sql", "002_labnet.sql", "003_incus.sql"]) fs.copyFileSync(path.join(dir, f), path.join(v3, f));
        await migrate(db.pool, v3);
        await q("INSERT INTO users (vu_id, role, guac_password) VALUES ('s1', 'student', 'g')");
        await q(`INSERT INTO templates (type, name, image, connection_type, connection_config) VALUES
                 ('student_vm', 'win', 'w', 'guacamole', '{"username":"creatorId","password":"userId"}'),
                 ('student_vm', 'win10', 'win10-vulnbox-template', 'guacamole', '{"username":"knf","password":"knf"}'),
                 ('student_vm', 'kali', 'k', 'ssh', '{"port":22}')`);
        await q(`INSERT INTO metadata (key, value) VALUES ('settings.guacamole.requestTimeoutMs', '10000')`);

        assert.deepEqual(await migrate(db.pool), all.filter((v) => v > 3));

        const templates = (await q("SELECT name, connection_type, connection_config FROM templates ORDER BY name")).rows;
        assert.deepEqual(templates, [
            { name: "kali", connection_type: "ssh", connection_config: { port: 22 } },
            { name: "win", connection_type: "console", connection_config: {} },
            // 006: Windows ignores cloud-init, so its fixed login is what students need.
            { name: "win10", connection_type: "console", connection_config: { username: "knf", password: "knf" } },
        ]);
        await q(`INSERT INTO templates (type, name, image) VALUES ('student_vm', 'plain', 'p')`);
        assert.equal((await q("SELECT connection_type FROM templates WHERE name = 'plain'")).rows[0].connection_type, "console");
        const guac = await q(`SELECT 1 FROM information_schema.columns WHERE table_name = 'users' AND column_name = 'guac_password'`);
        assert.equal(guac.rowCount, 0);
        assert.equal((await q("SELECT count(*)::int AS n FROM metadata WHERE key LIKE 'settings.guacamole.%'")).rows[0].n, 0);
    } finally {
        fs.rmSync(v3, { recursive: true });
        await db.drop();
    }
});

test("the schema keeps every VM on a network", { skip: noDatabase }, async () => {
    const db = await freshDatabase();
    const q = (sql: string, args: unknown[] = []) => db.pool.query(sql, args);
    try {
        await migrate(db.pool);
        await q("INSERT INTO users (vu_id, role) VALUES ('s1', 'student'), ('s2', 'student')");
        const profile = (await q("SELECT id FROM lab_profiles WHERE is_default")).rows[0].id;
        const group = (owner: string, slot: number) =>
            q(`INSERT INTO network_groups (owner_id, profile_id, slot) VALUES ($1, $2, $3) RETURNING id`, [owner, profile, slot]);
        const g = (await group("s1", 0)).rows[0].id;
        await assert.rejects(group("s2", 255), /network_groups_slot_range/);
        await assert.rejects(group("s2", 0), /network_groups_slot_key/);
        const vm = (ipHost: number | null) =>
            q(`INSERT INTO instances (owner_id, network_group_id, ip_host, vm_password) VALUES ('s1', $1, $2, 'pw') RETURNING id`, [g, ipHost]);
        await vm(2);
        for (const bad of [1, 255]) await assert.rejects(vm(bad), /instances_ip_host_range/);
        await assert.rejects(vm(2), /instances_group_ip_host_key/);
        await assert.rejects(vm(null), /null value in column "ip_host"/);
        await assert.rejects(q("DELETE FROM network_groups WHERE id = $1", [g]), /instances_network_group_id_fkey/);

        // An empty group goes with its owner.
        await group("s2", 1);
        await q("DELETE FROM users WHERE vu_id = 's2'");
        assert.equal((await q("SELECT count(*)::int AS n FROM network_groups")).rows[0].n, 1);
    } finally {
        await db.drop();
    }
});
