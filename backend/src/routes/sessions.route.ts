// -----------------------------------------------------------
//  [*] Routes — sessions: how a browser reaches a VM
//
//  Mounted at /instances, beside instances.route.ts. Four
//  ways in, by the template's connection type:
//
//    console — the VM's screen (SPICE) or serial console:
//              POST /:id/console here, then a websocket that
//              sessions.ts checks and pipes to Incus. Every
//              VM has both, whatever its template says.
//    ssh     — a browser terminal: ws /ssh/<id> at the
//              endpoint, which asks ssh-auth here first and
//              then hands the socket to the ssh-bridge.
//    web     — the VM's web UI on :8888, which asks
//              proxy-auth here on every request.
//
//  Owner or admin only (Instances.hasAccessTo). Nothing here
//  needs Guacamole, RDP or a stored credential beyond the
//  VM's own password.
//
//    POST /instances/:instanceId/session — start the VM → {type}
//    POST /instances/:instanceId/console — {type: "vga"|"console"} → {sid}
//    ALL  /instances/proxy-auth          — forward-auth for :8888
//    ALL  /instances/ssh-auth            — forward-auth for /ssh/<id>
// -----------------------------------------------------------

import { Request, Response, Router } from "express";
import jwt, { JwtPayload } from "jsonwebtoken";
import z from "zod";

import { Instances } from "@/controllers/instances.controller";
import { Templates } from "@/controllers/templates.controller";
import { IncusError } from "@/incus";
import { webTarget } from "@/labnet";
import { isAuthenticated } from "@/middleware/auth.middleware";
import { validateRequest } from "@/middleware/zod-validation.middleware";
import { errorStatus } from "@/routes/instances.route";
import { openSession, SessionLimitError } from "@/sessions";
import { SshConnectionConfig } from "@/types/templates";
import { instanceIdParamSchema } from "@/types/validators/instances.zod";
import { logger } from "@/utils/logger";

const router = Router();

// A template's SSH login. The "creatorId"/"userId" placeholders (from V1,
// where they meant the student's own ID) now mean the VM's own account:
// user "user" with the VM's generated password, which is also what a
// template without credentials gets.
export function sshCredentials(cfg: SshConnectionConfig, vmPassword: string): { user: string; password: string } {
    const placeholder = (v: string | undefined) => v === "creatorId" || v === "userId";
    return {
        user: placeholder(cfg.username) || !cfg.username ? "user" : cfg.username,
        password: placeholder(cfg.password) || cfg.password === undefined ? vmPassword : cfg.password,
    };
}

// The web UI's target VM, in the webTargetMachine cookie. Every web VM shares
// the one :8888 origin (there is no wildcard DNS for an origin per VM), so a
// VM's page scripts can set cookies there. The backend signs the target for
// the user who opened it and sends it HttpOnly: a page cannot forge one for
// another VM, read the admin's, or plant its owner's in an admin's browser.
// The audience keeps it from passing as a login token, and the login token
// from passing as this.
const WEB_TARGET = "web-target";

function webTargetCookie(vu_id: string, instanceId: number): string {
    return jwt.sign({ instance: instanceId }, process.env.BACKEND_JWT_SECRET as string, {
        subject: vu_id, audience: WEB_TARGET, expiresIn: "12h",
    });
}

function webTargetId(req: Request): number {
    try {
        const p = jwt.verify(String(req.cookies?.webTargetMachine ?? ""), process.env.BACKEND_JWT_SECRET as string, {
            audience: WEB_TARGET, subject: req.user!.vu_id,
        }) as JwtPayload;
        return Number(p.instance);
    } catch {
        return NaN;
    }
}


// The instance a forward-auth request is about, if the caller may use it and
// it is running: shared by proxy-auth and ssh-auth.
async function proxiedInstance(req: Request, res: Response, id: number) {
    if (!id || Number.isNaN(id)) return void res.status(400).end();
    if (!(await Instances.hasAccessTo(req.user!.vu_id, id))) return void res.status(403).end();
    const instance = await Instances.getById(id);
    if (!instance) return void res.status(404).end();
    if (instance.status !== "running") return void res.status(409).end();
    const template = instance.template_id ? await Templates.getById(instance.template_id) : null;
    return { instance, template };
}


// The connect button: starts the VM (idempotent) and says which kind of
// session its template calls for. The frontend opens it: the console page for
// "console" and "ssh", the :8888 proxy for "web", which also gets the signed
// webTargetMachine cookie (cookies ignore ports, so :8888 receives it).
router.post(
    "/:instanceId/session",
    isAuthenticated,
    validateRequest({ params: instanceIdParamSchema }),
    async (req, res) => {
        const id = parseInt(req.params.instanceId as string, 10);
        if (!(await Instances.hasAccessTo(req.user!.vu_id, id))) {
            return res.status(403).json({ message: "Forbidden" });
        }
        const instance = await Instances.getById(id);
        if (!instance) return res.status(404).json({ message: "Instance not found" });
        const template = instance.template_id ? await Templates.getById(instance.template_id) : null;

        try {
            await Instances.power(id, "start");
        } catch (err) {
            logger.error({ err, instanceId: id }, "Could not start the VM for a session");
            return res.status(errorStatus(err)).json({ message: "Could not start the VM" });
        }
        if (template?.connection_type === "web") {
            res.cookie("webTargetMachine", webTargetCookie(req.user!.vu_id, id), {
                httpOnly: true,
                secure: process.env.NODE_ENV === "production",
                sameSite: "lax",
                path: "/",
            });
        }
        return res.json({ type: template?.connection_type ?? "console" });
    },
);


const consoleBodySchema = z.object({ type: z.enum(["vga", "console"]) }).strict();

// Owner or admin; the VM must be running (Incus has no console otherwise).
// The sid is the only handle to the session, and only its opener can use it.
router.post(
    "/:instanceId/console",
    isAuthenticated,
    validateRequest({ params: instanceIdParamSchema, body: consoleBodySchema }),
    async (req, res) => {
        const vu_id = req.user!.vu_id;
        const id = parseInt(req.params.instanceId as string, 10);
        if (!(await Instances.hasAccessTo(vu_id, id))) {
            return res.status(403).json({ message: "Forbidden" });
        }
        const instance = await Instances.getById(id);
        if (!instance) return res.status(404).json({ message: "Instance not found" });
        if (instance.status !== "running") {
            return res.status(409).json({ message: "The VM is not running" });
        }

        try {
            const sid = await openSession(vu_id, id, req.body.type);
            return res.json({ sid });
        } catch (err) {
            if (err instanceof SessionLimitError) {
                return res.status(429).json({ message: "Too many open consoles; close one first" });
            }
            logger.error({ err, instanceId: id }, "Could not open a console");
            // Incus refuses a console on a VM that stopped since the row was read.
            const status = err instanceof IncusError ? (err.status === 400 ? 409 : 502) : 500;
            return res.status(status).json({ message: "Could not open the console" });
        }
    },
);


// Forward-auth for the web-UI proxy (virtuallab.knf.vu.lt:8888), called by
// Caddy on every proxied request. The target VM is the signed webTargetMachine
// cookie POST /session set; the answer is its address in X-Target-* headers.
// Any non-2xx makes Caddy deny the request. Exempt from the same-origin rule
// (Caddy itself calls it).
router.all("/proxy-auth", isAuthenticated, async (req, res) => {
    const found = await proxiedInstance(req, res, webTargetId(req));
    if (!found) return;
    if (found.template?.connection_type !== "web") return res.status(403).end();

    const { port, protocol } = webTarget(found.template.connection_config);
    res.setHeader("X-Target-Host", `${found.instance.ipv4}:${port}`);
    res.setHeader("X-Target-Proto", protocol);
    return res.status(200).end();
});


// Forward-auth for the browser terminal: the endpoint's handle_path /ssh/*
// asks here before handing ws /ssh/<id> to the ssh-bridge, with the path
// left after the prefix in X-Forwarded-Uri. The answer names the target
// and its login for the bridge, which never sees the caller's cookie.
// Not exempt from the same-origin rule: forward_auth passes the browser's
// Origin and Sec-Fetch-Site through, so a page on :8888 is refused here.
router.all("/ssh-auth", isAuthenticated, async (req, res) => {
    const uri = String(req.headers["x-forwarded-uri"] ?? "");
    const m = /^\/(\d+)(?:\?|$)/.exec(uri);
    const found = await proxiedInstance(req, res, m ? parseInt(m[1], 10) : NaN);
    if (!found) return;
    if (found.template?.connection_type !== "ssh") return res.status(403).end();

    const cfg = (found.template.connection_config ?? {}) as SshConnectionConfig;
    const { user, password } = sshCredentials(cfg, (await Instances.getPassword(found.instance.id)) ?? "");
    res.setHeader("X-Target-Host", `${found.instance.ipv4}:${cfg.port ?? 22}`);
    res.setHeader("X-Target-User", user);
    res.setHeader("X-Target-Password", password);
    return res.status(204).end();
});

export { router as sessionsRouter };
