// -----------------------------------------------------------
//  [*] Tests — ssh-bridge against ssh2's own SSH server
//
//  A terminal's bytes both ways, resizes reaching the
//  server, refused upgrades, and a refused login closing
//  with a readable line.
// -----------------------------------------------------------

import assert from "node:assert/strict";
import { once } from "node:events";
import test, { after, before } from "node:test";
import ssh2 from "ssh2";
import WebSocket from "ws";
import { bridge, retry } from "./index.mjs";

const { Server, utils } = ssh2;

let sshPort;
let sshServer;
let bridgePort;
let servers = [];
const windows = []; // every pty size the SSH server saw

before(async () => {
    const hostKey = utils.generateKeyPairSync("ed25519").private;
    const ssh = new Server({ hostKeys: [hostKey] }, (client) => {
        client.on("authentication", (ctx) =>
            ctx.method === "password" && ctx.username === "user" && ctx.password === "pw" ? ctx.accept() : ctx.reject(["password"]),
        );
        client.on("ready", () => {
            client.on("session", (accept) => {
                const session = accept();
                session.on("pty", (ok, _no, info) => {
                    windows.push([info.cols, info.rows]);
                    ok?.();
                });
                session.on("window-change", (ok, _no, info) => {
                    windows.push([info.cols, info.rows]);
                    ok?.();
                });
                session.on("shell", (ok) => {
                    const stream = ok();
                    stream.write("$ ");
                    stream.on("data", (d) => stream.write(`echo ${d}`));
                });
            });
        });
        client.on("error", () => {});
    });
    await new Promise((resolve) => ssh.listen(0, "127.0.0.1", resolve));
    sshPort = ssh.address().port;
    sshServer = ssh;
    const b = await bridge(0);
    bridgePort = b.address().port;
    servers = [ssh, b];
});

after(() => {
    for (const s of servers) {
        s.closeAllConnections?.();
        s.close();
    }
});

function open(headers, query = "") {
    const ws = new WebSocket(`ws://127.0.0.1:${bridgePort}/1${query}`, { headers });
    return new Promise((resolve, reject) => {
        ws.once("open", () => resolve(ws));
        ws.once("unexpected-response", (_req, res) => resolve(res.statusCode));
        ws.once("error", reject);
    });
}

const target = (password = "pw") => ({
    "X-Target-Host": `127.0.0.1:${sshPort}`,
    "X-Target-User": "user",
    "X-Target-Password": password,
});

// Collects what the terminal shows until it contains `want`.
async function read(ws, want) {
    let seen = "";
    for (;;) {
        const [d] = await once(ws, "message");
        seen += d.toString();
        if (seen.includes(want)) return seen;
    }
}

test("a terminal's bytes go both ways, and resizes reach the server", async () => {
    const ws = await open(target(), "?cols=120&rows=40");
    await read(ws, "$ ");
    assert.deepEqual(windows.at(-1), [120, 40], "the shell starts at the browser's size");

    ws.send(Buffer.from("ls\r"));
    assert.match(await read(ws, "echo ls"), /echo ls\r/);

    ws.send(JSON.stringify({ cols: 100, rows: 30 }));
    ws.send(Buffer.from("x"));
    await read(ws, "echo x");
    assert.deepEqual(windows.at(-1), [100, 30]);
    ws.close();
});

test("an upgrade without a target is refused", async () => {
    assert.equal(await open({}), 400);
    assert.equal(await open({ ...target(), "X-Target-Host": "evil.example:22" }), 400, "only an address, never a name");
    const { "X-Target-Password": _, ...noPassword } = target();
    assert.equal(await open(noPassword), 400);
});

test("a refused login ends with a readable line", async () => {
    const ws = await open(target("wrong"));
    const seen = await read(ws, "]");
    assert.match(seen, /\[connection failed: All configured authentication methods failed\]/);
    await once(ws, "close");
});

test("a VM whose SSH server is not up yet is waited for", async () => {
    retry.ms = 200;
    // A port with nothing listening, until the server moves there.
    const probe = new Server({ hostKeys: [utils.generateKeyPairSync("ed25519").private] });
    await new Promise((resolve) => probe.listen(0, "127.0.0.1", resolve));
    const port = probe.address().port;
    await new Promise((resolve) => probe.close(resolve));

    const ws = await open({ ...target(), "X-Target-Host": `127.0.0.1:${port}` });
    assert.match(await read(ws, "]"), /\[waiting for the VM's SSH server\]/);
    sshServer.close();
    await new Promise((resolve) => sshServer.listen(port, "127.0.0.1", resolve));
    await read(ws, "$ ");
    ws.close();
});
