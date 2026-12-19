// -----------------------------------------------------------
//  [*] Tests — console sessions
//
//  POST /instances/:id/console and the websocket upgrade in
//  src/sessions.ts, against a real database and a fake Incus
//  whose websockets are a local ws server: who may open and
//  join a session, that each browser socket gets its own
//  upstream, and that a session ends after its grace period.
//
//  Needs TEST_DATABASE_URL.
// -----------------------------------------------------------

import assert from "node:assert/strict";
import { once } from "node:events";
import { createServer, Server } from "node:http";
import { AddressInfo } from "node:net";
import test, { after, before, beforeEach } from "node:test";
import jwt from "jsonwebtoken";
import type pg from "pg";
import WebSocket, { WebSocketServer } from "ws";
import { freshDatabase, noDatabase } from "./pg-helper";

const ORIGIN = "http://app.test";
const SECRET = "test-secret";

// --- a fake Incus: consoles, and websockets keyed by secret ----------------------

const upstream = new WebSocketServer({ port: 0 });
const conns: { secret: string; ws: WebSocket; got: string[] }[] = [];
let opened = 0;
upstream.on("connection", (ws, req) => {
    const secret = new URL(req.url!, "http://x").searchParams.get("secret")!;
    const c = { secret, ws, got: [] as string[] };
    conns.push(c);
    ws.on("message", (d) => {
        c.got.push(d.toString());
        ws.send(`echo ${d}`);
    });
});
const upstreamUrl = () => `ws://127.0.0.1:${(upstream.address() as AddressInfo).port}`;

const fakeIncus = {
    async openConsole(name: string, type: string) {
        opened++;
        return { op: `/1.0/operations/op-${opened}`, data: `data-${opened}`, control: `control-${opened}`, name, type };
    },
    websocket(op: string, secret: string) {
        return new WebSocket(`${upstreamUrl()}${op}/websocket?secret=${secret}`);
    },
};

// --- the app -----------------------------------------------------------------------

let db: { pool: pg.Pool; drop: () => Promise<void> };
let server: Server;
let base: string;
let sessions: typeof import("../src/sessions");
let running: number;
let stopped: number;

before(async () => {
    if (noDatabase) return;
    db = await freshDatabase();
    process.env.DATABASE_URL = (db as unknown as { url: string }).url;
    process.env.BACKEND_JWT_SECRET = SECRET;
    process.env.PUBLIC_ORIGIN = ORIGIN;
    process.env.GUACAMOLE_URL = "http://127.0.0.1:9"; // imported, never called
    const { migrate } = await import("../src/utils/migrate");
    await migrate(db.pool);
    const { IncusClient } = await import("../src/incus");
    (IncusClient as unknown as { fromEnv: () => unknown }).fromEnv = () => fakeIncus;

    await db.pool.query("INSERT INTO users (vu_id, role) VALUES ('s1','student'),('s2','student'),('admin','admin')");
    const profile = (await db.pool.query("SELECT id FROM lab_profiles WHERE is_default")).rows[0].id;
    const group = (await db.pool.query(
        "INSERT INTO network_groups (owner_id, profile_id, slot) VALUES ('s1', $1, 0) RETURNING id", [profile])).rows[0].id;
    const template = (await db.pool.query(
        "INSERT INTO templates (type, name, image) VALUES ('student_vm', 'kali', 't-img') RETURNING id")).rows[0].id;
    const insert = (host: number, status: string) => db.pool.query(
        `INSERT INTO instances (owner_id, template_id, network_group_id, ip_host, vm_password, status)
         VALUES ('s1', $1, $2, $3, 'pw', $4) RETURNING id`, [template, group, host, status]);
    running = (await insert(2, "running")).rows[0].id;
    stopped = (await insert(3, "stopped")).rows[0].id;

    const express = (await import("express")).default;
    const cookieParser = (await import("cookie-parser")).default;
    const { sameOriginMiddleware } = await import("../src/middleware/same-origin.middleware");
    const { sessionsRouter } = await import("../src/routes/sessions.route");
    sessions = await import("../src/sessions");
    const app = express();
    app.use(express.json());
    app.use(cookieParser());
    app.use(sameOriginMiddleware);
    app.use("/instances", sessionsRouter);
    server = createServer(app);
    sessions.attachSessions(server);
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    base = `127.0.0.1:${(server.address() as AddressInfo).port}`;
});

after(async () => {
    upstream.close();
    if (noDatabase) return;
    sessions.endAllSessions();
    server.closeAllConnections();
    server.close();
    const { pool } = await import("../src/utils/db");
    await pool.end();
    await db.drop();
});

beforeEach(() => {
    if (noDatabase) return;
    sessions.endAllSessions();
    conns.length = 0;
    sessions.limits.perUser = 4;
    sessions.limits.graceMs = 30_000;
});

const token = (vu_id: string, role = "student") => jwt.sign({ vu_id, role }, SECRET);

async function openConsole(id: number, type: string, vu_id = "s1"): Promise<{ status: number; sid?: string }> {
    const res = await fetch(`http://${base}/instances/${id}/console`, {
        method: "POST",
        headers: { "Content-Type": "application/json", Cookie: `token=${token(vu_id)}`, Origin: ORIGIN },
        body: JSON.stringify({ type }),
    });
    return { status: res.status, ...(await res.json()) };
}

// Resolves with the open socket, or the HTTP status the upgrade was refused with.
function connect(path: string, opts: { vu_id?: string | null; origin?: string } = {}): Promise<WebSocket | number> {
    const headers: Record<string, string> = {};
    if (opts.vu_id !== null) headers.Cookie = `token=${token(opts.vu_id ?? "s1")}`;
    const ws = new WebSocket(`ws://${base}${path}`, { headers, origin: opts.origin ?? ORIGIN });
    return new Promise((resolve, reject) => {
        ws.once("open", () => resolve(ws));
        ws.once("unexpected-response", (_req, res) => resolve(res.statusCode!));
        ws.once("error", reject);
    });
}

const nextMessage = (ws: WebSocket) => once(ws, "message").then(([d]) => d.toString());

// --- the tests ---------------------------------------------------------------------

test("a console needs a running VM the caller may use", { skip: noDatabase }, async () => {
    assert.equal((await openConsole(stopped, "vga")).status, 409);
    assert.equal((await openConsole(running, "vga", "s2")).status, 403);
    assert.equal((await openConsole(running, "rdp")).status, 400);
    const own = await openConsole(running, "vga");
    assert.equal(own.status, 200);
    assert.match(own.sid!, /^[0-9a-f]{32}$/);
    assert.equal((await openConsole(running, "console", "admin")).status, 200, "an admin may open any VM's console");
});

test("the upgrade checks origin, token, owner and instance", { skip: noDatabase }, async () => {
    const { sid } = await openConsole(running, "vga");
    const path = `/instances/${running}/console/${sid}`;
    assert.equal(await connect(path, { vu_id: null }), 401);
    assert.equal(await connect(path, { origin: "http://app.test:8888" }), 403, "the web proxy's port is another origin");
    assert.equal(await connect(path, { vu_id: "s2" }), 403, "a sid is only its opener's");
    assert.equal(await connect(`/instances/${stopped}/console/${sid}`), 404);
    assert.equal(await connect(`/instances/${running}/console/${"0".repeat(32)}`), 404);
    assert.equal(await connect(`/instances/${running}/shell`), 404);
    assert.equal(conns.filter((c) => c.secret.startsWith("data-")).length, 0, "no data socket reached Incus");
});

test("every screen socket gets its own upstream, piped both ways", { skip: noDatabase }, async () => {
    const { sid } = await openConsole(running, "vga");
    const path = `/instances/${running}/console/${sid}`;
    const a = (await connect(path)) as WebSocket;
    const b = (await connect(path)) as WebSocket;
    const data = conns.filter((c) => c.secret.startsWith("data-"));
    assert.equal(data.length, 2);
    assert.equal(new Set(data.map((c) => c.secret)).size, 1, "SPICE channels share the data secret");

    a.send("main");
    assert.equal(await nextMessage(a), "echo main");
    b.send("display");
    assert.equal(await nextMessage(b), "echo display");
    assert.deepEqual(data.map((c) => c.got).sort(), [["display"], ["main"]]);
    a.close();
    b.close();
});

test("a serial console takes one socket", { skip: noDatabase }, async () => {
    const { sid } = await openConsole(running, "console");
    const path = `/instances/${running}/console/${sid}`;
    const [first, second] = await Promise.all([connect(path), connect(path)]);
    assert.deepEqual([typeof first, typeof second].sort(), ["number", "object"]);
    assert.equal([first, second].find((x) => typeof x === "number"), 409);
    ([first, second].find((x) => typeof x === "object") as WebSocket).close();
});

test("a session ends its grace period after the last socket closes", { skip: noDatabase }, async () => {
    sessions.limits.graceMs = 50;
    const { sid } = await openConsole(running, "console");
    const browser = (await connect(`/instances/${running}/console/${sid}`)) as WebSocket;
    const control = conns.find((c) => c.secret.startsWith("control-"))!;
    browser.close();
    await once(control.ws, "close");
    assert.equal(await connect(`/instances/${running}/console/${sid}`), 404, "the sid is gone");
});

test("each user has a limited number of sessions", { skip: noDatabase }, async () => {
    sessions.limits.perUser = 2;
    assert.equal((await openConsole(running, "vga")).status, 200);
    assert.equal((await openConsole(running, "vga")).status, 200);
    assert.equal((await openConsole(running, "vga")).status, 429);
    assert.equal((await openConsole(running, "vga", "admin")).status, 200, "the limit is per user");
});
