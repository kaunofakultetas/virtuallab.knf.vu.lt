// -----------------------------------------------------------
//  [*] Routes — network: groups and network policy admin
//
//  Mounted at /network, admin-only throughout. Groups are
//  created and removed with their VMs; what admins edit is
//  the policy labnet enforces: each profile's allowed web
//  domains and the peerings between groups.
//
//    GET    /network/groups                       — groups
//    GET    /network/profiles/:profileId/domains  — list
//    POST   /network/profiles/:profileId/domains  — add
//    DELETE /network/profiles/:pid/domains/:domain — remove
//    GET    /network/peerings                     — list
//    POST   /network/peerings                     — add
//    DELETE /network/peerings/:aId/:bId           — remove
//
//  Used by:
//    - admin/Network.tsx — everything here
// -----------------------------------------------------------

import { isAdmin, isAuthenticated } from "@/middleware/auth.middleware";
import { syncLabnet } from "@/labnet";
import {
    addAllowedDomain,
    addGroupPeering,
    allowedDomainSchema,
    DomainLimitError,
    listAllowedDomains,
    listGroupPeerings,
    listGroups,
    NetworkPolicyError,
    removeAllowedDomain,
    removeGroupPeering,
} from "@/network/policy";
import { logger } from "@/utils/logger";
import { Router } from "express";
import { z } from "zod";

const router = Router();
const profileIdSchema = z.coerce.number().int().positive();








// -----------------------------------------------------------
// GET /network/groups
// -----------------------------------------------------------
//
// Used by:
//   - admin/Network.tsx — the groups table
// -----------------------------------------------------------

router.get("/groups", isAuthenticated, isAdmin, async (_req, res) => {
    try {
        return res.json(await listGroups());
    } catch (error) {
        logger.error(error, "Error listing network groups");
        return res.status(500).json({ error: "Failed to list network groups" });
    }
});








// -----------------------------------------------------------
// Policy administration — allowed domains and peerings
// -----------------------------------------------------------
//
// Each write is pushed to labnet before the answer (policy.ts
// requests a sync; a removal waits for it), so a revoked
// domain or peering stops working within the request.
// -----------------------------------------------------------

const peeringBodySchema = z.object({
    group_a_id: z.number().int().positive(),
    group_b_id: z.number().int().positive(),
}).strict();








// -----------------------------------------------------------
// GET /network/profiles/:profileId/domains
// -----------------------------------------------------------
//
// Used by:
//   - admin/Network.tsx — the domain list per profile
// -----------------------------------------------------------

router.get("/profiles/:profileId/domains", isAuthenticated, isAdmin, async (req, res) => {
    const profileId = profileIdSchema.safeParse(req.params.profileId);
    if (!profileId.success) return res.status(400).json({ error: "Invalid profile ID" });
    try {
        return res.json(await listAllowedDomains(profileId.data));
    } catch (error) {
        logger.error(error, "Error listing allowed web domains");
        return res.status(500).json({ error: "Failed to list allowed web domains" });
    }
});








// -----------------------------------------------------------
// POST /network/profiles/:profileId/domains
// -----------------------------------------------------------
//
// Used by:
//   - admin/Network.tsx — the add-domain form
// -----------------------------------------------------------

router.post("/profiles/:profileId/domains", isAuthenticated, isAdmin, async (req, res) => {
    const profileId = profileIdSchema.safeParse(req.params.profileId);
    if (!profileId.success) return res.status(400).json({ error: "Invalid profile ID" });
    const parsed = allowedDomainSchema.safeParse(req.body);
    if (!parsed.success) {
        // Rejected here: a scheme, port or wildcard would either widen the
        // allowlist or make labnet refuse the whole policy.
        return res.status(400).json({
            error: "Invalid domain",
            details: parsed.error.issues,
        });
    }
    try {
        return res.status(201).json(await addAllowedDomain(profileId.data, parsed.data));
    } catch (error) {
        if (error instanceof DomainLimitError) return res.status(409).json({ error: error.message });
        // 23503 = foreign-key violation — the profile does not exist.
        if ((error as { code?: string }).code === "23503") {
            return res.status(404).json({ error: "Lab profile not found" });
        }
        logger.error(error, "Error adding an allowed web domain");
        return res.status(500).json({ error: "Failed to add the allowed web domain" });
    }
});








// -----------------------------------------------------------
// DELETE /network/profiles/:profileId/domains/:domain
// -----------------------------------------------------------
//
// Used by:
//   - admin/Network.tsx — the domain delete button
// -----------------------------------------------------------

router.delete("/profiles/:profileId/domains/:domain", isAuthenticated, isAdmin, async (req, res) => {
    const profileId = profileIdSchema.safeParse(req.params.profileId);
    if (!profileId.success) return res.status(400).json({ error: "Invalid profile ID" });
    const domain = Array.isArray(req.params.domain) ? req.params.domain[0] : req.params.domain;
    try {
        const removed = await removeAllowedDomain(profileId.data, String(domain));
        if (!removed) return res.status(404).json({ error: "Allowed web domain not found" });
        // A revocation is enforced before the answer, not at the next tick.
        await syncLabnet().catch((err) => logger.error(err, "labnet sync after a revocation failed; the tick retries"));
        return res.status(200).json({ removed: true });
    } catch (error) {
        logger.error(error, "Error removing an allowed web domain");
        return res.status(500).json({ error: "Failed to remove the allowed web domain" });
    }
});








// -----------------------------------------------------------
// GET /network/peerings
// -----------------------------------------------------------
//
// Used by:
//   - admin/Network.tsx — the peerings table
// -----------------------------------------------------------

router.get("/peerings", isAuthenticated, isAdmin, async (_req, res) => {
    try {
        return res.json(await listGroupPeerings());
    } catch (error) {
        logger.error(error, "Error listing group peerings");
        return res.status(500).json({ error: "Failed to list group peerings" });
    }
});








// -----------------------------------------------------------
// POST /network/peerings
// -----------------------------------------------------------
//
// Used by:
//   - admin/Network.tsx — the add-peering form
// -----------------------------------------------------------

router.post("/peerings", isAuthenticated, isAdmin, async (req, res) => {
    const parsed = peeringBodySchema.safeParse(req.body);
    if (!parsed.success) {
        return res.status(400).json({ error: "Invalid peering", details: parsed.error.issues });
    }
    try {
        return res.status(201).json(
            await addGroupPeering(parsed.data.group_a_id, parsed.data.group_b_id),
        );
    } catch (error) {
        if (error instanceof NetworkPolicyError) {
            return res.status(400).json({ error: error.message });
        }
        // 23503 = foreign-key violation — a named group does not exist.
        if ((error as { code?: string }).code === "23503") {
            return res.status(404).json({ error: "One or both network groups do not exist" });
        }
        logger.error(error, "Error adding a group peering");
        return res.status(500).json({ error: "Failed to add the group peering" });
    }
});








// -----------------------------------------------------------
// DELETE /network/peerings/:groupAId/:groupBId
// -----------------------------------------------------------
//
// Used by:
//   - admin/Network.tsx — the peering delete button
// -----------------------------------------------------------

router.delete("/peerings/:groupAId/:groupBId", isAuthenticated, isAdmin, async (req, res) => {
    const a = profileIdSchema.safeParse(req.params.groupAId);
    const b = profileIdSchema.safeParse(req.params.groupBId);
    if (!a.success || !b.success) {
        return res.status(400).json({ error: "Invalid network group ID" });
    }
    try {
        const removed = await removeGroupPeering(a.data, b.data);
        if (!removed) return res.status(404).json({ error: "Group peering not found" });
        // A revocation is enforced before the answer, not at the next tick.
        await syncLabnet().catch((err) => logger.error(err, "labnet sync after a revocation failed; the tick retries"));
        return res.status(200).json({ removed: true });
    } catch (error) {
        if (error instanceof NetworkPolicyError) {
            return res.status(400).json({ error: error.message });
        }
        logger.error(error, "Error removing a group peering");
        return res.status(500).json({ error: "Failed to remove the group peering" });
    }
});








export { router as networkRouter };
