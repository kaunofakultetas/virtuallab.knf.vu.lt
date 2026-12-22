// -----------------------------------------------------------
//  [*] Types — instances (API shapes)
//
//  Mirrors GET /instances rows, network-group columns
//  included. The local Template here is the narrow shape
//  the instance pages need, distinct from types/templates.
//
//  Used by:
//    - pages/Index.tsx, pages/Instances.tsx,
//      pages/admin/AdminInstances.tsx, utils/instances.ts
// -----------------------------------------------------------

// "unknown" is not something the API sends; it is the client's fallback
// for a row whose status is missing (see displayStatus in utils/instances).
export type VmStatus = "running" | "stopped" | "suspended" | "unknown";

export interface Instance {
    id: number;
    owner_id: string;
    // null for a VM installed from an ISO (admin/TemplateBuildDialogs).
    template_id: number | null;
    name: string;
    status: VmStatus;
    created_at: string;
    run_until: string | null;

    // Non-null only while the VM is still being built and started. The backend
    // writes the row first so quotas can count in-flight creates, so a row can
    // exist for a while before it describes a real machine.
    provisioning_started_at: string | null;
    // Why the lab stopped it (idle stop), e.g. "Stopped after 60 min idle".
    stopped_reason: string | null;

    network_group_id: number;
    network_group_slot: number;
    ip_host: number;
    // The VM's address, 10.200.<network_group_slot>.<ip_host>.
    ipv4: string;
    profile_id: number;
    profile_name: string;
    // The template's connection type: "ssh" adds the SSH terminal.
    connection_type: "console" | "ssh" | "web" | null;

    // Only on GET /instances/:id, for the owner or an admin.
    vm_login?: { user: string; password: string };
}

export interface Template {
    id: number;
    name: string;
    type: string;
    image: string;
    description?: string;
    visible_to_students?: boolean;
}
