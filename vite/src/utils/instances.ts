// -----------------------------------------------------------
//  [*] Utils — instance helpers shared by the three lists
//
//  What the student dashboard, the instances page and the
//  admin instances page all have to agree on:
//
//    displayStatus   — the chip label, including the
//                      provisioning state that is not in
//                      `status`
//    isActionable    — whether to offer the row's buttons
//    copyInstanceIp  — the copy-IP action
//    networkLabel    — the network heading and detail
//
//  Used by:
//    - pages/Index.tsx, pages/Instances.tsx,
//      pages/admin/AdminInstances.tsx
// -----------------------------------------------------------

import type { Instance } from "@/types/instances";

type CopyIpResult =
    | { ok: true; ip: string }
    | { ok: false; message: string };








// -----------------------------------------------------------
// displayStatus
// -----------------------------------------------------------
//
// What to show in the status chip. One lifecycle fact lives
// outside `status`, because the periodic Incus status sync
// overwrites that column for every VM it sees and would erase
// anything written there:
//
//   provisioning — the row exists but the VM is still being
//                  built; without this it reads "stopped" and
//                  the UI offers a Start button for a machine
//                  that does not exist yet.
//
// Used by:
//   - pages/Index.tsx, pages/Instances.tsx,
//     pages/admin/AdminInstances.tsx
// -----------------------------------------------------------

export type DisplayStatus = Instance["status"] | "provisioning";

export function displayStatus(instance: Instance): DisplayStatus {
    if (instance.provisioning_started_at) return "provisioning";
    return instance.status ?? "unknown";
}








// -----------------------------------------------------------
// isActionable
// -----------------------------------------------------------
//
// Whether the power and connect buttons should be offered at
// all. A provisioning row has no VM behind it yet — the
// backend refuses start and session for it, so offering the
// buttons would only produce an error the user cannot act on.
//
// Used by:
//   - pages/Index.tsx, pages/Instances.tsx,
//     pages/admin/AdminInstances.tsx — the row action buttons
// -----------------------------------------------------------

export function isActionable(instance: Instance): boolean {
    return !instance.provisioning_started_at;
}








// -----------------------------------------------------------
// copyInstanceIp
// -----------------------------------------------------------
//
// Puts the VM's address (known from the row, no request
// needed) on the clipboard; a failure comes back as a message
// rather than a throw so callers just show it.
//
// Used by:
//   - pages/Instances.tsx, pages/admin/AdminInstances.tsx —
//     the copy-IP buttons. The student dashboard has none.
// -----------------------------------------------------------

export async function copyInstanceIp(instance: Instance): Promise<CopyIpResult> {
    try {
        await navigator.clipboard.writeText(instance.ipv4);
        return { ok: true, ip: instance.ipv4 };
    } catch {
        return { ok: false, message: "Failed to copy IP." };
    }
}








// -----------------------------------------------------------
// networkLabel
// -----------------------------------------------------------
//
// The network an instance sits on, as a heading (its lab
// profile) and a detail line (its group's /24).
//
// Used by:
//   - the network column on all three instance lists
// -----------------------------------------------------------

export const networkLabel = (instance: Instance): { primary: string; detail: string } => ({
    primary: instance.profile_name,
    detail: `10.200.${instance.network_group_slot}.0/24`,
});
