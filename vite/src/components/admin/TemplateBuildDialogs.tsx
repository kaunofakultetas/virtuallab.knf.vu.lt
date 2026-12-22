// -----------------------------------------------------------
//  [*] Admin — building templates on the lab host
//
//  The two steps that replace preparing VMs elsewhere:
//
//    IsoVmDialog       — POST /instances/from-iso: an empty VM
//                        that boots an installer ISO already on
//                        the host (scripts/import-iso.sh); the
//                        admin installs through the console.
//    SaveAsTemplateDialog — POST /instances/:id/save-as-template:
//                        stops a prepared VM and publishes its
//                        disk as a new image and template. It
//                        takes minutes; the instance row's caption
//                        (stopped_reason) says how it went.
//
//  Used by:
//    - pages/admin/AdminInstances.tsx
// -----------------------------------------------------------

import { useEffect, useState } from "react";
import axios from "axios";
import Alert from "@mui/material/Alert";
import Button from "@mui/material/Button";
import CircularProgress from "@mui/material/CircularProgress";
import Dialog from "@mui/material/Dialog";
import DialogActions from "@mui/material/DialogActions";
import DialogContent from "@mui/material/DialogContent";
import DialogTitle from "@mui/material/DialogTitle";
import MenuItem from "@mui/material/MenuItem";
import Stack from "@mui/material/Stack";
import TextField from "@mui/material/TextField";
import Typography from "@mui/material/Typography";
import type { Instance } from "@/types/instances";
import type { LabProfile } from "@/types/labProfiles";
import { getErrorMessage } from "@/utils/errors";

// An image alias or ISO name from free text: Incus's rule, as the backend checks it.
const toAlias = (text: string) =>
    text.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 63);

const FIRMWARE: Record<string, string> = {
    uefi: "UEFI with Secure Boot (recent Windows, most Linux ISOs)",
    "uefi-no-secureboot": "UEFI without Secure Boot (unsigned boot loaders, e.g. Kali)",
    "legacy-bios": "Legacy BIOS (old systems, e.g. Windows 7)",
};








// -----------------------------------------------------------
// IsoVmDialog
// -----------------------------------------------------------

interface IsoVmDialogProps {
    open: boolean;
    profiles: LabProfile[];
    onClose: () => void;
    onCreated: (message: string) => void;
}

export function IsoVmDialog({ open, profiles, onClose, onCreated }: IsoVmDialogProps) {
    const [isos, setIsos] = useState<{ name: string }[] | null>(null);
    const [error, setError] = useState<string | null>(null);
    const [saving, setSaving] = useState(false);
    // Fresh on every opening: the parent remounts this dialog with a new key.
    const [form, setForm] = useState(() => ({
        name: "", iso: "", second_iso: "", profile_id: (profiles.find((p) => p.is_default)?.id ?? "") as number | "",
        cpu: "2", memory_mib: "4096", disk_gib: "40", firmware: "uefi",
    }));
    const set = (patch: Partial<typeof form>) => setForm((f) => ({ ...f, ...patch }));

    useEffect(() => {
        if (!open) return;
        axios.get<{ name: string }[]>("/api/instances/isos")
            .then(({ data }) => setIsos(data))
            .catch((err) => setError(getErrorMessage(err, "Could not list the host's ISOs")));
    }, [open]);

    const submit = async () => {
        setSaving(true);
        setError(null);
        try {
            await axios.post("/api/instances/from-iso", {
                name: form.name.trim(),
                iso: form.iso,
                ...(form.second_iso ? { second_iso: form.second_iso } : {}),
                profile_id: Number(form.profile_id),
                cpu: Number(form.cpu),
                memory_mib: Number(form.memory_mib),
                disk_gib: Number(form.disk_gib),
                firmware: form.firmware,
            });
            onCreated(`${form.name.trim()} is booting the installer: open its screen to install`);
            onClose();
        } catch (err) {
            setError(getErrorMessage(err, "Could not create the VM"));
        } finally {
            setSaving(false);
        }
    };

    const ready = form.name.trim() && form.iso && form.profile_id !== "" && !saving;

    return (
        <Dialog open={open} onClose={onClose} fullWidth maxWidth="sm">
            <DialogTitle>New VM from ISO</DialogTitle>
            <DialogContent>
                <Stack spacing={2} sx={{ mt: 1 }}>
                    <Typography variant="body2" color="text.secondary">
                        An empty VM that boots an installer. Install the system
                        through its screen, prepare it, then use Save as template.
                        ISOs come onto the host with scripts/import-iso.sh.
                    </Typography>
                    {error && <Alert severity="error">{error}</Alert>}
                    {isos?.length === 0 && (
                        <Alert severity="info">No ISOs on the host yet: lab-remote.sh import-iso FILE.iso</Alert>
                    )}
                    <TextField label="Name" size="small" value={form.name} onChange={(e) => set({ name: e.target.value })} />
                    <TextField select label="Installer ISO" size="small" value={form.iso} onChange={(e) => set({ iso: e.target.value })}>
                        {(isos ?? []).map(({ name }) => <MenuItem key={name} value={name}>{name}</MenuItem>)}
                    </TextField>
                    <TextField
                        select
                        label="Second ISO (optional)"
                        helperText="For Windows: the VirtIO drivers, which Setup needs to see the disk"
                        size="small"
                        value={form.second_iso}
                        onChange={(e) => set({ second_iso: e.target.value })}
                    >
                        <MenuItem value="">None</MenuItem>
                        {(isos ?? []).filter(({ name }) => name !== form.iso).map(({ name }) => (
                            <MenuItem key={name} value={name}>{name}</MenuItem>
                        ))}
                    </TextField>
                    <TextField select label="Firmware" size="small" value={form.firmware} onChange={(e) => set({ firmware: e.target.value })}>
                        {Object.entries(FIRMWARE).map(([value, label]) => <MenuItem key={value} value={value}>{label}</MenuItem>)}
                    </TextField>
                    <Stack direction="row" spacing={2}>
                        <TextField label="CPUs" type="number" size="small" value={form.cpu} onChange={(e) => set({ cpu: e.target.value })} />
                        <TextField label="Memory (MiB)" type="number" size="small" value={form.memory_mib} onChange={(e) => set({ memory_mib: e.target.value })} />
                        <TextField label="Disk (GiB)" type="number" size="small" value={form.disk_gib} onChange={(e) => set({ disk_gib: e.target.value })} />
                    </Stack>
                    <TextField
                        select
                        label="Lab profile"
                        helperText="Its allowed web domains are what the installer can download from"
                        size="small"
                        value={form.profile_id}
                        onChange={(e) => set({ profile_id: Number(e.target.value) })}
                    >
                        {profiles.map((p) => <MenuItem key={p.id} value={p.id}>{p.name}</MenuItem>)}
                    </TextField>
                </Stack>
            </DialogContent>
            <DialogActions>
                <Button onClick={onClose}>Cancel</Button>
                <Button variant="contained" onClick={submit} disabled={!ready}>
                    {saving ? <CircularProgress size={18} /> : "Create"}
                </Button>
            </DialogActions>
        </Dialog>
    );
}








// -----------------------------------------------------------
// SaveAsTemplateDialog
// -----------------------------------------------------------

interface SaveAsTemplateDialogProps {
    instance: Instance | null;
    onClose: () => void;
    onStarted: (message: string) => void;
}

export function SaveAsTemplateDialog({ instance, onClose, onStarted }: SaveAsTemplateDialogProps) {
    const [name, setName] = useState("");
    const [alias, setAlias] = useState("");
    const [aliasEdited, setAliasEdited] = useState(false);
    // Only for a VM installed from an ISO: one from a template keeps that template's.
    const [connectionType, setConnectionType] = useState("console");
    const [username, setUsername] = useState("");
    const [password, setPassword] = useState("");
    const [error, setError] = useState<string | null>(null);
    const [saving, setSaving] = useState(false);
    // Fresh for every instance: the parent remounts this dialog with a new key.
    const fromIso = instance?.template_id == null;

    const submit = async () => {
        if (!instance) return;
        setSaving(true);
        setError(null);
        try {
            await axios.post(`/api/instances/${instance.id}/save-as-template`, {
                alias,
                name: name.trim(),
                ...(fromIso ? {
                    connection_type: connectionType,
                    // Blank: the VM's own login (user "user", set by cloud-init).
                    connection_config: username ? { username, password } : {},
                } : {}),
            });
            onStarted(`Saving ${instance.name} as ${name.trim()}; the VM's row shows when it is done`);
            onClose();
        } catch (err) {
            setError(getErrorMessage(err, "Could not save the VM as a template"));
        } finally {
            setSaving(false);
        }
    };

    return (
        <Dialog open={Boolean(instance)} onClose={onClose} fullWidth maxWidth="sm">
            <DialogTitle>Save {instance?.name} as a template</DialogTitle>
            <DialogContent>
                <Stack spacing={2} sx={{ mt: 1 }}>
                    <Typography variant="body2" color="text.secondary">
                        The VM is stopped and its disk becomes a new image, with a
                        template that is hidden from students until you make it
                        visible. Clean the guest first (infra/templates/linux_cleanup.sh
                        on Linux). Large disks take minutes.
                    </Typography>
                    {error && <Alert severity="error">{error}</Alert>}
                    <TextField
                        label="Template name"
                        size="small"
                        value={name}
                        onChange={(e) => {
                            setName(e.target.value);
                            if (!aliasEdited) setAlias(toAlias(e.target.value));
                        }}
                    />
                    <TextField
                        label="Image alias"
                        helperText="Lowercase letters, digits and dashes; must be new"
                        size="small"
                        value={alias}
                        onChange={(e) => {
                            setAlias(e.target.value);
                            setAliasEdited(true);
                        }}
                    />
                    {fromIso && (
                        <>
                            <TextField select label="Connection type" size="small" value={connectionType} onChange={(e) => setConnectionType(e.target.value)}>
                                <MenuItem value="console">Screen (SPICE)</MenuItem>
                                <MenuItem value="ssh">SSH terminal</MenuItem>
                            </TextField>
                            <Stack direction="row" spacing={2}>
                                <TextField
                                    label="Fixed login username"
                                    helperText="Blank: the VM's own (needs cloud-init in the guest)"
                                    size="small"
                                    value={username}
                                    onChange={(e) => setUsername(e.target.value)}
                                />
                                <TextField
                                    label="Fixed login password"
                                    size="small"
                                    type="password"
                                    value={password}
                                    disabled={!username}
                                    onChange={(e) => setPassword(e.target.value)}
                                />
                            </Stack>
                        </>
                    )}
                </Stack>
            </DialogContent>
            <DialogActions>
                <Button onClick={onClose}>Cancel</Button>
                <Button variant="contained" onClick={submit} disabled={!name.trim() || !alias || saving}>
                    {saving ? <CircularProgress size={18} /> : "Save"}
                </Button>
            </DialogActions>
        </Dialog>
    );
}
