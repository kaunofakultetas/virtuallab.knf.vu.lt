// -----------------------------------------------------------
//  [*] Tests — pushing the policy to labnet
//
//  A fake labnet on a Unix socket that behaves like the real
//  API (PUT /policy refuses an older generation with 409),
//  and a real database behind the snapshot.
//
//  Covers src/labnet.ts (syncLabnet, requestSync,
//  labnetMetrics, portLog). Needs TEST_DATABASE_URL.
// -----------------------------------------------------------

import assert from "node:assert/strict";
import fs from "node:fs";
import { createServer, IncomingMessage, Server, ServerResponse } from "node:http";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { LabnetUnavailableError, labnetMetrics, portLog, requestSync, syncLabnet } from "../src/labnet";
import { labnetSyncErrorsTotal } from "../src/utils/metrics";
import { migrate } from "../src/utils/migrate";
import { freshDatabase, noDatabase } from "./pg-helper";

type Fake = { server: Server; socket: string; live?: { generation: number; body: string }; puts: number; refuse?: number };

async function fakeLabnet(): Promise<Fake> {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "labnet-"));
    const fake: Fake = { server: undefined as never, socket: path.join(dir, "api.sock"), puts: 0 };
    fake.server = createServer(async (req: IncomingMessage, res: ServerResponse) => {
        const chunks: Buffer[] = [];
        for await (const c of req) chunks.push(Buffer.from(c));
        const body = Buffer.concat(chunks).toString();
        if (req.method === "GET" && req.url === "/policy") {
            if (!fake.live) return res.writeHead(404).end('{"error":"no policy"}');
            return res.writeHead(200).end(fake.live.body);
        }
        if (req.method === "GET" && req.url === "/metrics") {
            return res.writeHead(200).end("labnet_drops_total{port=\"lnt-a\",reason=\"quic-denied\"} 3\n");
        }
        if (req.method === "GET" && req.url === "/ports/lnt-8d/log") {
            return res.writeHead(200).end('{"entries":[{"reason":"quic-denied","count":2}],"flows":[],"flows_dropped":0}');
        }
        if (req.method === "GET" && req.url?.startsWith("/ports/")) {
            return res.writeHead(404).end('{"error":"no such port"}');
        }
        if (req.method === "PUT" && req.url === "/policy") {
            fake.puts++;
            if (fake.refuse) return res.writeHead(fake.refuse).end('{"error":"invalid policy: groups[0]: slot 300"}');
            const generation = JSON.parse(body).generation;
            if (fake.live && generation <= fake.live.generation) return res.writeHead(409).end('{"error":"stale"}');
            fake.live = { generation, body };
            return res.writeHead(200).end(JSON.stringify({ revision: "r" + generation, generation }));
        }
        res.writeHead(405).end();
    });
    await new Promise<void>((resolve) => fake.server.listen(fake.socket, resolve));
    return fake;
}

async function setup() {
    const db = await freshDatabase();
    await migrate(db.pool);
    await db.pool.query("INSERT INTO users (vu_id, role) VALUES ('s1', 'student')");
    const profile = (await db.pool.query("SELECT id FROM lab_profiles WHERE is_default")).rows[0].id;
    await db.pool.query(
        `INSERT INTO network_groups (owner_id, profile_id, slot) VALUES ('s1', $1, 5)`, [profile]);
    const fake = await fakeLabnet();
    return { db, fake, profile, target: { socket: fake.socket, db: db.pool } };
}

test("pushes when labnet differs, and only then", { skip: noDatabase }, async () => {
    const { db, fake, profile, target } = await setup();
    try {
        assert.equal(await syncLabnet(target), "pushed", "labnet had no policy");
        assert.equal(await syncLabnet(target), "unchanged");
        assert.equal(fake.puts, 1);
        const first = fake.live!.generation;
        assert.equal(JSON.parse(fake.live!.body).groups[0].slot, 5);

        await db.pool.query("INSERT INTO allowed_web_domains (profile_id, domain) VALUES ($1, 'kali.org')", [profile]);
        assert.equal(await syncLabnet(target), "pushed");
        assert.ok(fake.live!.generation > first);
        assert.deepEqual(JSON.parse(fake.live!.body).groups[0].allowed_domains, [{ domain: "kali.org", include_subdomains: true }]);
    } finally {
        fake.server.close();
        await db.drop();
    }
});

// After a database restore the sequence is behind labnet's saved policy,
// which would refuse every push with 409 forever.
test("moves the generation past labnet's after a restore", { skip: noDatabase }, async () => {
    const { db, fake, target } = await setup();
    try {
        fake.live = { generation: 1000, body: JSON.stringify({ version: 1, generation: 1000, groups: [], peerings: [] }) };
        assert.equal(await syncLabnet(target), "pushed");
        assert.equal(fake.live.generation, 1001);
        const next = (await db.pool.query("SELECT nextval('labnet_generation') AS g")).rows[0].g;
        assert.ok(Number(next) > 1001);
    } finally {
        fake.server.close();
        await db.drop();
    }
});

test("a refused policy is an error, counted; labnet down is too", { skip: noDatabase }, async () => {
    const { db, fake, target } = await setup();
    try {
        fake.refuse = 400;
        await assert.rejects(syncLabnet(target), /labnet refused the policy: 400 .*slot 300/);

        const before = (await labnetSyncErrorsTotal.get()).values[0]?.value ?? 0;
        requestSync(target); // never throws
        await syncLabnet(target).catch(() => {}); // runs after it: the chain is serial
        assert.equal((await labnetSyncErrorsTotal.get()).values[0]?.value, before + 1);

        fake.server.close();
        await assert.rejects(syncLabnet(target));
        assert.equal(await syncLabnet(undefined), "disabled");
    } finally {
        fake.server.close();
        await db.drop();
    }
});

test("labnet's metrics are passed through, and never fail the scrape", async () => {
    const fake = await fakeLabnet();
    const target = { socket: fake.socket, db: undefined as never };
    try {
        assert.match(await labnetMetrics(target), /^labnet_drops_total\{port="lnt-a",reason="quic-denied"\} 3$/m);
    } finally {
        fake.server.close();
    }
    assert.equal(await labnetMetrics(target), "", "labnet down");
    assert.equal(await labnetMetrics({ socket: "/nonexistent/api.sock", db: undefined as never }), "");
    assert.equal(await labnetMetrics(undefined), "", "not configured");
});

test("a port's log is passed through, and a missing port is null", async () => {
    const fake = await fakeLabnet();
    const target = { socket: fake.socket, db: undefined as never };
    try {
        assert.deepEqual(await portLog("lnt-8d", target), {
            entries: [{ reason: "quic-denied", count: 2 }], flows: [], flows_dropped: 0,
        });
        assert.equal(await portLog("lnt-zz", target), null);
    } finally {
        fake.server.close();
    }
    await assert.rejects(portLog("lnt-8d", target), LabnetUnavailableError);
    await assert.rejects(portLog("lnt-8d", undefined), LabnetUnavailableError);
});
