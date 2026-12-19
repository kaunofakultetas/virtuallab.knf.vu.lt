// -----------------------------------------------------------
//  [*] Tests — the Incus HTTPS client
//
//  A fake Incus over mutual TLS: the pinned server
//  certificate, the sync/async/error envelopes, operation
//  waits, and the one NIC createVm will build.
//
//  Covers src/incus.ts. Needs nothing; test/incus.live.test.ts
//  runs the same client against a real Incus.
// -----------------------------------------------------------

import assert from "node:assert/strict";
import fs from "node:fs";
import { createServer, Server } from "node:https";
import { AddressInfo } from "node:net";
import path from "node:path";
import test from "node:test";
import { IncusClient, IncusError, vmConfig } from "../src/incus";

const fixture = (f: string) => fs.readFileSync(path.join(__dirname, "fixtures", f), "utf-8");
const cert = fixture("incus-test.crt"), key = fixture("incus-test.key");

type Seen = { method: string; url: URL; body: any; clientCert: boolean };

// The fake serves with the fixture pair and requires a client certificate
// signed by... itself: the same pair plays the backend's certificate.
async function fakeIncus(respond: (req: Seen, n: number) => [number, object]) {
    const seen: Seen[] = [];
    const server: Server = createServer({ cert, key, ca: cert, requestCert: true, rejectUnauthorized: true }, async (req, res) => {
        const chunks: Buffer[] = [];
        for await (const c of req) chunks.push(Buffer.from(c));
        const r: Seen = {
            method: req.method!,
            url: new URL(req.url!, "https://x"),
            body: chunks.length ? JSON.parse(Buffer.concat(chunks).toString()) : undefined,
            clientCert: (req.socket as any).authorized,
        };
        seen.push(r);
        const [status, body] = respond(r, seen.length);
        res.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(body));
    });
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    const url = `https://127.0.0.1:${(server.address() as AddressInfo).port}`;
    return { server, seen, client: (serverCert = cert) => new IncusClient({ url, cert, key, serverCert }) };
}

const sync = (metadata: unknown): [number, object] => [200, { type: "sync", status: "Success", status_code: 200, metadata }];
const async_ = (id: string): [number, object] => [202, { type: "async", status_code: 100, operation: `/1.0/operations/${id}`, metadata: { id } }];
const op = (status_code: number, err = "", metadata: unknown = null): [number, object] =>
    [200, { type: "sync", status_code: 200, metadata: { status_code, err, metadata } }];
const error = (code: number, message: string): [number, object] => [code, { type: "error", error_code: code, error: message }];

test("mutual TLS with the pinned certificate, project on every request", async () => {
    const f = await fakeIncus((r) => sync({ auth: "trusted", api_version: "1.0" }));
    const c = f.client();
    try {
        assert.equal((await c.info()).auth, "trusted");
        assert.equal(f.seen[0].clientCert, true);
        assert.equal(f.seen[0].url.searchParams.get("project"), "lab");
    } finally {
        await c.close();
        f.server.close();
    }
});

test("a server that is not the pinned one is refused", async () => {
    const f = await fakeIncus(() => sync({}));
    const c = f.client(fixture("incus-other.crt"));
    try {
        await assert.rejects(c.info());
        assert.equal(f.seen.length, 0, "no request reached the impostor");
    } finally {
        await c.close();
        f.server.close();
    }
});

test("createVm: one p2p NIC, built here; async operation waited for", async () => {
    const f = await fakeIncus((r, n) => {
        if (r.method === "POST") return async_("op1");
        // Still running: Incus 6.0 says so with an error once its 30 s wait
        // runs out (found on a 6 GB image's first create), or as status 103.
        return n === 2 ? error(500, "context deadline exceeded") : n === 3 ? op(103) : op(200);
    });
    const c = f.client();
    try {
        await c.createVm({ name: "lab-8d", image: "tpl-kali", tap: "lnt-8d", mac: "02:00:0a:c8:05:19", config: { "limits.cpu": "2" } });
        const create = f.seen[0];
        assert.equal(create.url.pathname, "/1.0/instances");
        assert.deepEqual(create.body.devices.eth0, { type: "nic", nictype: "p2p", host_name: "lnt-8d", hwaddr: "02:00:0a:c8:05:19", mtu: "1500" });
        assert.deepEqual(Object.keys(create.body.devices).sort(), ["cloud-init", "eth0", "root"]);
        assert.deepEqual(create.body.devices["cloud-init"], { type: "disk", source: "cloud-init:config" });
        assert.deepEqual(create.body.profiles, []);
        assert.equal(create.body.type, "virtual-machine");
        assert.deepEqual(create.body.source, { type: "image", alias: "tpl-kali" });
        assert.deepEqual(f.seen.slice(1).map((s) => [s.url.pathname, s.url.searchParams.get("project"), s.url.searchParams.get("timeout")]),
            [["/1.0/operations/op1/wait", "lab", "30"], ["/1.0/operations/op1/wait", "lab", "30"], ["/1.0/operations/op1/wait", "lab", "30"]]);
    } finally {
        await c.close();
        f.server.close();
    }
});

test("createVm refuses names that are not labnet's before asking Incus", async () => {
    const f = await fakeIncus(() => sync({}));
    const c = f.client();
    try {
        for (const vm of [
            { name: "lab-8d", tap: "eth9", mac: "02:00:0a:c8:05:19" },
            { name: "lab-8d", tap: "lnt-8d", mac: "10:66:6a:00:01:2d" },
            { name: "x", tap: "lnt-8d", mac: "02:00:0a:c8:05:19" },
        ]) {
            await assert.rejects(c.createVm({ ...vm, image: "i", config: {} }), /refusing/);
        }
        assert.equal(f.seen.length, 0);
    } finally {
        await c.close();
        f.server.close();
    }
});

test("errors: an error envelope, a failed operation", async () => {
    const f = await fakeIncus((r) => {
        if (r.url.pathname.endsWith("/state")) return error(403, "Certificate is restricted");
        if (r.method === "POST") return async_("op2");
        return op(400, "Failed creating instance: no space left");
    });
    const c = f.client();
    try {
        await assert.rejects(c.setState("lab-1", "start"), (e: unknown) => e instanceof IncusError && e.status === 403 && /restricted/.test(e.message));
        await assert.rejects(c.createVm({ name: "lab-1", image: "i", tap: "lnt-1", mac: "02:00:0a:c8:00:02", config: {} }), /no space left/);
    } finally {
        await c.close();
        f.server.close();
    }
});

test("deleteVm: force stop, then delete; already gone is fine", async () => {
    let gone = false;
    const f = await fakeIncus((r) => {
        if (gone) return error(404, "Instance not found");
        if (r.url.pathname.endsWith("/state")) return error(400, "The instance is already stopped");
        gone = true;
        return sync({});
    });
    const c = f.client();
    try {
        await c.deleteVm("lab-1");
        assert.deepEqual(f.seen.map((s) => [s.method, s.url.pathname]), [["PUT", "/1.0/instances/lab-1/state"], ["DELETE", "/1.0/instances/lab-1"]]);
        assert.deepEqual(f.seen[0].body, { action: "stop", timeout: 30, force: true });
        await c.deleteVm("lab-1");
    } finally {
        await c.close();
        f.server.close();
    }
});

test("listImages keeps VM images only", async () => {
    const f = await fakeIncus(() => sync([
        { fingerprint: "a", type: "virtual-machine", aliases: [{ name: "tpl-kali", description: "" }], properties: {}, size: 1, created_at: "" },
        { fingerprint: "b", type: "container", aliases: [], properties: {}, size: 1, created_at: "" },
    ]));
    const c = f.client();
    try {
        assert.deepEqual((await c.listImages()).map((i) => i.fingerprint), ["a"]);
        assert.equal(f.seen[0].url.searchParams.get("recursion"), "1");
    } finally {
        await c.close();
        f.server.close();
    }
});

test("listInstances keeps the backend's VMs", async () => {
    const f = await fakeIncus(() => sync([
        { name: "lab-8d", status: "Running", config: {}, state: { status: "Running" } },
        { name: "someone-else", status: "Running", config: {}, state: null },
    ]));
    const c = f.client();
    try {
        assert.deepEqual((await c.listInstances()).map((i) => i.name), ["lab-8d"]);
        assert.equal(f.seen[0].url.searchParams.get("recursion"), "2");
    } finally {
        await c.close();
        f.server.close();
    }
});

test("start and stop are idempotent; other refusals are not", async () => {
    const f = await fakeIncus((r) => {
        const action = r.body?.action;
        if (r.url.pathname.endsWith("/lab-1/state")) return error(400, `The instance is already ${action === "start" ? "running" : "stopped"}`);
        return error(400, "Instance is busy running a migrate operation");
    });
    const c = f.client();
    try {
        await c.setState("lab-1", "start");
        await c.setState("lab-1", "stop", true);
        await assert.rejects(c.setState("lab-2", "start"), /busy/);
    } finally {
        await c.close();
        f.server.close();
    }
});

test("vmConfig: size from the template, firmware from the image, a cloud-init password", () => {
    const legacy = vmConfig({ cpu: 4, memory_mib: 8192 }, { properties: { firmware: "legacy-bios" } }, 'p"w\\n#x', "02:00:0a:c8:05:19");
    assert.equal(legacy["limits.cpu"], "4");
    assert.equal(legacy["limits.memory"], "8192MiB");
    assert.equal(legacy["security.csm"], "true");
    assert.equal(legacy["security.secureboot"], "false");
    const [header, body] = legacy["cloud-init.user-data"].split("\n");
    assert.equal(header, "#cloud-config");
    assert.deepEqual(JSON.parse(body), {
        user: "user", password: 'p"w\\n#x', chpasswd: { expire: false }, ssh_pwauth: true,
        runcmd: [["systemctl", "enable", "--now", "serial-getty@ttyS0.service"]],
    });

    assert.deepEqual(JSON.parse(legacy["cloud-init.network-config"]), {
        version: 2,
        ethernets: { lab: { match: { macaddress: "02:00:0a:c8:05:19" }, dhcp4: true } },
    });

    const uefi = vmConfig({ cpu: 2, memory_mib: 4096 }, { properties: {} }, "x", "02:00:0a:c8:00:02");
    assert.equal(uefi["security.csm"], undefined);
    assert.equal(uefi["security.secureboot"], undefined);
});
