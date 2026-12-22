// -----------------------------------------------------------
//  [*] Tests — the instance lifecycle on Incus
//
//  createInstance, deleteInstance, syncStatuses, the expiry
//  sweep and the idle stop (src/idle.ts) against a real database, a fake labnet on a
//  Unix socket and a fake Incus: the order of the steps, the
//  cleanup of every failure, and the per-owner locking that
//  keeps quotas, slots and host numbers right under
//  concurrency.
//
//  Covers src/controllers/instances.controller.ts. Needs
//  TEST_DATABASE_URL.
// -----------------------------------------------------------

import assert from "node:assert/strict";
import fs from "node:fs";
import { createServer, Server } from "node:http";
import os from "node:os";
import path from "node:path";
import test, { after, before, beforeEach } from "node:test";
import type pg from "pg";
import { freshDatabase, noDatabase } from "./pg-helper";

// --- a fake Incus ---------------------------------------------------------------

type Call = {
    op: string; name: string; config?: Record<string, string>; tap?: string; mac?: string;
    isos?: string[]; diskGiB?: number; alias?: string; properties?: Record<string, string>;
};

const vms = new Map<string, { status: string; config?: Record<string, string> }>();
const published: string[] = [];
const calls: Call[] = [];
const fail: { create?: boolean; start?: boolean; delete?: boolean; publish?: boolean } = {};
let createGate: Promise<void> | null = null;

const fakeIncus = {
    async listImages() {
        return [
            { fingerprint: "f", aliases: [{ name: "t-img", description: "" }], properties: { firmware: "legacy-bios" }, size: 1, created_at: "" },
            ...published.map((name) => ({ fingerprint: name, aliases: [{ name, description: "" }], properties: {}, size: 1, created_at: "" })),
        ];
    },
    async listIsos() {
        return [{ name: "debian-13" }, { name: "virtio-win" }];
    },
    async createEmptyVm(vm: { name: string; tap: string; mac: string; config: Record<string, string>; diskGiB: number; isos: string[] }) {
        calls.push({ op: "create-empty", name: vm.name, config: vm.config, tap: vm.tap, mac: vm.mac, isos: vm.isos, diskGiB: vm.diskGiB });
        vms.set(vm.name, { status: "Stopped", config: vm.config });
    },
    async instanceConfig(name: string) {
        return vms.get(name)?.config ?? {};
    },
    async publishImage(name: string, alias: string, properties: Record<string, string>) {
        calls.push({ op: "publish", name, alias, properties });
        if (fail.publish) throw new Error("publish failed");
        published.push(alias);
    },
    async createVm(vm: { name: string; image: string; tap: string; mac: string; config: Record<string, string> }) {
        calls.push({ op: "create", name: vm.name, config: vm.config, tap: vm.tap, mac: vm.mac });
        if (createGate) await createGate;
        if (fail.create) throw new Error("create failed");
        vms.set(vm.name, { status: "Stopped", config: vm.config });
    },
    async setState(name: string, action: string) {
        calls.push({ op: action, name });
        if (action === "start" && fail.start) throw new Error("start failed");
        const vm = vms.get(name);
        if (!vm) throw Object.assign(new Error("Instance not found"), { status: 404 });
        vm.status = action === "stop" ? "Stopped" : "Running";
    },
    async deleteVm(name: string) {
        calls.push({ op: "delete", name });
        if (fail.delete) throw new Error("delete failed");
        vms.delete(name);
    },
    async listInstances() {
        return [...vms].map(([name, v]) => ({ name, status: v.status, config: {}, state: null }));
    },
};

// --- a fake labnet ---------------------------------------------------------------

let labnet: Server;
let policy: { generation: number; body: string } | undefined;
let refusePolicy = false;
let metricsText = "";

// --- the app, imported once the environment points at the fakes ------------------

let db: { pool: pg.Pool; drop: () => Promise<void> };
let Instances: typeof import("../src/controllers/instances.controller").Instances;
let Errors: typeof import("../src/controllers/instances.controller");
let template: import("../src/types/templates").Template;
let profileId: number;

before(async () => {
    if (noDatabase) return;
    const fresh = await freshDatabase();
    db = fresh;
    const sock = path.join(fs.mkdtempSync(path.join(os.tmpdir(), "labnet-")), "api.sock");
    labnet = createServer(async (req, res) => {
        const chunks: Buffer[] = [];
        for await (const c of req) chunks.push(Buffer.from(c));
        if (req.method === "GET" && req.url === "/metrics") return res.writeHead(200).end(metricsText);
        if (req.method === "GET" && req.url === "/policy") {
            return policy ? res.writeHead(200).end(policy.body) : res.writeHead(404).end("{}");
        }
        if (req.method === "PUT" && req.url === "/policy") {
            if (refusePolicy) return res.writeHead(400).end('{"error":"invalid policy"}');
            const body = Buffer.concat(chunks).toString();
            policy = { generation: JSON.parse(body).generation, body };
            calls.push({ op: "labnet", name: "" });
            return res.writeHead(200).end('{"revision":"r","generation":1}');
        }
        res.writeHead(404).end();
    });
    await new Promise<void>((resolve) => labnet.listen(sock, resolve));

    process.env.DATABASE_URL = fresh.url;
    process.env.LABNET_SOCKET = sock;
    const { migrate } = await import("../src/utils/migrate");
    await migrate(fresh.pool);
    const { IncusClient } = await import("../src/incus");
    (IncusClient as unknown as { fromEnv: () => unknown }).fromEnv = () => fakeIncus;
    Errors = await import("../src/controllers/instances.controller");
    Instances = Errors.Instances;

    await fresh.pool.query("INSERT INTO users (vu_id, role) VALUES ('s1','student'),('s2','student'),('s3','student'),('s4','student'),('s5','student'),('admin','admin')");
    profileId = (await fresh.pool.query("SELECT id FROM lab_profiles WHERE is_default")).rows[0].id;
    template = (await fresh.pool.query(
        `INSERT INTO templates (type, name, image, cpu, memory_mib, connection_type)
         VALUES ('student_vm', 'kali', 't-img', 4, 8192, 'ssh') RETURNING *`)).rows[0];
});

after(async () => {
    if (noDatabase) return;
    labnet.close();
    const { pool } = await import("../src/utils/db");
    await pool.end();
    await db.drop();
});

beforeEach(async () => {
    if (noDatabase) return;
    vms.clear();
    published.length = 0;
    calls.length = 0;
    Object.keys(fail).forEach((k) => delete fail[k as keyof typeof fail]);
    createGate = null;
    refusePolicy = false;
    await db.pool.query("DELETE FROM instances");
    await db.pool.query("DELETE FROM network_groups");
    await db.pool.query("DELETE FROM metadata WHERE key = 'settings.limits.vmPerStudent'");
});

const setLimit = (n: number) =>
    db.pool.query(`INSERT INTO metadata (key, value) VALUES ('settings.limits.vmPerStudent', $1::jsonb)
                   ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, [JSON.stringify(n)]);
const count = async (table: string) => (await db.pool.query(`SELECT count(*)::int AS n FROM ${table}`)).rows[0].n;

// --- the tests ---------------------------------------------------------------------

test("create: reserve, build, tell labnet, start", { skip: noDatabase }, async () => {
    const id = await Instances.createInstance("s1", template, profileId);
    const name = `lab-${id.toString(36)}`;
    assert.deepEqual(calls.map((c) => c.op), ["create", "labnet", "start"]);
    const created = calls[0];
    assert.equal(created.name, name);
    assert.equal(created.tap, `lnt-${id.toString(36)}`);
    assert.equal(created.mac, "02:00:0a:c8:00:02");
    assert.equal(created.config!["limits.cpu"], "4");
    assert.equal(created.config!["limits.memory"], "8192MiB");
    assert.equal(created.config!["security.csm"], "true");
    assert.equal(JSON.parse(created.config!["cloud-init.network-config"]).ethernets.lab.match.macaddress, created.mac);

    const row = (await db.pool.query("SELECT status, provisioning_started_at, ip_host, vm_password FROM instances WHERE id = $1", [id])).rows[0];
    assert.equal(row.status, "running");
    assert.equal(row.provisioning_started_at, null);
    assert.equal(row.ip_host, 2);
    assert.match(row.vm_password, /^[0-9a-f]{16}$/);
    assert.ok(created.config!["cloud-init.user-data"].includes(row.vm_password));

    // labnet was told about the VM before it started.
    const vm = JSON.parse(policy!.body).groups[0].vms[0];
    assert.deepEqual([vm.tap, vm.ipv4, vm.mac], [created.tap, "10.200.0.2", created.mac]);

    // The address is derived; the password is not in any listing.
    const read = await Instances.getById(id);
    assert.equal(read?.ipv4, "10.200.0.2");
    assert.equal("vm_login" in (read ?? {}), false);
    assert.equal((await Instances.getAll()).some((i) => "vm_login" in i), false);
    assert.deepEqual(await Instances.getLogin(id), { user: "user", password: row.vm_password });
});

for (const [what, set] of [
    ["building the VM", () => { fail.create = true; }],
    ["starting the VM", () => { fail.start = true; }],
    ["labnet refusing the policy", () => { refusePolicy = true; }],
] as const) {
    test(`a failure ${what} leaves no VM, row or group`, { skip: noDatabase }, async () => {
        set();
        await assert.rejects(Instances.createInstance("s1", template, profileId));
        assert.equal(vms.size, 0);
        assert.equal(calls[calls.length - 1]?.op, "delete");
        assert.equal(await count("instances"), 0);
        assert.equal(await count("network_groups"), 0);
    });
}

test("labnet refusing maps to 503", { skip: noDatabase }, async () => {
    refusePolicy = true;
    await assert.rejects(Instances.createInstance("s1", template, profileId),
        (e: unknown) => e instanceof Errors.InstanceCreateError && e.status === 503);
});

test("a VM that cannot be removed keeps its row, address and quota", { skip: noDatabase }, async () => {
    fail.start = true;
    fail.delete = true;
    await assert.rejects(Instances.createInstance("s1", template, profileId));
    const row = (await db.pool.query("SELECT provisioning_started_at FROM instances")).rows[0];
    assert.ok(row?.provisioning_started_at, "the row is kept for the expiry sweep");
});

test("an image that is not on the host is refused before anything is reserved", { skip: noDatabase }, async () => {
    await assert.rejects(Instances.createInstance("s1", { ...template, image: "missing" }, profileId),
        (e: unknown) => e instanceof Errors.InstanceCreateError && e.status === 409);
    assert.equal(await count("instances"), 0);
    assert.equal(calls.length, 0);
});

test("one owner's parallel creates respect the quota and get distinct addresses", { skip: noDatabase }, async () => {
    await setLimit(1);
    const one = await Promise.allSettled(Array.from({ length: 5 }, () => Instances.createInstance("s1", template, profileId)));
    assert.equal(one.filter((r) => r.status === "fulfilled").length, 1);
    assert.ok(one.filter((r) => r.status === "rejected").every((r) => (r as PromiseRejectedResult).reason instanceof Errors.InstanceQuotaExceededError));

    await setLimit(4);
    await Promise.all(Array.from({ length: 3 }, () => Instances.createInstance("s1", template, profileId)));
    const hosts = (await db.pool.query("SELECT ip_host FROM instances ORDER BY ip_host")).rows.map((r) => r.ip_host);
    assert.deepEqual(hosts, [2, 3, 4, 5]);
    assert.equal(await count("network_groups"), 1);
});

test("owners get distinct slots; a slot is freed with its last VM and reused", { skip: noDatabase }, async () => {
    const ids = await Promise.all(["s1", "s2", "s3", "s4", "s5"].map((o) => Instances.createInstance(o, template, profileId)));
    const slots = (await db.pool.query("SELECT slot FROM network_groups ORDER BY slot")).rows.map((r) => r.slot);
    assert.deepEqual(slots, [0, 1, 2, 3, 4]);
    const freed = (await Instances.getById(ids[2]))!.network_group_slot;
    await Instances.deleteInstance(ids[2]);
    assert.equal(await count("network_groups"), 4);
    const again = await Instances.createInstance("s3", template, profileId);
    assert.equal((await Instances.getById(again))!.network_group_slot, freed);
});

test("deleting an instance while it is being built", { skip: noDatabase }, async () => {
    let release!: () => void;
    createGate = new Promise((r) => { release = r; });
    const creating = Instances.createInstance("s1", template, profileId);
    while (!calls.some((c) => c.op === "create")) await new Promise((r) => setTimeout(r, 5));
    const id = (await db.pool.query("SELECT id FROM instances")).rows[0].id;
    await Instances.deleteInstance(id);
    release();
    await assert.rejects(creating, /deleted while it was being created/);
    assert.equal(vms.size, 0);
    assert.equal(await count("instances"), 0);
});

test("status sync: statuses follow Incus, orphan VMs go, rows without a VM stay", { skip: noDatabase }, async () => {
    const a = await Instances.createInstance("s1", template, profileId);
    const b = await Instances.createInstance("s2", template, profileId);
    vms.get(`lab-${a.toString(36)}`)!.status = "Stopped";
    vms.delete(`lab-${b.toString(36)}`);
    vms.set("lab-zzzz", { status: "Running" }); // no row
    await Instances.syncStatuses();
    assert.equal((await Instances.getById(a))!.status, "stopped");
    assert.equal((await Instances.getById(b))!.status, "running", "a row without a VM is left alone");
    assert.equal(vms.has("lab-zzzz"), false);
});

test("power: start, stop and reboot change Incus and the row", { skip: noDatabase }, async () => {
    const id = await Instances.createInstance("s1", template, profileId);
    await Instances.power(id, "stop");
    assert.equal((await Instances.getById(id))!.status, "stopped");
    await Instances.power(id, "reboot");
    assert.equal((await Instances.getById(id))!.status, "running");
    await assert.rejects(Instances.power(9999, "start"), Errors.InstanceNotFoundError);
});

test("expiry removes the VM, the row and the group, also when the VM is gone already", { skip: noDatabase }, async () => {
    const a = await Instances.createInstance("s1", template, profileId);
    const b = await Instances.createInstance("s2", template, profileId);
    vms.delete(`lab-${b.toString(36)}`);
    await db.pool.query("UPDATE instances SET run_until = NOW() - interval '1 minute' WHERE id = ANY($1)", [[a, b]]);
    assert.equal(await Instances.removeExpiredInstances(), 2);
    assert.equal(await count("instances"), 0);
    assert.equal(await count("network_groups"), 0);
});

test("idle stop: a VM whose Access frames stop moving is stopped after the setting, with a reason", { skip: noDatabase }, async () => {
    const { stopIdleInstances, accessFrames } = await import("../src/idle");
    assert.deepEqual([...accessFrames('labnet_access_frames_total{port="lnt-a"} 7\nlabnet_rx_frames_total{port="lnt-a"} 9\n')], [["lnt-a", 7]]);

    const busy = await Instances.createInstance("s1", template, profileId);
    const quiet = await Instances.createInstance("s2", template, profileId);
    const frames = (b: number, q: number) => {
        metricsText = `labnet_access_frames_total{port="lnt-${busy.toString(36)}"} ${b}\n` +
            `labnet_access_frames_total{port="lnt-${quiet.toString(36)}"} ${q}\n`;
    };
    const min = 60_000;
    const t0 = 1_000_000_000;

    frames(10, 5);
    assert.deepEqual(await stopIdleInstances(t0), []); // first sight starts the clock
    frames(20, 5);
    assert.deepEqual(await stopIdleInstances(t0 + 59 * min), []);
    // No counters (labnet down): nothing is stopped, whatever the clock says.
    metricsText = "";
    assert.deepEqual(await stopIdleInstances(t0 + 60 * min), []);
    frames(30, 5);
    assert.deepEqual(await stopIdleInstances(t0 + 60 * min), [quiet]);

    const row = (id: number) => db.pool.query("SELECT status, stopped_reason FROM instances WHERE id = $1", [id]).then((r) => r.rows[0]);
    assert.deepEqual(await row(quiet), { status: "stopped", stopped_reason: "Stopped after 60 min idle" });
    assert.equal((await row(busy)).status, "running");
    // Starting it again clears the reason and gives it a fresh window.
    await Instances.power(quiet, "start");
    assert.deepEqual(await row(quiet), { status: "running", stopped_reason: null });
    frames(40, 5);
    assert.deepEqual(await stopIdleInstances(t0 + 200 * min), []);

    // 0 turns it off.
    await db.pool.query(`INSERT INTO metadata (key, value) VALUES ('settings.instances.idleStopMinutes', '0')`);
    try {
        assert.deepEqual(await stopIdleInstances(t0 + 1000 * min), []);
    } finally {
        await db.pool.query(`DELETE FROM metadata WHERE key = 'settings.instances.idleStopMinutes'`);
    }
});

test("a profile's allowed domains stop at labnet's limit, so one profile cannot make labnet refuse the policy", { skip: noDatabase }, async () => {
    const { addAllowedDomain, DomainLimitError, MAX_DOMAINS } = await import("../src/network/policy");
    await db.pool.query(
        `INSERT INTO allowed_web_domains (profile_id, domain)
         SELECT $1, 'd' || n || '.example' FROM generate_series(1, $2::int) AS n`,
        [profileId, MAX_DOMAINS],
    );
    try {
        await assert.rejects(addAllowedDomain(profileId, { domain: "one-more.example", include_subdomains: true }), DomainLimitError);
        // A domain already on the list can still be changed.
        assert.deepEqual(await addAllowedDomain(profileId, { domain: "d1.example", include_subdomains: false }),
            { profile_id: profileId, domain: "d1.example", include_subdomains: false });
        assert.equal(await count("allowed_web_domains"), MAX_DOMAINS);
    } finally {
        await db.pool.query("DELETE FROM allowed_web_domains WHERE profile_id = $1", [profileId]);
    }
});

test("a VM from an ISO: empty, no template, its firmware as asked; a missing ISO reserves nothing", { skip: noDatabase }, async () => {
    const spec = { name: "win11 build", iso: "debian-13", second_iso: "virtio-win", cpu: 4, memory_mib: 8192, disk_gib: 60, firmware: "uefi-no-secureboot" as const };
    const id = await Instances.createFromIso("admin", spec, profileId);
    // (An earlier test's policy change may still push first.)
    assert.deepEqual(calls.map((c) => c.op).slice(-3), ["create-empty", "labnet", "start"]);
    const made = calls.find((c) => c.op === "create-empty")!;
    assert.deepEqual(made.isos, ["debian-13", "virtio-win"]);
    assert.equal(made.diskGiB, 60);
    assert.deepEqual(made.config, { "limits.cpu": "4", "limits.memory": "8192MiB", "security.secureboot": "false" });
    const row = (await db.pool.query("SELECT template_id, name, status, run_until FROM instances WHERE id = $1", [id])).rows[0];
    assert.deepEqual(row, { template_id: null, name: "win11 build", status: "running", run_until: null });
    // It is on the network like any VM, with no session ports.
    assert.deepEqual(JSON.parse(policy!.body).groups[0].vms[0].session_ports, []);

    await assert.rejects(Instances.createFromIso("admin", { ...spec, iso: "nope" }, profileId), /"nope" is not on the host/);
    assert.equal(await count("instances"), 1);
});

test("save as template: the VM is stopped and published with its firmware, and a hidden template appears", { skip: noDatabase }, async () => {
    const reason = async (id: number, pending = /^Saving as template/) => {
        for (;;) {
            const r = (await db.pool.query("SELECT status, stopped_reason FROM instances WHERE id = $1", [id])).rows[0];
            if (!pending.test(r.stopped_reason ?? "")) return r;
            await new Promise((resolve) => setTimeout(resolve, 10));
        }
    };
    const id = await Instances.createInstance("s1", template, profileId);
    const name = `lab-${id.toString(36)}`;
    try {
        await Instances.saveAsTemplate(id, { alias: "kali-2027", name: "Kali 2027" });
        assert.deepEqual(await reason(id), { status: "stopped", stopped_reason: "Saved as template Kali 2027" });
        const publish = calls.find((c) => c.op === "publish")!;
        assert.deepEqual([publish.name, publish.alias, publish.properties], [name, "kali-2027", { description: "Kali 2027", firmware: "legacy-bios" }]);
        assert.ok(calls.findIndex((c) => c.op === "stop") < calls.indexOf(publish));
        // A copy of the source template's settings on the new image, hidden from students.
        const made = (await db.pool.query(
            "SELECT image, cpu, memory_mib, connection_type, visible_to_students FROM templates WHERE name = 'Kali 2027'")).rows[0];
        assert.deepEqual(made, { image: "kali-2027", cpu: 4, memory_mib: 8192, connection_type: "ssh", visible_to_students: false });

        // The alias is taken now, and a bad one never reaches Incus.
        await assert.rejects(Instances.saveAsTemplate(id, { alias: "kali-2027", name: "again" }), /exists/);
        await assert.rejects(Instances.saveAsTemplate(id, { alias: "Bad Alias", name: "x" }), /lowercase/);

        // A failed publish says so on the instance and makes no template.
        fail.publish = true;
        await Instances.saveAsTemplate(id, { alias: "kali-broken", name: "Broken" });
        assert.match((await reason(id)).stopped_reason, /^Template save failed: publish failed/);
        assert.equal((await db.pool.query("SELECT count(*)::int AS n FROM templates WHERE name = 'Broken'")).rows[0].n, 0);
    } finally {
        await db.pool.query("DELETE FROM templates WHERE name = 'Kali 2027'");
    }
});
