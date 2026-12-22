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
//    openSession     — the Connect action
//    openScreen      — the screen/serial console fallback
//    copyInstanceIp  — the copy-IP action
//    copyInstancePassword — the copy-password action
//    networkLabel    — the network heading and detail
//
//  Used by:
//    - pages/Index.tsx, pages/Instances.tsx,
//      pages/admin/AdminInstances.tsx
// -----------------------------------------------------------

import axios from "axios";
import type { Instance } from "@/types/instances";
import type { ConnectionType } from "@/types/templates";
import { getErrorMessage } from "@/utils/errors";

type CopyIpResult =
    | { ok: true; ip: string }
    | { ok: false; message: string };

type CopyPasswordResult = { ok: boolean; message: string };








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
// openSession
// -----------------------------------------------------------
//
// POST /session starts the VM if needed and answers with the
// template's connection type, which picks where the tab goes:
//
//   web     — the :8888 proxy, through its enter page, which
//             clears what a previous VM's page left on that
//             origin. The target is the signed, HttpOnly
//             webTargetMachine cookie the POST just set;
//             cookies ignore ports, so it rides along.
//   console — /console/:id?kind=screen (SPICE)
//   ssh     — /console/:id?kind=ssh (browser terminal)
//
// The tab is opened BEFORE the request: popup blockers only
// allow window.open inside the click itself, not after an
// await. On error it is closed and the error rethrown for the
// caller's snackbar.
//
// Used by:
//   - pages/Index.tsx, pages/Instances.tsx,
//     pages/admin/AdminInstances.tsx — the Connect buttons
// -----------------------------------------------------------

export async function openSession(instance: Instance): Promise<void> {
    const tab = window.open("", "_blank");
    // The web target is VM-controlled content; it gets no handle on this page.
    if (tab) tab.opener = null;
    try {
        const { data } = await axios.post<{ type: ConnectionType }>(
            `/api/instances/${instance.id}/session`,
            null,
        );
        let url = `/console/${instance.id}?kind=${data.type === "ssh" ? "ssh" : "screen"}`;
        if (data.type === "web") {
            url = `https://${window.location.hostname}:8888/.virtual-lab/enter`;
        }
        if (tab) tab.location.href = url;
        else window.open(url, "_blank");
    } catch (err) {
        tab?.close();
        throw err;
    }
}








// -----------------------------------------------------------
// openScreen
// -----------------------------------------------------------
//
// The VM's screen and serial console, whatever the template's
// connection type — the way in when SSH or the web UI does
// not answer.
//
// Used by:
//   - pages/Index.tsx, pages/Instances.tsx,
//     pages/admin/AdminInstances.tsx — the Open screen buttons
// -----------------------------------------------------------

export function openScreen(instance: Instance): void {
    window.open(`/console/${instance.id}?kind=screen`, "_blank");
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
// copyInstancePassword
// -----------------------------------------------------------
//
// The VM's login is not in the list rows, so this fetches
// GET /instances/:id, which carries it (vm_login) for the
// owner or an admin, and puts its password on the
// clipboard. The message names the user to log in as: "user"
// for most VMs, a template's fixed login (Windows: knf).
//
// Used by:
//   - pages/Index.tsx, pages/Instances.tsx,
//     pages/admin/AdminInstances.tsx — the copy-password
//     buttons
// -----------------------------------------------------------

export async function copyInstancePassword(id: Instance["id"]): Promise<CopyPasswordResult> {
    try {
        const { data } = await axios.get<Instance>(`/api/instances/${id}`);
        if (!data.vm_login) return { ok: false, message: "This VM has no password." };
        // ponytail: clipboard write after an await relies on the browser's
        // transient-activation window (fine in Chrome/Firefox); Safari may
        // refuse — a ClipboardItem with a promise would cover it.
        await navigator.clipboard.writeText(data.vm_login.password);
        return { ok: true, message: `Password copied — log in as ${data.vm_login.user}` };
    } catch (err) {
        return { ok: false, message: getErrorMessage(err, "Failed to copy password.") };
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
