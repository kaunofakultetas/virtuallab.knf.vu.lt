// -----------------------------------------------------------
//  [*] ssh-bridge — a browser terminal's websocket to a VM's SSH
//
//  The endpoint sends ws /ssh/<id> here only after the
//  backend's /instances/ssh-auth said yes, and that check
//  names the target in headers: X-Target-Host (ip:port),
//  X-Target-User and X-Target-Password. This process trusts
//  them, so it is never published and only the endpoint
//  shares a network with it.
//
//  It is its own container because the SSH server it talks
//  to is the student's (they are root on their VM): a bug in
//  the SSH client's parsing must not land in the process
//  holding the database, the JWT secret and the Incus
//  certificate.
//
//  A VM that was just started is waited for: the connection
//  is retried for about a minute before it fails.
//
//  On the websocket: binary frames are the terminal's bytes,
//  both ways; a text frame {"cols":n,"rows":n} resizes.
//
//    bridge(port) — starts the server; PORT, default 2222
// -----------------------------------------------------------

import http from "node:http";
import { Client } from "ssh2";
import { WebSocketServer } from "ws";

const MAX_SESSIONS = 200;

const size = (v, fallback) => {
    const n = Number(v);
    return Number.isInteger(n) && n >= 10 && n <= 500 ? n : fallback;
};

function refuse(socket, status, text) {
    socket.on("error", () => {});
    socket.end(`HTTP/1.1 ${status} ${text}\r\nConnection: close\r\nContent-Length: 0\r\n\r\n`);
}

// A VM that was just started has no SSH server yet: until one answers, the
// connection is retried (retry.ms apart, for about a minute) with a line on
// the terminal saying so. A refused login is final. Tests shorten it.
export const retry = { tries: 12, ms: 5000 };

function session(ws, target, cols, rows) {
    let ssh;
    let stream;
    let tries = 0;
    let closed = false;
    const say = (line) => ws.readyState === ws.OPEN && ws.send(Buffer.from(`\r\n[${line}]\r\n`));
    const end = () => {
        closed = true;
        ssh?.end();
        if (ws.readyState === ws.OPEN) ws.close();
    };

    ws.on("message", (data, binary) => {
        if (binary) return stream?.write(data);
        try {
            const r = JSON.parse(data.toString());
            stream?.setWindow(size(r.rows, rows), size(r.cols, cols), 0, 0);
        } catch {
            // not a resize: ignored
        }
    });
    ws.on("close", end);
    ws.on("error", end);

    const connect = () => {
        if (closed) return;
        const c = (ssh = new Client());
        let ready = false;
        c.on("ready", () => {
            ready = true;
            c.shell({ term: "xterm-256color", cols, rows }, (err, s) => {
                if (err) {
                    say(`no shell: ${err.message}`);
                    return end();
                }
                stream = s;
                s.on("data", (d) => ws.readyState === ws.OPEN && ws.send(d));
                s.stderr.on("data", (d) => ws.readyState === ws.OPEN && ws.send(d));
                s.on("close", end);
            });
        });
        c.on("error", (err) => {
            if (!ready && err.level !== "client-authentication" && tries < retry.tries) {
                if (tries++ === 0) say("waiting for the VM's SSH server");
                c.removeAllListeners("close");
                c.end();
                setTimeout(connect, retry.ms);
                return;
            }
            say(`connection failed: ${err.message}`);
            end();
        });
        c.on("close", end);
        c.connect({
            host: target.host,
            port: target.port,
            username: target.user,
            password: target.password,
            readyTimeout: 10_000,
            keepaliveInterval: 15_000,
            // Every VM is a fresh clone with its own new host key: there is no key
            // to trust on first use, so any key is accepted.
            hostVerifier: () => true,
        });
    };
    connect();
}

export function bridge(port = 2222) {
    const wss = new WebSocketServer({ noServer: true, maxPayload: 64 << 10 });
    const server = http.createServer((_req, res) => res.writeHead(404).end());
    server.on("upgrade", (req, socket, head) => {
        const host = req.headers["x-target-host"];
        const user = req.headers["x-target-user"];
        const password = req.headers["x-target-password"];
        const m = /^(\d{1,3}(?:\.\d{1,3}){3}):(\d{1,5})$/.exec(String(host ?? ""));
        if (!m || typeof user !== "string" || typeof password !== "string") {
            return refuse(socket, 400, "Bad Request");
        }
        if (wss.clients.size >= MAX_SESSIONS) return refuse(socket, 503, "Service Unavailable");
        const q = new URL(req.url ?? "/", "http://bridge").searchParams;
        wss.handleUpgrade(req, socket, head, (ws) =>
            session(ws, { host: m[1], port: Number(m[2]), user, password }, size(q.get("cols"), 80), size(q.get("rows"), 24)),
        );
    });
    return new Promise((resolve) => server.listen(port, () => resolve(server)));
}

if (import.meta.url === `file://${process.argv[1]}`) {
    const server = await bridge(Number(process.env.PORT ?? 2222));
    console.log(`ssh-bridge listening on ${server.address().port}`);
    // Open terminals have nothing to save: they just end.
    for (const sig of ["SIGTERM", "SIGINT"]) process.on(sig, () => process.exit(0));
}
