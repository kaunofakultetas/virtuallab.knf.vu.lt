// -----------------------------------------------------------
//  [*] Routes — templates
//
//  Mounted at /templates. Listing is role-aware; the rest is
//  admin CRUD plus a validation probe that checks the
//  template's image is on the Incus host.
//
//    GET    /templates              — list (role-filtered)
//    GET    /templates/images       — the host's VM images (admin)
//    GET    /templates/:id          — one template (admin)
//    POST   /templates              — create (admin)
//    DELETE /templates/:id          — delete (admin)
//    PATCH  /templates/:id          — update (admin)
//    GET    /templates/:id/validate — Incus-side check
// -----------------------------------------------------------

import { Instances } from "@/controllers/instances.controller";
import { Templates } from "@/controllers/templates.controller";
import { isAdmin, isAuthenticated } from "@/middleware/auth.middleware";
import { validateRequest } from "@/middleware/zod-validation.middleware";
import { incus } from "@/incus";
import { CreateTemplateDTO, UpdateTemplateDTO } from "@/types/templates";
import {
    createTemplateSchema,
    templateDeleteParamsSchema,
    templateParamsSchema,
    templateValidateParamsSchema,
    updateTemplateSchema,
} from "@/types/validators/templates.zod";
import { logger } from "@/utils/logger";
import { Router } from "express";

const router = Router();








// -----------------------------------------------------------
// GET /templates
// -----------------------------------------------------------
//
// Admins get every template, students only the
// visible_to_students ones.
//
// Used by:
//   - Index.tsx — the student create flow
//   - admin/Templates.tsx, admin/AdminInstances.tsx,
//     admin/LabProfiles.tsx
// -----------------------------------------------------------

router.get("/", isAuthenticated, (req, res) => {
    if (req.user?.role === "admin") {
        Templates.getAll()
            .then((templates) => res.json(templates))
            .catch((err) => {
                logger.error(err, "Error fetching templates:");
                res.status(500).json({ error: "Failed to fetch templates" });
            });
    } else {
        Templates.getStudentTemplates()
            .then((templates) => res.json(templates))
            .catch((err) => {
                logger.error(err, "Error fetching templates:");
                res.status(500).json({ error: "Failed to fetch templates" });
            });
    }
});








// -----------------------------------------------------------
// GET /templates/images
// -----------------------------------------------------------
//
// The VM images on the Incus host, for the template form's
// image picker: one row per alias. firmware "legacy-bios"
// means the VM boots SeaBIOS (images saved from Proxmox).
// Registered before /:id so it is not taken for an id.
//
// Used by:
//   - components/templates/TemplateFormDialog.tsx
// -----------------------------------------------------------

router.get("/images", isAuthenticated, isAdmin, async (_req, res) => {
    try {
        const images = await incus().listImages();
        return res.json(images.flatMap((i) => i.aliases.map((a) => ({
            alias: a.name,
            description: i.properties?.description ?? a.description ?? "",
            firmware: i.properties?.firmware ?? null,
            size: i.size,
        }))));
    } catch (err) {
        logger.error({ err }, "Could not list Incus images");
        return res.status(502).json({ error: "Could not list the Incus images" });
    }
});








// -----------------------------------------------------------
// GET /templates/:id
// -----------------------------------------------------------
//
// Used by:
//   - admin/TemplateDetails.tsx
// -----------------------------------------------------------

router.get(
    "/:id",
    isAuthenticated,
    isAdmin,
    validateRequest({ params: templateParamsSchema }),
    (req, res) => {
        const idAsString = Array.isArray(req.params.id)
            ? req.params.id[0]
            : req.params.id;

        Templates.getById(parseInt(idAsString))
            .then((template) => {
                if (!template) {
                    res.status(404).json({ error: "Template not found" });
                } else {
                    res.json(template);
                }
            })
            .catch((err) => {
                logger.error(err, "Error fetching template:");
                res.status(500).json({ error: "Failed to fetch template" });
            });
    },
);








// -----------------------------------------------------------
// POST /templates
// -----------------------------------------------------------
//
// Several templates may share an image (with different
// connection settings). The optional fields pass straight
// through to Templates.create, which supplies the defaults.
//
// Used by:
//   - admin/Templates.tsx — the create dialog
// -----------------------------------------------------------

router.post(
    "/",
    isAuthenticated,
    isAdmin,
    validateRequest({ body: createTemplateSchema }),
    async (req, res) => {
        const {
            type,
            name,
            description,
            image,
            cpu,
            memory_mib,
            connection_type,
            connection_config,
        } = req.body as CreateTemplateDTO;

        try {
            const template = await Templates.create({
                type,
                name,
                description,
                image,
                cpu,
                memory_mib,
                connection_type,
                connection_config,
            });
            return res.status(201).json(template);
        } catch (err) {
            logger.error(err, "Error creating template:");
            return res.status(500).json({ error: "Failed to create template" });
        }
    },
);








// -----------------------------------------------------------
// DELETE /templates/:id
// -----------------------------------------------------------
//
// Used by:
//   - admin/Templates.tsx — the delete button
// -----------------------------------------------------------

router.delete(
    "/:id",
    isAuthenticated,
    isAdmin,
    validateRequest({ params: templateDeleteParamsSchema }),
    (req, res) => {
        const idAsString = Array.isArray(req.params.id)
            ? req.params.id[0]
            : req.params.id;
        const id = parseInt(idAsString);

        Templates.delete(id)
            .then(() => res.status(204).send())
            .catch(async (err) => {
                // 23503 = foreign-key violation. instances.template_id is
                // ON DELETE RESTRICT, so a template still backing live VMs
                // cannot be removed -- deleting it used to null those rows out
                // and let the drift reconciler rewrite their firewalls to RDP.
                // Tell the admin what is holding it rather than answering 500.
                if ((err as { code?: string }).code === "23503") {
                    const dependants = await Instances.countByTemplate(id).catch(
                        () => null,
                    );
                    return res.status(409).json({
                        error: "Template is still in use",
                        message:
                            dependants === null
                                ? "Instances created from this template still exist. Delete them first."
                                : `${dependants} instance(s) created from this template still exist. Delete them first.`,
                    });
                }
                logger.error(err, "Error deleting template:");
                return res
                    .status(500)
                    .json({ error: "Failed to delete template" });
            });
    },
);








// -----------------------------------------------------------
// PATCH /templates/:id
// -----------------------------------------------------------
//
// Used by:
//   - admin/Templates.tsx, admin/TemplateDetails.tsx
// -----------------------------------------------------------

router.patch(
    "/:id",
    isAuthenticated,
    isAdmin,
    validateRequest({
        params: templateParamsSchema,
        body: updateTemplateSchema,
    }),
    (req, res) => {
        const idAsString = Array.isArray(req.params.id)
            ? req.params.id[0]
            : req.params.id;
        const id = parseInt(idAsString);
        const updates = req.body as UpdateTemplateDTO;

        Templates.update(id, updates)
            .then((updatedTemplate) => res.json(updatedTemplate))
            .catch((err) => {
                logger.error(err, "Error updating template:");
                res.status(500).json({ error: "Failed to update template" });
            });
    },
);








// -----------------------------------------------------------
// GET /templates/:id/validate
// -----------------------------------------------------------
//
// Checks that the template's image alias exists on the
// Incus host (404 otherwise). An image without
// properties.firmware boots UEFI with Secure Boot, which the
// templates saved from Proxmox cannot: that is a warning.
//
// Used by:
//   - admin/Templates.tsx / TemplateDetails.tsx — the
//     validate action
// -----------------------------------------------------------

router.get(
    "/:id/validate",
    isAuthenticated,
    isAdmin,
    validateRequest({ params: templateValidateParamsSchema }),
    async (req, res) => {
        const idAsString = Array.isArray(req.params.id)
            ? req.params.id[0]
            : req.params.id;
        const id = parseInt(idAsString);

        try {
            const template = await Templates.getById(id);
            if (!template) {
                return res.status(404).json({ error: "Template not found" });
            }
            const image = (await incus().listImages()).find((i) =>
                i.aliases.some((a) => a.name === template.image),
            );
            if (!image) {
                return res.status(404).json({
                    error: "Template image not found",
                    message: `No VM image with the alias '${template.image}' is on the Incus host. Import it, or change the template's image.`,
                    code: "INCUS_IMAGE_NOT_FOUND",
                });
            }
            const warnings: string[] = [];
            if (!image.properties?.firmware) {
                warnings.push("The image has no firmware property, so VMs boot UEFI with Secure Boot");
            }
            return res.json({ valid: true, warnings });
        } catch (err) {
            logger.error(err, "Error validating template:");
            return res.status(502).json({
                error: "Incus validation failed",
                message: err instanceof Error ? err.message : "Incus returned an unexpected error.",
                code: "INCUS_VALIDATION_FAILED",
            });
        }
    },
);








export { router as templatesRouter };
