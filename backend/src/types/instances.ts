// -----------------------------------------------------------
//  [*] Types — instances
//
//  The instance row as the API serves it: the DB columns
//  plus the group and profile columns the queries join in,
//  and the VM's address, derived from the group's slot and
//  the instance's host number (10.200.<slot>.<ip_host>).
//
//  Used by:
//    - instances.controller.ts, instances.route.ts
// -----------------------------------------------------------

import { ConnectionType } from "@/types/templates";

export type VmStatus = "running" | "stopped" | "suspended";

export interface Instance {
    id: number;
    owner_id: string;
    // null for a VM installed from an ISO (Instances.createFromIso).
    template_id: number | null;

    name: string;
    status: VmStatus;

    created_at: Date;
    run_until: Date | null;

    // Non-NULL only while the VM is being built and started. The row is
    // written first, so quotas and addresses see an in-flight create.
    provisioning_started_at: Date | null;
    // Why the lab stopped it (idle.ts), shown to the owner; null otherwise.
    stopped_reason: string | null;

    network_group_id: number;
    network_group_slot: number;
    ip_host: number;
    ipv4: string;
    profile_id: number;
    profile_name: string;
    // How a student connects (the template's); null if it has no template.
    connection_type: ConnectionType | null;

    // Only on GET /instances/:id, for the owner or an admin.
    vm_login?: { user: string; password: string };
}

export type CreateInstanceDTO = {
    profile_id: number;
    template_id: number;
};
