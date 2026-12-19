// -----------------------------------------------------------
//  [*] Validators — template request schemas
//
//  connection_config is deliberately loose (any string-keyed
//  record): its real shape depends on connection_type, and
//  the union lives in types/templates.ts — the route only
//  guarantees "an object".
//
//  Used by:
//    - templates.route.ts
// -----------------------------------------------------------

import z from "zod";

// Template IDs travel as digit strings (route params).
export const templateIdSchema = z
    .string()
    .min(1, "template_id is required")
    .regex(/^\d+$/, "template_id must be digits only");

export const templateTypeSchema = z.enum(["student_vm", "lab_vm"]);

export const connectionTypeSchema = z.enum(["guacamole", "ssh", "web"]);

// An Incus image alias.
const imageSchema = z.string().min(1, "image is required").max(255);
const cpuSchema = z.number().int().min(1).max(64);
const memorySchema = z.number().int().min(256).max(262144);

export const templateParamsSchema = z.object({
    id: templateIdSchema,
});

const connectionConfigSchema = z.record(z.string(), z.unknown()).optional();

// POST /templates
export const createTemplateSchema = z.object({
    type: templateTypeSchema,
    name: z.string().min(1, "name is required"),
    image: imageSchema,
    cpu: cpuSchema.optional(),
    memory_mib: memorySchema.optional(),
    description: z.string().optional(),
    connection_type: connectionTypeSchema.optional().default("guacamole"),
    connection_config: connectionConfigSchema,
});

// PATCH /templates/:id — everything optional, but not all absent
export const updateTemplateSchema = z
    .object({
        type: templateTypeSchema.optional(),
        name: z.string().min(1, "name is required").optional(),
        image: imageSchema.optional(),
        cpu: cpuSchema.optional(),
        memory_mib: memorySchema.optional(),
        description: z.string().optional(),
        visible_to_students: z.boolean().optional(),
        connection_type: connectionTypeSchema.optional(),
        connection_config: connectionConfigSchema,
    })
    .refine((data) => Object.keys(data).length > 0, {
        message: "At least one field must be provided for update",
    });

export const templateDeleteParamsSchema = z.object({
    id: templateIdSchema,
});

export const templateValidateParamsSchema = z.object({
    id: templateIdSchema,
});
