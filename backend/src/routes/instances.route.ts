// -----------------------------------------------------------
//  [*] Routes — instances: the student-facing VM lifecycle
//
//  Mounted at /instances. Access control is per-instance:
//  owner or admin, checked through Instances.hasAccessTo on
//  every ID route. The big ones are POST / (create, see
//  Instances.createInstance) and POST /:id/session (start
//  the VM, then build whichever connection the template
//  calls for). A VM's address is derived, never looked up.
//
//  The five state-changing sub-routes are POST, not GET. They
//  were GET, which made them reachable from a bare <img> tag —
//  and the VM web-UI proxy serves student-authored content
//  from the same SITE as this API, so SameSite=Strict did not
//  stop it. See same-origin.middleware.ts, which is the actual
//  defence; the verbs are defence in depth.
//
//    GET    /instances                    — own instances
//    GET    /instances/all                — all (admin)
//    ALL    /instances/proxy-auth         — Caddy forward-auth
//    GET    /instances/:instanceId        — one instance, with its VM password
//    POST   /instances                    — create
//    DELETE /instances/:instanceId        — delete
//    PATCH  /instances/:instanceId/expirable — admin toggle
//    POST   /instances/:instanceId/start  — start VM
//    POST   /instances/:instanceId/stop   — stop VM
//    POST   /instances/:instanceId/reboot — reboot VM
//    POST   /instances/:instanceId/session — connection URL
//    POST   /instances/:instanceId/renew  — extend runtime
//    GET    /instances/:instanceId/ip     — the VM's address, as a list
// -----------------------------------------------------------

import {
    Instances,
    InstanceCreateError,
    InstanceNotFoundError,
    InstanceQuotaExceededError,
} from "@/controllers/instances.controller";
import { IncusError } from "@/incus";
import { LabProfiles } from "@/controllers/lab-profiles.controller";
import { Templates } from "@/controllers/templates.controller";
import { Users } from "@/controllers/users.controller";
import { guacamole } from "@/guacamole";
import { isAdmin, isAuthenticated } from "@/middleware/auth.middleware";
import { validateRequest } from "@/middleware/zod-validation.middleware";
import { CreateInstanceDTO } from "@/types/instances";
import { GuacamoleConnectionConfig, SshConnectionConfig } from "@/types/templates";
import {
    createInstanceSchema,
    instanceIdParamSchema,
    setExpirableSchema,
} from "@/types/validators/instances.zod";
import { logger } from "@/utils/logger";
import { metadata } from "@/utils/metadata";
import { randomBytes } from "crypto";
import { Response, Router } from "express";

const router = Router();

// The status an instance operation's error maps to: a refusal the caller can
// act on, a missing instance, Incus failing, or our own bug.
function errorStatus(err: unknown): number {
    if (err instanceof InstanceQuotaExceededError) return 429;
    if (err instanceof InstanceCreateError) return err.status;
    if (err instanceof InstanceNotFoundError) return 404;
    if (err instanceof IncusError) return 502;
    return 500;
}








// -----------------------------------------------------------
// ensureGuacamoleAccount
// -----------------------------------------------------------
//
// Returns the secret this backend uses to log in AS the given
// user, provisioning the Guacamole account if it is missing.
//
// The account's password used to be the user's own vu_id, so
// anyone who could reach Guacamole could sign in as any
// student whose number they knew. It is now a random secret
// held only here.
//
// Rotation is delete-and-recreate because GuacamoleClient has
// no password-change method. That is safe: connection grants
// are re-checked and re-added per session by both callers, so
// recreating the account loses nothing.
//
// Used by:
//   - POST /instances/:instanceId/session — both branches
// -----------------------------------------------------------

async function ensureGuacamoleAccount(userId: string): Promise<string> {
    const [storedSecret, guacUser] = await Promise.all([
        Users.getGuacPassword(userId),
        guacamole.getUser(userId),
    ]);

    // Both present and consistent — nothing to do.
    if (storedSecret && guacUser) return storedSecret;

    const secret = randomBytes(24).toString("base64url");

    // A user with no stored secret still has the old vu_id-derived password on
    // the Guacamole side, so the account has to go before it can be remade.
    // deleteUser swallows 404, so this is safe when the account is simply gone.
    if (guacUser) {
        await guacamole.deleteUser(userId);
    }

    await guacamole.createUser(userId, secret);
    await Users.setGuacPassword(userId, secret);

    logger.info({ userId }, "Provisioned a Guacamole account with a random password");

    return secret;
}








// -----------------------------------------------------------
// GET /instances
// -----------------------------------------------------------
//
// The current user's instances, with their network-group
// and profile columns joined in.
//
// Used by:
//   - Index.tsx, Instances.tsx — the student dashboard
// -----------------------------------------------------------

router.get("/", isAuthenticated, (req, res) => {
    if (!req.user) {
        return res.status(401).json({ message: "Unauthorized" });
    }

    Instances.getAllForUser(req.user.vu_id)
        .then((instances) => res.json(instances))
        .catch((err) => {
            logger.error(
                { err, vu_id: req.user?.vu_id },
                "Error getting instances for user",
            );
            res.status(500).json({ message: "Internal server error" });
        });
});








// -----------------------------------------------------------
// GET /instances/all
// -----------------------------------------------------------
//
// Used by:
//   - admin/AdminInstances.tsx — the all-instances table
// -----------------------------------------------------------

router.get("/all", isAuthenticated, isAdmin, (req, res) => {
    Instances.getAll()
        .then((instances) => res.json(instances))
        .catch((err) => {
            logger.error({ err }, "Error getting all instances");
            res.status(500).json({ message: "Internal server error" });
        });
});








// -----------------------------------------------------------
// ALL /instances/proxy-auth
// -----------------------------------------------------------
//
// Forward-auth endpoint for the web-UI proxy
// (virtuallab.knf.vu.lt:8888). Caddy calls this on every
// proxied request: read the webTargetMachine cookie, verify
// the caller owns that instance, resolve the VM's web-UI
// target, and return it as X-Target-* headers. Any non-2xx
// response makes Caddy deny the request.
//
// NOTE: must be registered before "/:instanceId" so it
// isn't swallowed by it.
//
// Used by:
//   - the Caddy endpoint container's forward_auth block
// -----------------------------------------------------------

router.all("/proxy-auth", isAuthenticated, async (req, res) => {
    if (!req.user?.vu_id) return res.status(401).end();

    const machineId = parseInt(req.cookies?.webTargetMachine, 10);
    if (!machineId || isNaN(machineId)) return res.status(400).end();

    const hasAccess = await Instances.hasAccessTo(req.user.vu_id, machineId);
    if (!hasAccess) return res.status(403).end();

    const instance = await Instances.getById(machineId);
    if (!instance) return res.status(404).end();
    if (instance.status !== "running") return res.status(503).end();

    const template = instance.template_id
        ? await Templates.getById(instance.template_id)
        : null;
    if (template?.connection_type !== "web") return res.status(403).end();

    const cfg = (template.connection_config ?? {}) as Record<string, unknown>;
    const webPort = typeof cfg.port === "number" ? cfg.port : 443;
    const webProto = cfg.protocol === "http" ? "http" : "https";

    res.setHeader("X-Target-Host", `${instance.ipv4}:${webPort}`);
    res.setHeader("X-Target-Proto", webProto);
    return res.status(200).end();
});








// -----------------------------------------------------------
// GET /instances/:instanceId
// -----------------------------------------------------------
//
// The one place the VM's password is served: only here, and
// only to its owner or an admin (hasAccessTo). Lists never
// carry it.
//
// Used by:
//   - Instances.tsx — the instance detail refresh
// -----------------------------------------------------------

router.get(
    "/:instanceId",
    isAuthenticated,
    validateRequest({ params: instanceIdParamSchema }),
    (req, res) => {
        if (!req.user) {
            return res.status(401).json({ message: "Unauthorized" });
        }

        Instances.hasAccessTo(
            req.user.vu_id,
            parseInt(req.params.instanceId as string),
        )
            .then((hasAccess) => {
                if (!hasAccess) {
                    return res.status(403).json({ message: "Forbidden" });
                }

                const id = parseInt(req.params.instanceId as string);
                Promise.all([Instances.getById(id), Instances.getPassword(id)])
                    .then(([instance, vm_password]) => {
                        if (!instance) {
                            res.status(404).json({
                                message: "Instance not found",
                            });
                        } else {
                            res.json({ ...instance, vm_password });
                        }
                    })
                    .catch((err) => {
                        logger.error(
                            {
                                err,
                                vu_id: req.user?.vu_id,
                                instanceId: req.params.instanceId,
                            },
                            "Error getting instance by ID",
                        );
                        res.status(500).json({
                            message: "Internal server error",
                        });
                    });
            })
            .catch((err) => {
                logger.error(
                    {
                        err,
                        vu_id: req.user?.vu_id,
                        instanceId: req.params.instanceId,
                    },
                    "Error checking access to instance",
                );
                res.status(500).json({ message: "Internal server error" });
            });
    },
);








// -----------------------------------------------------------
// POST /instances
// -----------------------------------------------------------
//
// Create: validate the template, profile and limit here,
// then Instances.createInstance does the rest (reservation,
// VM, labnet policy, start) and undoes it on failure.
//
// Used by:
//   - Index.tsx — the create-instance flow
// -----------------------------------------------------------

router.post(
    "/",
    isAuthenticated,
    validateRequest({ body: createInstanceSchema }),
    async (req, res) => {
        const { profile_id, template_id } = req.body as CreateInstanceDTO;

        try {
            if (!req.user) {
                return res.status(401).json({ error: "Unauthorized" });
            }

            const template = await Templates.getById(template_id);
            if (template == null) {
                return res.status(404).json({
                    error: "Template not found",
                });
            }

            const profiles = await LabProfiles.getAll(req.user.role !== "admin");
            const profile = profiles.find(({ id }) => id === profile_id);
            if (!profile) {
                return res.status(404).json({ error: "Lab profile not found" });
            }

            const hasAccess = await Templates.hasAccess(
                req.user.role,
                template_id,
            );
            if (!hasAccess) {
                return res.status(403).json({
                    error: "User does not have access to this template",
                });
            }
            if (!profile.templates.some(({ id }) => id === template_id)) {
                return res.status(409).json({
                    error: "Template is not assigned to the selected lab profile",
                });
            }

            // Fast fail on the per-student VM limit (admins are exempt).
            // NOT the enforcement point: this reads a count that the ~30 s
            // build can invalidate, which is how 20 parallel POSTs used to
            // yield 20 VMs against a limit of 1. createInstance re-checks it
            // inside the reservation transaction, under a per-owner lock, and
            // throws InstanceQuotaExceededError -- caught below. This exists
            // only to reject the common case before any Incus work.
            if (req.user.role !== "admin") {
                const [limit, existing] = await Promise.all([
                    metadata.get<number>("settings.limits.vmPerStudent"),
                    Instances.getAllForUser(req.user.vu_id),
                ]);
                const vmLimit = limit ?? 1;
                if (existing.length >= vmLimit) {
                    return res.status(429).json({
                        error: `VM limit reached (max ${vmLimit} per student)`,
                    });
                }
            }

            const instanceId = await Instances.createInstance(
                req.user.vu_id,
                template,
                profile.id,
                // Admins are exempt, exactly as in the pre-check above.
                req.user.role !== "admin",
            );
            return res.json({ id: instanceId });
        } catch (err) {
            const status = errorStatus(err);
            if (status >= 500) logger.error(err, "Error creating instance:");
            return res.status(status).json({
                error: status === 500 ? "Failed to create instance" : (err as Error).message,
            });
        }
    },
);








// -----------------------------------------------------------
// DELETE /instances/:instanceId
// -----------------------------------------------------------
//
// Used by:
//   - Instances.tsx, admin/AdminInstances.tsx
// -----------------------------------------------------------

router.delete(
    "/:instanceId",
    isAuthenticated,
    validateRequest({ params: instanceIdParamSchema }),
    async (req, res) => {
        if (!req.user?.vu_id)
            return res.status(401).json({ error: "Unauthorized" });

        const instanceId = parseInt(req.params.instanceId as string);
        if (isNaN(instanceId))
            return res.status(400).json({ error: "Invalid instance ID" });

        const hasAccess = await Instances.hasAccessTo(
            req.user.vu_id,
            instanceId,
        );
        if (!hasAccess) return res.status(403).json({ error: "Unauthorized" });

        try {
            await Instances.deleteInstance(instanceId);
            return res.json({ message: "Instance deleted" });
        } catch (err) {
            const status = errorStatus(err);
            if (status === 404) return res.status(404).json({ error: "Instance not found" });
            logger.error({ err, instanceId }, "Error deleting instance");
            return res.status(status).json({ error: "Failed to delete instance" });
        }
    },
);








// -----------------------------------------------------------
// PATCH /instances/:instanceId/expirable
// -----------------------------------------------------------
//
// Used by:
//   - admin/AdminInstances.tsx — the expirable toggle
// -----------------------------------------------------------

router.patch(
    "/:instanceId/expirable",
    isAuthenticated,
    isAdmin,
    validateRequest({
        params: instanceIdParamSchema,
        body: setExpirableSchema,
    }),
    async (req, res) => {
        const instanceId = parseInt(req.params.instanceId as string);
        if (isNaN(instanceId)) {
            return res.status(400).json({ error: "Invalid instance ID" });
        }

        const expirable = req.body?.expirable;
        if (typeof expirable !== "boolean") {
            return res
                .status(400)
                .json({ error: "expirable must be a boolean" });
        }

        const instance = await Instances.getById(instanceId);
        if (!instance) {
            return res.status(404).json({ error: "Instance not found" });
        }

        try {
            await Instances.setExpirable(instanceId, expirable);
            return res.status(200).json({ ok: true });
        } catch (err) {
            logger.error(
                { err, instanceId, expirable },
                "Error setting instance expirable state",
            );
            return res
                .status(500)
                .json({ error: "Failed to update expirable state" });
        }
    },
);








// -----------------------------------------------------------
// POST /instances/:instanceId/start
// POST /instances/:instanceId/stop
// POST /instances/:instanceId/reboot
// -----------------------------------------------------------
//
// The three power buttons — same shape each time: access
// check, then Instances.power, which waits for Incus.
//
// Used by:
//   - Instances.tsx, admin/AdminInstances.tsx
// -----------------------------------------------------------

async function power(res: Response, id: number, action: "start" | "stop" | "reboot") {
    try {
        await Instances.power(id, action);
        return res.status(200).json({ ok: true });
    } catch (err) {
        const status = errorStatus(err);
        if (status !== 404) logger.error({ err, instanceId: id, action }, "Power action failed");
        return res.status(status).json({ error: status === 404 ? "Instance not found" : `Could not ${action} the VM` });
    }
}


router.post(
    "/:instanceId/start",
    isAuthenticated,
    validateRequest({ params: instanceIdParamSchema }),
    async (req, res) => {
        if (!req.user?.vu_id)
            return res.status(401).json({ error: "Unauthorized" });

        const targetInstance = parseInt(req.params.instanceId as string);
        const hasAccess = await Instances.hasAccessTo(
            req.user?.vu_id,
            targetInstance,
        );

        if (!hasAccess) {
            return res.status(400).json({ error: "Unauthorized" });
        }

        return power(res, targetInstance, "start");
    },
);


router.post(
    "/:instanceId/stop",
    isAuthenticated,
    validateRequest({ params: instanceIdParamSchema }),
    async (req, res) => {
        if (!req.user?.vu_id)
            return res.status(401).json({ error: "Unauthorized" });

        const targetInstance = parseInt(req.params.instanceId as string);
        const hasAccess = await Instances.hasAccessTo(
            req.user?.vu_id,
            targetInstance,
        );

        if (!hasAccess) {
            return res.status(400).json({ error: "Unauthorized" });
        }

        return power(res, targetInstance, "stop");
    },
);


router.post(
    "/:instanceId/reboot",
    isAuthenticated,
    validateRequest({ params: instanceIdParamSchema }),
    async (req, res) => {
        if (!req.user?.vu_id)
            return res.status(401).json({ error: "Unauthorized" });

        const targetInstance = parseInt(req.params.instanceId as string);
        const hasAccess = await Instances.hasAccessTo(
            req.user?.vu_id,
            targetInstance,
        );

        if (!hasAccess) {
            return res.status(400).json({ error: "Unauthorized" });
        }

        return power(res, targetInstance, "reboot");
    },
);








// -----------------------------------------------------------
// POST /instances/:instanceId/session
// -----------------------------------------------------------
//
// The connect button. Starts the VM, then branches on the
// template's connection type:
//   web       — answers immediately; the :8888 proxy
//               resolves the IP itself via forward-auth
//   ssh       — Guacamole SSH connection ("<id>-ssh")
//   guacamole — RDP connection (name = instance id),
//               IP-refreshed if the VM moved
// For both Guacamole paths the student's Guacamole account
// is created on demand and granted READ on the connection;
// the answer is a deep-link URL. In a template's connection
// credentials, the "creatorId"/"userId" placeholders mean
// the VM's own account: username "user" stays as written,
// a password placeholder (or none, for RDP) becomes the
// VM's generated password.
//
// Used by:
//   - Instances.tsx / utils/instances.ts — the connect flow
// -----------------------------------------------------------

router.post(
    "/:instanceId/session",
    isAuthenticated,
    validateRequest({ params: instanceIdParamSchema }),
    async (req, res) => {
        if (!req.user?.vu_id)
            return res.status(401).json({ error: "Unauthorized" });

        const userId = req.user?.vu_id;

        const targetInstance = parseInt(req.params.instanceId as string);
        const hasAccess = await Instances.hasAccessTo(userId, targetInstance);

        if (!hasAccess) {
            return res.status(400).json({ error: "Unauthorized" });
        }

        const instance = await Instances.getById(targetInstance);
        if (!instance) {
            return res.status(400).json({ error: "Instance not found" });
        }

        const template = instance.template_id
            ? await Templates.getById(instance.template_id)
            : null;

        const connectionType = template?.connection_type ?? "guacamole";
        const connectionConfig = template?.connection_config ?? {};

        const instanceOwnerId = instance.owner_id;
        const vmPassword = (await Instances.getPassword(instance.id)) ?? undefined;

        // Idempotent: a running VM stays as it is.
        try {
            await Instances.power(instance.id, "start");
        } catch (err) {
            logger.error({ err, instanceId: instance.id }, "Could not start the VM for a session");
            return res.status(errorStatus(err)).json({ error: "Could not start the VM" });
        }

        // web: the :8888 proxy resolves the IP itself via forward-auth, so we can
        // return immediately. The frontend sets the webTargetMachine cookie and
        // opens the proxy.
        if (connectionType === "web") {
            return res.status(200).json({ type: "web" });
        }

        const instanceIp = instance.ipv4;

        if (connectionType === "ssh") {
            const rawConfig = connectionConfig as SshConnectionConfig;
            const isPlaceholder = (v: string | undefined) => v === "creatorId" || v === "userId";
            const username = isPlaceholder(rawConfig.username) ? "user" : (rawConfig.username ?? "user");
            const password = isPlaceholder(rawConfig.password) || rawConfig.password === undefined
                ? vmPassword
                : rawConfig.password;
            const port = rawConfig.port ?? 22;

            // Ensure Guacamole user exists, with a secret we hold
            const guacSecret = await ensureGuacamoleAccount(userId);

            const guacName = `${instance.id}-ssh`;
            let guacConn = await guacamole.getConnectionSummary(guacName);
            if (!guacConn) {
                await guacamole.createSshConnection(instanceIp, guacName, {
                    port,
                    username,
                    password,
                });
                guacConn = await guacamole.getConnectionSummary(guacName);
            } else {
                await guacamole.updateSshConnection(
                    guacName,
                    instanceIp,
                    guacConn.identifier,
                    { port, username, password },
                );
                guacConn = await guacamole.getConnectionSummary(guacName);
            }

            const guacId = guacConn?.identifier!;
            const perms = await guacamole.getUserPerms(userId);
            if (!(guacId in perms.connectionPermissions)) {
                await guacamole.giveUserAccessToMachine(userId, guacId);
            }

            return res.status(200).json({
                type: "guacamole",
                url: await guacamole.getSessionUrl(userId, guacSecret, guacId),
            });
        }

        // Default: guacamole (RDP) — create user only when needed
        const guacSecret = await ensureGuacamoleAccount(userId);

        const isGuacPlaceholder = (v: string | undefined) => v === "creatorId" || v === "userId";
        const guacConfig = connectionConfig as GuacamoleConnectionConfig;
        const guacCredentials = {
            username: isGuacPlaceholder(guacConfig.username) ? "user" : guacConfig.username,
            password: isGuacPlaceholder(guacConfig.password) || guacConfig.password === undefined
                ? vmPassword
                : guacConfig.password,
        };

        // Default: guacamole (RDP)
        const guacName = instance.id.toString();
        let guacConn = await guacamole.getConnectionSummary(guacName);
        if (!guacConn) {
            logger.info(
                {
                    userId: userId,
                    instanceIp: instanceIp,
                    instanceId: guacName,
                    requestId: req.id || null,
                },
                "Creating Guacamole connection",
            );

            await guacamole.createConnection(
                instanceIp,
                instanceOwnerId,
                guacName,
                guacCredentials,
            );
            guacConn = await guacamole.getConnectionSummary(guacName);
        } else {
            const summary = await guacamole.fetchConnectionParams(
                guacConn.identifier,
            );

            if (!summary) {
                logger.error(
                    `Failed to get connection summary by guacName: ${guacName}`,
                );
                return res.status(500).json({ error: "Server error." });
            }

            const guacIp = summary["hostname"];

            if (guacIp != instanceIp) {
                logger.info(
                    {
                        userId: userId,
                        instanceIp: instanceIp,
                        instanceId: guacName,
                        requestId: req.id || null,
                    },
                    "Updating Guacamole connection IP",
                );
            }

            await guacamole.updateConnectionIp(
                guacName,
                instanceOwnerId,
                instanceIp,
                guacConn.identifier,
                guacCredentials,
            );
            guacConn = await guacamole.getConnectionSummary(guacName);
        }

        const guacId = guacConn?.identifier!;
        const perms = await guacamole.getUserPerms(userId);

        if (!(guacId in perms.connectionPermissions)) {
            await guacamole.giveUserAccessToMachine(userId, guacId);
        }

        return res.status(200).json({
            type: "guacamole",
            url: await guacamole.getSessionUrl(userId, guacSecret, guacId),
        });
    },
);








// -----------------------------------------------------------
// POST /instances/:instanceId/renew
// -----------------------------------------------------------
//
// Resets run_until to now + defaultRuntimeHours.
//
// Used by:
//   - Instances.tsx — the renew button
// -----------------------------------------------------------

router.post(
    "/:instanceId/renew",
    isAuthenticated,
    validateRequest({ params: instanceIdParamSchema }),
    async (req, res) => {
        if (!req.user?.vu_id)
            return res.status(401).json({ error: "Unauthorized" });

        const targetInstance = parseInt(req.params.instanceId as string);
        const hasAccess = await Instances.hasAccessTo(
            req.user?.vu_id,
            targetInstance,
        );

        if (!hasAccess) {
            return res.status(400).json({ error: "Unauthorized" });
        }

        const instance = await Instances.getById(targetInstance);
        if (!instance) {
            return res.status(400).json({ error: "Instance not found" });
        }

        const [renewHours, maxHours] = await Promise.all([
            metadata.get<number>("settings.instances.defaultRuntimeHours"),
            metadata.get<number>("settings.limits.maxRuntimeHours"),
        ]);

        // Admins are exempt, as they are from the VM quota. For everyone else
        // the ceiling is absolute: without it this endpoint could be looped to
        // hold a VM indefinitely, defeating the only mechanism that reclaims
        // lab capacity.
        const cap = req.user.role === "admin" ? null : (maxHours ?? 24);

        await Instances.updateRuntimeHours(
            instance.id,
            renewHours ?? 3,
            cap,
        );

        const refreshed = await Instances.getById(instance.id);
        return res.status(200).json({
            ok: true,
            run_until: refreshed?.run_until ?? null,
        });
    },
);








// -----------------------------------------------------------
// GET /instances/:instanceId/ip
// -----------------------------------------------------------
//
// The VM's address, as a one-element list (the shape the
// frontend has always read). It is derived from the group's
// slot and the instance's host number, so it is known
// before the VM boots.
//
// Used by:
//   - Instances.tsx — the IP display
// -----------------------------------------------------------

router.get(
    "/:instanceId/ip",
    isAuthenticated,
    validateRequest({ params: instanceIdParamSchema }),
    async (req, res) => {
        if (!req.user?.vu_id)
            return res.status(401).json({ error: "Unauthorized" });

        const targetInstance = parseInt(req.params.instanceId as string);
        const hasAccess = await Instances.hasAccessTo(
            req.user?.vu_id,
            targetInstance,
        );

        if (!hasAccess) {
            return res.status(400).json({ error: "Unauthorized" });
        }

        const instance = await Instances.getById(targetInstance);
        if (!instance) {
            return res.status(400).json({ error: "Instance not found" });
        }

        return res.status(200).json([instance.ipv4]);
    },
);








export { router as instancesRouter };
