// -----------------------------------------------------------
//  [*] Sessions — a VM's screen and serial console in the browser
//
//  The browser never talks to Incus: Incus only accepts a
//  console's websockets from the certificate that opened it,
//  and that certificate is the backend's. So a session is two
//  steps:
//
//    1. POST /instances/:id/console (sessions.route.ts) opens
//       the Incus console and its control socket, and returns
//       a random sid that only this user can use.
//    2. The browser opens ws /instances/:id/console/:sid. Each
//       such socket gets its own Incus data socket, piped both
//       ways. A screen (SPICE) opens one socket per channel, so
//       a "vga" session takes several; a serial console one.
//
//  The upgrade is checked here, outside Express: the same
//  same-origin rule as every other route, the token cookie,
//  and the session's owner. A session ends when Incus closes
//  its control socket, or GRACE after its last browser socket
//  closed (or none ever attached), which closes the control
//  socket and with it every channel.
//
//    openSession / attachSessions / limits
//
//  Used by:
//    - routes/sessions.route.ts — POST /:id/console
//    - index.ts — attachSessions(server)
// -----------------------------------------------------------

import { randomBytes } from "node:crypto";
import { IncomingMessage, Server, ServerResponse } from "node:http";
import { Socket } from "node:net";
import { Duplex } from "node:stream";
import WebSocket, { WebSocketServer } from "ws";

import { incus } from "@/incus";
import { incusName } from "@/labnet";
import { verifyToken } from "@/middleware/auth.middleware";
import { crossOriginReason } from "@/middleware/same-origin.middleware";
import { logger } from "@/utils/logger";

export type ConsoleType = "vga" | "console";

export const limits = {
    perUser: 4,
    total: 200,
    sockets: { vga: 8, console: 1 } as Record<ConsoleType, number>,
    graceMs: 30_000,
    maxBuffered: 8 << 20, // bytes queued to a slow reader before it is cut off
};

export class SessionLimitError extends Error {}

type Session = {
    sid: string;
    owner: string;
    instanceId: number;
    type: ConsoleType;
    op: string;
    data: string;
    control: WebSocket;
    sockets: Set<WebSocket>;
    pending: number; // browser sockets waiting for their upstream
    timer?: NodeJS.Timeout;
};

const sessions = new Map<string, Session>();

const wss = new WebSocketServer({ noServer: true, maxPayload: 1 << 20 });

export async function openSession(owner: string, instanceId: number, type: ConsoleType): Promise<string> {
    let mine = 0;
    for (const s of sessions.values()) if (s.owner === owner) mine++;
    if (mine >= limits.perUser || sessions.size >= limits.total) {
        throw new SessionLimitError("too many console sessions");
    }

    const { op, data, control: controlSecret } = await incus().openConsole(incusName(instanceId), type);
    const s: Session = {
        sid: randomBytes(16).toString("hex"),
        owner, instanceId, type, op, data,
        control: incus().websocket(op, controlSecret),
        sockets: new Set(),
        pending: 0,
    };
    s.control.on("error", (err) => logger.warn({ err, instanceId }, "console control socket failed"));
    s.control.on("close", () => end(s));
    sessions.set(s.sid, s);
    idle(s);
    return s.sid;
}

// Starts the grace timer when no browser socket is attached.
function idle(s: Session) {
    clearTimeout(s.timer);
    if (s.sockets.size + s.pending === 0) s.timer = setTimeout(() => end(s), limits.graceMs);
}

function end(s: Session) {
    if (sessions.get(s.sid) !== s) return;
    sessions.delete(s.sid);
    clearTimeout(s.timer);
    s.control.terminate();
    for (const b of s.sockets) b.close(1001, "console session ended");
}

// Writes a plain HTTP refusal on a socket that is not a websocket yet.
function refuse(socket: Duplex, status: number, text: string) {
    socket.on("error", () => {});
    socket.end(`HTTP/1.1 ${status} ${text}\r\nConnection: close\r\nContent-Length: 0\r\n\r\n`);
}

function tokenFrom(cookieHeader: string | undefined): string | undefined {
    const m = /(?:^|;\s*)token=([^;]+)/.exec(cookieHeader ?? "");
    return m ? decodeURIComponent(m[1]) : undefined;
}

const PATH = /^\/instances\/(\d+)\/console\/([0-9a-f]{32})$/;

type Handler = (req: IncomingMessage, res: ServerResponse) => void;

// Node sends every request carrying Upgrade here, not to Express. Caddy's
// forward_auth copies a websocket's Upgrade header onto its check, so
// /instances/ssh-auth arrives this way: anything that is not a console
// socket is answered by the app as a plain request, on this socket.
function asPlainRequest(app: Handler, req: IncomingMessage, socket: Duplex) {
    const res = new ServerResponse(req);
    res.assignSocket(socket as Socket);
    res.shouldKeepAlive = false;
    res.on("finish", () => socket.end());
    socket.on("error", () => {});
    app(req, res);
}

function onUpgrade(app: Handler, req: IncomingMessage, socket: Duplex, head: Buffer) {
    const m = PATH.exec(new URL(req.url ?? "/", "http://backend").pathname);
    if (!m) return asPlainRequest(app, req, socket);

    const cross = crossOriginReason(req.method, req.headers);
    if (cross) {
        logger.warn({ ...cross, url: req.url }, "Rejected a cross-origin console websocket");
        return refuse(socket, 403, "Forbidden");
    }
    const token = tokenFrom(req.headers.cookie);
    if (!token) return refuse(socket, 401, "Unauthorized");
    const user = verifyToken(token);
    if (!user) return refuse(socket, 403, "Forbidden");

    const s = sessions.get(m[2]);
    if (!s || s.instanceId !== Number(m[1])) return refuse(socket, 404, "Not Found");
    if (s.owner !== user.vu_id) return refuse(socket, 403, "Forbidden");
    if (s.sockets.size + s.pending >= limits.sockets[s.type]) return refuse(socket, 409, "Conflict");

    // The upstream first: the browser's socket is only accepted once Incus
    // has accepted ours, so nothing the browser sends needs buffering.
    const up = incus().websocket(s.op, s.data);
    clearTimeout(s.timer);
    s.pending++;
    let opened = false;
    up.on("error", (err) => {
        if (opened) return; // pipe() handles it from here
        s.pending--;
        logger.warn({ err, instanceId: s.instanceId }, "console data socket failed");
        refuse(socket, 502, "Bad Gateway");
        if (sessions.get(s.sid) === s) idle(s);
    });
    up.once("open", () => {
        opened = true;
        s.pending--;
        if (sessions.get(s.sid) !== s) {
            up.terminate();
            return refuse(socket, 404, "Not Found");
        }
        wss.handleUpgrade(req, socket, head, (browser) => pipe(s, browser, up));
    });
}

function pipe(s: Session, browser: WebSocket, up: WebSocket) {
    s.sockets.add(browser);
    const send = (to: WebSocket, data: WebSocket.RawData, binary: boolean) => {
        if (to.readyState !== WebSocket.OPEN) return;
        // ponytail: a slow reader is cut off, not paused; real backpressure if screens stutter.
        if (to.bufferedAmount > limits.maxBuffered) return to.terminate();
        to.send(data, { binary });
    };
    browser.on("message", (data, binary) => send(up, data, binary));
    up.on("message", (data, binary) => send(browser, data, binary));
    let closed = false;
    const close = () => {
        if (closed) return;
        closed = true;
        browser.close();
        up.terminate();
        s.sockets.delete(browser);
        if (sessions.get(s.sid) === s) idle(s);
    };
    for (const ws of [browser, up]) {
        ws.on("close", close);
        ws.on("error", close);
    }
}

export function attachSessions(server: Server, app: Handler) {
    server.on("upgrade", (req, socket, head) => onUpgrade(app, req, socket, head));
}

// Ends every session: for shutdown and tests.
// The instances with a console session open: in use, for the idle stop.
export function instancesWithSessions(): Set<number> {
    return new Set([...sessions.values()].map((s) => s.instanceId));
}

export function endAllSessions() {
    for (const s of [...sessions.values()]) end(s);
}
