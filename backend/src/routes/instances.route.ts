// -----------------------------------------------------------
//  [*] Routes — instances: the student-facing VM lifecycle
//
//  Mounted at /instances. Access control is per-instance:
//  owner or admin, checked through Instances.hasAccessTo on
//  every ID route. The big one is POST / (create, see
//  Instances.createInstance). How a browser reaches a VM
//  (sessions, consoles, the proxies' forward-auth) is
//  sessions.route.ts, on the same mount. A VM's address is
//  derived, never looked up.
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
//    GET    /instances/:instanceId        — one instance, with its VM password
//    POST   /instances                    — create
//    DELETE /instances/:instanceId        — delete
//    PATCH  /instances/:instanceId/expirable — admin toggle
//    POST   /instances/:instanceId/start  — start VM
//    POST   /instances/:instanceId/stop   — stop VM
//    POST   /instances/:instanceId/reboot — reboot VM
//    POST   /instances/:instanceId/renew  — extend runtime
//    GET    /instances/:instanceId/ip     — the VM's address, as a list
//    GET    /instances/:instanceId/traffic — labnet's log for its port (admin)
//    GET    /instances/isos               — installer ISOs on the host (admin)
//    POST   /instances/from-iso           — an empty VM booting an ISO (admin)
//    POST   /instances/:instanceId/save-as-template — publish as a template (admin)
// -----------------------------------------------------------

import {
    Instances,
    InstanceCreateError,
    InstanceNotFoundError,
    InstanceQuotaExceededError,
} from "@/controllers/instances.controller";
import { incus, IncusError } from "@/incus";
import { LabnetUnavailableError, portLog, tapName } from "@/labnet";
import { LabProfiles } from "@/controllers/lab-profiles.controller";
import { Templates } from "@/controllers/templates.controller";
import { isAdmin, isAuthenticated } from "@/middleware/auth.middleware";
import { validateRequest } from "@/middleware/zod-validation.middleware";
import { CreateInstanceDTO } from "@/types/instances";
import {
    createFromIsoSchema,
    createInstanceSchema,
    instanceIdParamSchema,
    saveAsTemplateSchema,
    setExpirableSchema,
} from "@/types/validators/instances.zod";
import { logger } from "@/utils/logger";
import { metadata } from "@/utils/metadata";
import { Response, Router } from "express";

const router = Router();

// The status an instance operation's error maps to: a refusal the caller can
// act on, a missing instance, Incus failing, or our own bug.
export function errorStatus(err: unknown): number {
    if (err instanceof InstanceQuotaExceededError) return 429;
    if (err instanceof InstanceCreateError) return err.status;
    if (err instanceof InstanceNotFoundError) return 404;
    if (err instanceof IncusError) return 502;
    return 500;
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
// GET /instances/isos, POST /instances/from-iso
// -----------------------------------------------------------
//
// Building a template for a new OS: an admin picks an
// installer ISO that is on the host (scripts/import-iso.sh)
// and gets an empty VM that boots it, installs through the
// console, then saves the VM as a template (below). Before
// /:instanceId, which would otherwise take "isos" as an id.
//
// Used by:
//   - admin/AdminInstances.tsx — the "New VM from ISO" dialog
// -----------------------------------------------------------

router.get("/isos", isAuthenticated, isAdmin, async (_req, res) => {
    try {
        return res.json(await incus().listIsos());
    } catch (err) {
        logger.error(err, "Error listing ISOs:");
        return res.status(502).json({ error: "Could not list the host's ISOs" });
    }
});

router.post(
    "/from-iso",
    isAuthenticated,
    isAdmin,
    validateRequest({ body: createFromIsoSchema }),
    async (req, res) => {
        const { profile_id, ...spec } = req.body;
        try {
            if (!(await LabProfiles.getById(profile_id))) {
                return res.status(404).json({ error: "Lab profile not found" });
            }
            return res.json({ id: await Instances.createFromIso(req.user!.vu_id, spec, profile_id) });
        } catch (err) {
            const status = errorStatus(err);
            if (status >= 500) logger.error(err, "Error creating a VM from an ISO:");
            return res.status(status).json({
                error: status === 500 ? "Failed to create the VM" : (err as Error).message,
            });
        }
    },
);








// -----------------------------------------------------------
// POST /instances/:instanceId/save-as-template
// -----------------------------------------------------------
//
// Stops the VM and publishes its disk as a new image with a
// template for it (hidden from students, like any new
// template). Answers 202 once the publish has started: it
// takes minutes, and the instance's stopped_reason says how
// it went.
//
// Used by:
//   - admin/AdminInstances.tsx — "Save as template"
// -----------------------------------------------------------

router.post(
    "/:instanceId/save-as-template",
    isAuthenticated,
    isAdmin,
    validateRequest({ params: instanceIdParamSchema, body: saveAsTemplateSchema }),
    async (req, res) => {
        try {
            await Instances.saveAsTemplate(parseInt(req.params.instanceId as string, 10), req.body);
            return res.status(202).json({ message: "Saving as a template" });
        } catch (err) {
            const status = errorStatus(err);
            if (status >= 500) logger.error(err, "Error saving a VM as a template:");
            return res.status(status).json({
                error: status === 500 ? "Failed to save the VM as a template" : (err as Error).message,
            });
        }
    },
);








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
                Promise.all([Instances.getById(id), Instances.getLogin(id)])
                    .then(([instance, vm_login]) => {
                        if (!instance) {
                            res.status(404).json({
                                message: "Instance not found",
                            });
                        } else {
                            res.json({ ...instance, vm_login });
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








// -----------------------------------------------------------
// GET /instances/:instanceId/traffic
// -----------------------------------------------------------
//
// What labnet decided for the VM's port: its recent drops and
// allowed proxied connections, and the flows the VM started,
// as labnet sends them. 404 when labnet has no such port (the
// VM is not running), 503 when labnet cannot answer.
//
// Used by:
//   - admin/TrafficDialog.tsx
// -----------------------------------------------------------

router.get(
    "/:instanceId/traffic",
    isAuthenticated,
    isAdmin,
    validateRequest({ params: instanceIdParamSchema }),
    async (req, res) => {
        const id = parseInt(req.params.instanceId as string, 10);
        try {
            const log = await portLog(tapName(id));
            if (log === null) return res.status(404).json({ message: "labnet has no port for this VM; is it running?" });
            return res.json(log);
        } catch (err) {
            if (err instanceof LabnetUnavailableError) {
                return res.status(503).json({ message: err.message });
            }
            logger.error({ err, instanceId: id }, "Could not read the VM's traffic");
            return res.status(500).json({ message: "Could not read the VM's traffic" });
        }
    },
);








export { router as instancesRouter };
