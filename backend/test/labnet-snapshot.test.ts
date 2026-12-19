// -----------------------------------------------------------
//  [*] Tests — the labnet policy snapshot
//
//  The contract with labnet: the rows behind
//  labnet/testdata/snapshot.json, built here, must give
//  exactly that document, which labnet's own tests parse. A
//  change on either side breaks one of the two.
//
//  Covers src/labnet.ts (buildSnapshot, readSnapshot and the
//  derived names). The database case needs TEST_DATABASE_URL.
// -----------------------------------------------------------

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { buildSnapshot, incusName, readSnapshot, sessionPortsForTemplate, tapName, vmIPv4, vmMAC, webTarget } from "../src/labnet";
import { migrate } from "../src/utils/migrate";
import { freshDatabase, noDatabase } from "./pg-helper";

const fixture = JSON.parse(
    fs.readFileSync(path.join(__dirname, "..", "..", "labnet", "testdata", "snapshot.json"), "utf-8"),
);

test("the rows behind the contract build the contract", () => {
    const got = buildSnapshot(
        4711,
        [
            { id: 12, slot: 5, allow_same_group: true, allow_spoofing: false, allowed_domains: [
                { domain: "deb.debian.org", include_subdomains: false },
                { domain: "kali.org", include_subdomains: true },
            ] },
            { id: 13, slot: 6, allow_same_group: false, allow_spoofing: false, allowed_domains: [] },
        ],
        [{ id: 301, group_id: 12, ip_host: 25, connection_type: "ssh", connection_config: { port: 22 } }],
        [{ group_a_id: 12, group_b_id: 13 }],
    );
    assert.deepEqual(got, fixture);
    assert.equal(JSON.stringify(got), JSON.stringify(fixture), "key order too: labnet stores the bytes it is sent");
});

test("VMs and peerings of groups not in the snapshot are left out", () => {
    const got = buildSnapshot(
        1,
        [{ id: 1, slot: 0, allow_same_group: true, allow_spoofing: false, allowed_domains: [] }],
        [
            { id: 5, group_id: 2, ip_host: 2, connection_type: "ssh", connection_config: {} },
            { id: 6, group_id: 1, ip_host: 2, connection_type: null, connection_config: null },
        ],
        [{ group_a_id: 1, group_b_id: 2 }],
    );
    assert.deepEqual(got.groups[0].vms, [{ id: 6, tap: "lnt-6", mac: "02:00:0a:c8:00:02", ipv4: "10.200.0.2", session_ports: [] }]);
    assert.deepEqual(got.peerings, []);
});

// labnet's validation (labnet/policy.go), at the edges of what the database allows.
test("derived names pass labnet's checks at the edges", () => {
    for (const id of [1, 301, 2 ** 31 - 1]) {
        assert.match(tapName(id), /^lnt-[a-z0-9]{1,11}$/);
        assert.match(incusName(id), /^lab-[a-z0-9]{1,11}$/);
    }
    for (const [slot, host] of [[0, 2], [5, 25], [254, 254]]) {
        const mac = vmMAC(slot, host);
        assert.match(mac, /^02:00:0a:c8:[0-9a-f]{2}:[0-9a-f]{2}$/);
        assert.notEqual(mac, "02:00:0a:c8:ff:01");
        assert.equal(vmIPv4(slot, host), `10.200.${slot}.${host}`);
    }
});

test("the database rows behind the contract read back as the contract", { skip: noDatabase }, async () => {
    const db = await freshDatabase();
    const q = (sql: string, args: unknown[] = []) => db.pool.query(sql, args);
    try {
        await migrate(db.pool);
        await q("INSERT INTO users (vu_id, role) VALUES ('s1', 'student'), ('s2', 'student')");
        await q(`INSERT INTO lab_profiles (id, name, allow_same_group, allow_spoofing) OVERRIDING SYSTEM VALUE
                 VALUES (101, 'open', true, false), (102, 'closed', false, false)`);
        await q(`INSERT INTO allowed_web_domains (profile_id, domain, include_subdomains)
                 VALUES (101, 'kali.org', true), (101, 'deb.debian.org', false)`);
        await q(`INSERT INTO network_groups (id, owner_id, profile_id, slot) OVERRIDING SYSTEM VALUE
                 VALUES (12, 's1', 101, 5), (13, 's2', 102, 6)`);
        await q("INSERT INTO group_peerings VALUES (12, 13)");
        await q(`INSERT INTO templates (id, type, name, image, connection_type, connection_config)
                 OVERRIDING SYSTEM VALUE VALUES (1, 'student_vm', 'kali', 'attacker-kali-template', 'ssh', '{"port": 22}')`);
        await q(`INSERT INTO instances (id, owner_id, template_id, network_group_id, ip_host, vm_password)
                 OVERRIDING SYSTEM VALUE VALUES (301, 's1', 1, 12, 25, 'pw')`);
        const first = await readSnapshot(db.pool);
        assert.deepEqual({ ...first, generation: 4711 }, fixture);
        const second = await readSnapshot(db.pool);
        assert.ok(second.generation > first.generation, "each read takes a newer generation");
    } finally {
        await db.drop();
    }
});

test("session ports follow what the connection route dials", () => {
    assert.deepEqual(sessionPortsForTemplate("console", {}), [], "a screen needs no network path");
    assert.deepEqual(sessionPortsForTemplate("ssh", {}), [22]);
    assert.deepEqual(sessionPortsForTemplate("ssh", { port: 2222 }), [2222]);
    // The :8888 proxy dials what webTarget says, so labnet opens the same port.
    assert.deepEqual(sessionPortsForTemplate("web", {}), [443]);
    assert.deepEqual(sessionPortsForTemplate("web", { protocol: "http" }), [80]);
    assert.deepEqual(sessionPortsForTemplate("web", { port: 8443 }), [8443]);
    assert.deepEqual(webTarget({}), { port: 443, protocol: "https" });
    assert.deepEqual(webTarget({ protocol: "http", port: 8080 }), { port: 8080, protocol: "http" });
    // No connection type: refused, not defaulted to RDP, so a VM never gets a
    // session port it does not use.
    assert.throws(() => sessionPortsForTemplate(null, null), /Unsupported connection type/);
    assert.throws(() => sessionPortsForTemplate("ssh", { port: 70000 }), /1-65535/);
});
