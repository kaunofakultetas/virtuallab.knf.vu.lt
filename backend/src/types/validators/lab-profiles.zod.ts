// -----------------------------------------------------------
//  [*] Validators — lab profile request schemas
//
//  The domain rule is the strict one: hostnames only — no
//  scheme, path, port or trailing dot — lowercased and
//  deduplicated, because these lines end up verbatim in the
//  Gateway's Squid allowlist.
//
//  Used by:
//    - lab-profiles.route.ts
// -----------------------------------------------------------

import z from "zod";
import { MAX_DOMAINS } from "@/network/policy";

// RFC-ish hostname: dot-separated labels, 253 chars max, last label
// starts with a letter (rejects bare IPs).
const domainNamePattern = /^(?=.{1,253}$)(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/;

export const allowedWebDomainSchema = z.object({
    domain: z
        .string()
        .trim()
        .toLowerCase()
        .refine((domain) => domainNamePattern.test(domain), {
            message: "domain must be a hostname without a scheme, path, port, or trailing dot",
        }),
    include_subdomains: z.boolean().default(true),
});

// Shared between create and update so the two can never drift apart.
const profileFields = {
    name: z.string().trim().min(1).max(255),
    description: z.string().trim().max(5000).optional(),
    allow_same_group: z.boolean().optional().default(true),
    allow_spoofing: z.boolean().optional().default(false),
    domains: z
        .array(allowedWebDomainSchema)
        .max(MAX_DOMAINS)
        .refine(
            (domains) =>
                new Set(domains.map(({ domain }) => domain)).size ===
                domains.length,
            { message: "domains must be unique" },
        )
        .optional()
        .default([]),
    template_ids: z
        .array(z.number().int().positive())
        .max(500)
        .refine((ids) => new Set(ids).size === ids.length, {
            message: "template_ids must be unique",
        })
        .optional()
        .default([]),
};

// POST /lab-profiles
export const createLabProfileSchema = z.object(profileFields);

// PATCH /lab-profiles/:id — everything optional, but not all absent
export const updateLabProfileSchema = z
    .object({
        name: profileFields.name.optional(),
        description: profileFields.description,
        allow_same_group: z.boolean().optional(),
        allow_spoofing: z.boolean().optional(),
        domains: profileFields.domains.optional(),
        template_ids: profileFields.template_ids.optional(),
    })
    .refine((data) => Object.keys(data).length > 0, {
        message: "At least one field must be provided for update",
    });

// :id route param
export const labProfileParamsSchema = z.object({
    id: z.string().regex(/^\d+$/, "id must be a positive integer"),
});
