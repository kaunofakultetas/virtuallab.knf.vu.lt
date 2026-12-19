// -----------------------------------------------------------
//  [*] Routes — sessions: how a browser reaches a VM
//
//  Mounted at /instances, beside instances.route.ts. A
//  screen or serial console is opened here and then streamed
//  over a websocket that sessions.ts checks and pipes.
//
//    POST /instances/:instanceId/console — {type: "vga"|"console"} → {sid}
// -----------------------------------------------------------

import { Router } from "express";
import z from "zod";

import { Instances } from "@/controllers/instances.controller";
import { IncusError } from "@/incus";
import { isAuthenticated } from "@/middleware/auth.middleware";
import { validateRequest } from "@/middleware/zod-validation.middleware";
import { openSession, SessionLimitError } from "@/sessions";
import { instanceIdParamSchema } from "@/types/validators/instances.zod";
import { logger } from "@/utils/logger";

const router = Router();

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

export { router as sessionsRouter };
