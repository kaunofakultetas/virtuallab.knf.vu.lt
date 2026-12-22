// -----------------------------------------------------------
//  [*] Network — policy tables: allowed domains, peerings
//
//  Administration of the two policy inputs that are not
//  derived from anything: which web domains a profile may
//  reach, and which groups may talk to each other; plus the
//  admin listing of groups.
//
//  The lab-profile form, which replaces a profile's whole
//  domain list, validates in lab-profiles.zod.ts with the
//  same cap (MAX_DOMAINS). Every change requests a labnet sync.
//
//  Used by:
//    - network.route.ts — the network admin endpoints
//    - test/network-policy.test.ts
// -----------------------------------------------------------

import { pool } from "@/utils/db";
import { requestSync } from "@/labnet";
import { z } from "zod";

export class NetworkPolicyError extends Error {}

// labnet refuses a policy with more allowed domains in one group than this
// (labnet/policy.go maxDomains): the WHOLE policy, so one profile over it
// would stop every policy change from reaching the network.
export const MAX_DOMAINS = 500;

export class DomainLimitError extends Error {}








// -----------------------------------------------------------
// domainSchema / allowedDomainSchema
// -----------------------------------------------------------
//
// A hostname, not a URL and not a pattern.
//
// labnet matches these against a connection's TLS server
// name or HTTP Host, so anything carrying a scheme, a path,
// a port or a wildcard would either widen the allowlist or
// make labnet refuse the whole policy — after the push,
// where it is expensive to discover. Matches the database
// CHECK constraints rather than restating them loosely.
//
// Used by:
//   - network.route.ts — validating POST bodies
//   - addAllowedDomain (below)
// -----------------------------------------------------------

export const domainSchema = z
    .string()
    .min(1)
    .max(253)
    .transform((value) => value.trim().toLowerCase())
    .refine((value) => !/[/:\s]/.test(value), "A domain carries no scheme, port or path")
    .refine((value) => !value.startsWith(".") && !value.endsWith("."), "No leading or trailing dot")
    .refine((value) => !value.includes("*"), "Wildcards are expressed by include_subdomains")
    .refine(
        // labnet's rule (labnet/policy.go validName), stricter on the last
        // label: an IP address is not a domain, and one labnet refuses would
        // make it refuse the whole policy.
        (value) => /^(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(value),
        "Not a valid domain name",
    );

export const allowedDomainSchema = z.object({
    domain: domainSchema,
    include_subdomains: z.boolean().default(true),
}).strict();

export type AllowedWebDomain = {
    profile_id: number;
    domain: string;
    include_subdomains: boolean;
};








// -----------------------------------------------------------
// listAllowedDomains
// -----------------------------------------------------------
//
// Used by:
//   - network.route.ts — GET .../domains
// -----------------------------------------------------------

export async function listAllowedDomains(profileId: number): Promise<AllowedWebDomain[]> {
    const result = await pool.query<AllowedWebDomain>(
        `SELECT profile_id, domain, include_subdomains
         FROM allowed_web_domains
         WHERE profile_id = $1
         ORDER BY domain`,
        [profileId],
    );
    return result.rows;
}








// -----------------------------------------------------------
// addAllowedDomain
// -----------------------------------------------------------
//
// Upserts rather than inserts, so re-adding a domain to
// flip `include_subdomains` is not a conflict an admin has
// to resolve by deleting first. A new domain past
// MAX_DOMAINS is refused (DomainLimitError); the profile
// row is locked so two adds cannot both take the last place.
//
// Used by:
//   - network.route.ts — POST .../domains
// -----------------------------------------------------------

export async function addAllowedDomain(
    profileId: number,
    input: z.infer<typeof allowedDomainSchema>,
): Promise<AllowedWebDomain> {
    const client = await pool.connect();
    try {
        await client.query("BEGIN");
        await client.query("SELECT 1 FROM lab_profiles WHERE id = $1 FOR UPDATE", [profileId]);
        const { rows: [count] } = await client.query<{ others: number }>(
            `SELECT count(*)::int AS others FROM allowed_web_domains WHERE profile_id = $1 AND domain <> $2`,
            [profileId, input.domain],
        );
        if (count.others >= MAX_DOMAINS) {
            throw new DomainLimitError(`A profile allows at most ${MAX_DOMAINS} domains`);
        }
        const result = await client.query<AllowedWebDomain>(
            `INSERT INTO allowed_web_domains (profile_id, domain, include_subdomains)
             VALUES ($1, $2, $3)
             ON CONFLICT (profile_id, domain) DO UPDATE
             SET include_subdomains = EXCLUDED.include_subdomains
             RETURNING profile_id, domain, include_subdomains`,
            [profileId, input.domain, input.include_subdomains],
        );
        await client.query("COMMIT");
        requestSync();
        return result.rows[0];
    } catch (err) {
        await client.query("ROLLBACK");
        throw err;
    } finally {
        client.release();
    }
}








// -----------------------------------------------------------
// removeAllowedDomain
// -----------------------------------------------------------
//
// Used by:
//   - network.route.ts — DELETE .../domains/:domain
// -----------------------------------------------------------

export async function removeAllowedDomain(
    profileId: number,
    domain: string,
): Promise<boolean> {
    const result = await pool.query(
        "DELETE FROM allowed_web_domains WHERE profile_id = $1 AND domain = $2",
        [profileId, domain.trim().toLowerCase()],
    );
    requestSync();
    return (result.rowCount ?? 0) > 0;
}


export type GroupPeering = {
    group_a_id: number;
    group_b_id: number;
};








// -----------------------------------------------------------
// listGroupPeerings
// -----------------------------------------------------------
//
// Used by:
//   - network.route.ts — GET /peerings
// -----------------------------------------------------------

export async function listGroupPeerings(): Promise<GroupPeering[]> {
    const result = await pool.query<GroupPeering>(
        "SELECT group_a_id, group_b_id FROM group_peerings ORDER BY group_a_id, group_b_id",
    );
    return result.rows;
}








// -----------------------------------------------------------
// orderPeering
// -----------------------------------------------------------
//
// Peering is undirected, and the table enforces
// `group_a_id < group_b_id`.
//
// Ordering the pair here rather than rejecting an
// out-of-order one means `(7, 4)` and `(4, 7)` are the same
// peering, which is what an admin means. Not doing so would
// let the same relationship be stored twice under two keys,
// and removing one would leave the other rendering rules
// for a peering the admin believed they had deleted.
//
// Used by:
//   - addGroupPeering, removeGroupPeering (below)
// -----------------------------------------------------------

export function orderPeering(groupAId: number, groupBId: number): GroupPeering {
    if (!Number.isInteger(groupAId) || !Number.isInteger(groupBId)) {
        throw new NetworkPolicyError("Peering group IDs must be integers");
    }
    if (groupAId === groupBId) {
        throw new NetworkPolicyError("A group cannot be peered with itself");
    }
    return groupAId < groupBId
        ? { group_a_id: groupAId, group_b_id: groupBId }
        : { group_a_id: groupBId, group_b_id: groupAId };
}








// -----------------------------------------------------------
// addGroupPeering
// -----------------------------------------------------------
//
// Used by:
//   - network.route.ts — POST /peerings
// -----------------------------------------------------------

export async function addGroupPeering(
    groupAId: number,
    groupBId: number,
): Promise<GroupPeering> {
    const pair = orderPeering(groupAId, groupBId);
    const result = await pool.query<GroupPeering>(
        `INSERT INTO group_peerings (group_a_id, group_b_id)
         VALUES ($1, $2)
         ON CONFLICT (group_a_id, group_b_id) DO NOTHING
         RETURNING group_a_id, group_b_id`,
        [pair.group_a_id, pair.group_b_id],
    );
    requestSync();
    // DO NOTHING returns no row when the peering already exists, which is a
    // successful outcome for an idempotent add rather than a missing result.
    return result.rows[0] ?? pair;
}








// -----------------------------------------------------------
// removeGroupPeering
// -----------------------------------------------------------
//
// Used by:
//   - network.route.ts — DELETE /peerings/:aId/:bId
// -----------------------------------------------------------

export async function removeGroupPeering(
    groupAId: number,
    groupBId: number,
): Promise<boolean> {
    const pair = orderPeering(groupAId, groupBId);
    const result = await pool.query(
        "DELETE FROM group_peerings WHERE group_a_id = $1 AND group_b_id = $2",
        [pair.group_a_id, pair.group_b_id],
    );
    requestSync();
    return (result.rowCount ?? 0) > 0;
}








// -----------------------------------------------------------
// listGroups
// -----------------------------------------------------------
//
// Every group with its owner, profile, slot and VM count. A
// group exists while it has instances.
//
// Used by:
//   - network.route.ts — GET /network/groups
// -----------------------------------------------------------

export type NetworkGroupSummary = {
    id: number;
    owner_id: string;
    profile_id: number;
    profile_name: string;
    slot: number;
    instance_count: number;
    created_at: Date;
};

export async function listGroups(): Promise<NetworkGroupSummary[]> {
    const res = await pool.query<NetworkGroupSummary>(
        `SELECT network_group.id, network_group.owner_id, network_group.profile_id,
                profile.name AS profile_name, network_group.slot,
                count(instance.id)::int AS instance_count, network_group.created_at
           FROM network_groups network_group
           JOIN lab_profiles profile ON profile.id = network_group.profile_id
      LEFT JOIN instances instance ON instance.network_group_id = network_group.id
       GROUP BY network_group.id, profile.name
       ORDER BY network_group.id`,
    );
    return res.rows;
}
