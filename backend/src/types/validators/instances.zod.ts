// -----------------------------------------------------------
//  [*] Validators — instance request schemas
//
//  Used by:
//    - instances.route.ts — create body, :instanceId params,
//      the expirable toggle, and the template-building bodies
//      (from-iso, save-as-template)
// -----------------------------------------------------------

import z from "zod";

// POST /instances — .strict() so an unexpected field is an error, not noise
export const createInstanceSchema = z
    .object({
        profile_id: z.number().int().positive("profile_id must be a positive integer"),
        template_id: z
            .number()
            .int()
            .positive("template_id must be a positive integer"),
    })
    .strict();

// :instanceId route param — a string of digits, because params always
// arrive as strings
export const instanceIdParamSchema = z.object({
    instanceId: z
        .string()
        .min(1, "instanceId is required")
        .regex(/^\d+$/, "instanceId must be a positive integer"),
});

// PATCH .../expirable
export const setExpirableSchema = z.object({
    expirable: z.boolean(),
});

// Incus names: an ISO volume, an image alias (scripts/import-iso.sh,
// import-template.sh use the same rule).
const incusName = z.string().regex(/^[a-z0-9][a-z0-9-]{0,62}$/, "lowercase letters, digits and dashes");

// POST /instances/from-iso — an empty VM that boots installer ISOs
export const createFromIsoSchema = z
    .object({
        profile_id: z.number().int().positive(),
        name: z.string().trim().min(1).max(255),
        iso: incusName,
        second_iso: incusName.optional(),
        cpu: z.number().int().min(1).max(64),
        memory_mib: z.number().int().min(256).max(262144),
        disk_gib: z.number().int().min(1).max(2048),
        firmware: z.enum(["uefi", "uefi-no-secureboot", "legacy-bios"]),
    })
    .strict();

// POST /instances/:instanceId/save-as-template
export const saveAsTemplateSchema = z
    .object({
        alias: incusName,
        name: z.string().trim().min(1).max(255),
        connection_type: z.enum(["console", "ssh", "web"]).optional(),
        connection_config: z.record(z.string(), z.unknown()).optional(),
    })
    .strict();
