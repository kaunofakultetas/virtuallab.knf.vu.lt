// -----------------------------------------------------------
//  [*] Components — the template create/edit dialog
//
//  The shared form both template admin pages drive:
//  identity, image (picked from the Incus host's images, or
//  typed) and size on top, then connection settings that
//  swap with the connection type. Console and SSH templates
//  carry the guest's login: "userId" is a placeholder the
//  BACKEND resolves to the VM's own login (user "user", its
//  generated password); "custom" stores a fixed one, which a
//  Windows image needs because it ignores cloud-init.
//
//  Fully controlled: the parent owns TemplateFormValues and
//  receives partial changes through onChange.
//
//  Used by:
//    - pages/admin/Templates.tsx — the create dialog
//    - pages/admin/TemplateDetails.tsx — the edit dialog
// -----------------------------------------------------------

import React from "react";
import axios from "axios";
import Autocomplete from "@mui/material/Autocomplete";
import Box from "@mui/material/Box";
import Dialog from "@mui/material/Dialog";
import DialogTitle from "@mui/material/DialogTitle";
import DialogContent from "@mui/material/DialogContent";
import DialogActions from "@mui/material/DialogActions";
import TextField from "@mui/material/TextField";
import Button from "@mui/material/Button";
import Stack from "@mui/material/Stack";
import FormControlLabel from "@mui/material/FormControlLabel";
import Switch from "@mui/material/Switch";
import MenuItem from "@mui/material/MenuItem";
import Divider from "@mui/material/Divider";
import Typography from "@mui/material/Typography";
import type { ConnectionType } from "@/types/templates";
import { connectionTypeLabels } from "@/utils/templates";

// One alias of a VM image on the Incus host (GET /templates/images).
interface HostImage {
    alias: string;
    description: string;
    firmware: string | null; // "legacy-bios" for images saved from Proxmox
    size: number;
}

export type SshCredentialMode = "creatorId" | "userId" | "custom";

export interface TemplateFormValues {
    name: string;
    type: string;
    image: string;
    cpu: string;
    memory_mib: string;
    description: string;
    visible_to_students: boolean;
    connection_type: ConnectionType;
    // SSH config
    ssh_port: string;
    ssh_username_mode: SshCredentialMode;
    ssh_username_custom: string;
    ssh_password_mode: SshCredentialMode;
    ssh_password_custom: string;
    // Web interface config
    web_port: string;
    web_protocol: string;
}

interface TemplateFormDialogProps {
    open: boolean;
    title: string;
    submitLabel: string;
    values: TemplateFormValues;
    onChange: (changes: Partial<TemplateFormValues>) => void;
    onClose: () => void;
    onSubmit: () => void;
    loading?: boolean;
    submitDisabled?: boolean;
    showVisibility?: boolean;
    typeOptions?: string[];
}









// -----------------------------------------------------------
// TemplateFormDialog
// -----------------------------------------------------------
//
// Used by:
//   - admin/Templates.tsx, admin/TemplateDetails.tsx
// -----------------------------------------------------------

export function TemplateFormDialog({
    open,
    title,
    submitLabel,
    values,
    onChange,
    onClose,
    onSubmit,
    loading = false,
    submitDisabled = false,
    showVisibility = false,
    typeOptions,
}: TemplateFormDialogProps) {
    const hasTypeOptions = Boolean(typeOptions?.length);

    // The host's images, fetched each time the dialog opens; an empty list if
    // Incus cannot be reached (the alias can still be typed).
    const [images, setImages] = React.useState<HostImage[] | null>(null);
    React.useEffect(() => {
        if (!open) return;
        let cancelled = false;
        axios.get<HostImage[]>("/api/templates/images")
            .then(({ data }) => !cancelled && setImages(data))
            .catch(() => !cancelled && setImages([]));
        return () => {
            cancelled = true;
        };
    }, [open]);
    const imageOnHost = images?.some((i) => i.alias === values.image);

    return (
        <Dialog open={open} onClose={onClose} fullWidth maxWidth="sm">
            <Box
                component="form"
                onSubmit={(e: React.FormEvent) => { e.preventDefault(); onSubmit(); }}
                sx={{ bgcolor: "background.paper", backgroundImage: "none", borderRadius: 2 }}
            >
            <DialogTitle>{title}</DialogTitle>
            <DialogContent>
                <Stack spacing={2} sx={{ mt: 1 }}>
                    <TextField
                        label="Name"
                        value={values.name}
                        onChange={(event) =>
                            onChange({ name: event.target.value })
                        }
                        required
                        fullWidth
                        size="small"
                    />
                    <TextField
                        label="Type"
                        value={values.type}
                        onChange={(event) =>
                            onChange({ type: event.target.value })
                        }
                        required
                        fullWidth
                        size="small"
                        select={hasTypeOptions}
                        slotProps={
                            hasTypeOptions
                                ? { select: { displayEmpty: true } }
                                : undefined
                        }
                    >
                        {hasTypeOptions && (
                            <MenuItem value="" disabled>
                                Select type
                            </MenuItem>
                        )}
                        {typeOptions?.map((option) => (
                            <MenuItem key={option} value={option}>
                                {option}
                            </MenuItem>
                        ))}
                    </TextField>
                    <Autocomplete
                        freeSolo
                        options={images?.map((i) => i.alias) ?? []}
                        loading={images === null}
                        inputValue={values.image}
                        onInputChange={(_e, image) => onChange({ image })}
                        renderOption={({ key, ...props }, alias) => {
                            const image = images?.find((i) => i.alias === alias);
                            return (
                                <li key={key} {...props}>
                                    <Box>
                                        <Typography variant="body2">{alias}</Typography>
                                        <Typography variant="caption" color="text.secondary">
                                            {image?.firmware ?? "UEFI"} · {((image?.size ?? 0) / 2 ** 30).toFixed(1)} GiB
                                            {image?.description ? ` · ${image.description}` : ""}
                                        </Typography>
                                    </Box>
                                </li>
                            );
                        }}
                        renderInput={(params) => (
                            <TextField
                                {...params}
                                label="Image alias"
                                required
                                size="small"
                                helperText={
                                    values.image && images?.length && !imageOnHost
                                        ? "Not on the Incus host: import it before creating VMs from this template"
                                        : undefined
                                }
                            />
                        )}
                    />
                    <Stack direction="row" spacing={2}>
                        <TextField
                            label="CPU"
                            value={values.cpu}
                            onChange={(e) => onChange({ cpu: e.target.value })}
                            placeholder="2"
                            fullWidth
                            size="small"
                            type="number"
                            slotProps={{ htmlInput: { min: 1, max: 64 } }}
                        />
                        <TextField
                            label="Memory (MiB)"
                            value={values.memory_mib}
                            onChange={(e) => onChange({ memory_mib: e.target.value })}
                            placeholder="4096"
                            fullWidth
                            size="small"
                            type="number"
                            slotProps={{ htmlInput: { min: 256, max: 262144 } }}
                        />
                    </Stack>
                    <TextField
                        label="Description"
                        value={values.description}
                        onChange={(event) =>
                            onChange({ description: event.target.value })
                        }
                        fullWidth
                        size="small"
                        multiline
                        minRows={2}
                    />

                    <Divider />
                    <Typography variant="subtitle2" color="text.secondary">
                        Connection
                    </Typography>

                    <TextField
                        label="Connection type"
                        value={values.connection_type}
                        onChange={(event) =>
                            onChange({ connection_type: event.target.value as ConnectionType })
                        }
                        select
                        fullWidth
                        size="small"
                    >
                        {Object.entries(connectionTypeLabels).map(([value, label]) => (
                            <MenuItem key={value} value={value}>
                                {label}
                            </MenuItem>
                        ))}
                    </TextField>

                    {values.connection_type === "ssh" && (
                        <TextField
                            label="SSH port"
                            value={values.ssh_port}
                            onChange={(e) => onChange({ ssh_port: e.target.value })}
                            placeholder="22"
                            fullWidth
                            size="small"
                            type="number"
                            slotProps={{ htmlInput: { min: 1, max: 65535 } }}
                        />
                    )}

                    {/* The guest's login: the SSH terminal uses it, and the
                        Password buttons copy it. "The VM's own" is user
                        "user" with the VM's generated password (cloud-init);
                        an image that ignores cloud-init (Windows) needs its
                        fixed login here. */}
                    {values.connection_type !== "web" && (
                        <>
                            <TextField
                                label="Login username"
                                value={values.ssh_username_mode}
                                onChange={(e) =>
                                    onChange({ ssh_username_mode: e.target.value as SshCredentialMode })
                                }
                                select
                                fullWidth
                                size="small"
                            >
                                <MenuItem value="userId">The VM&apos;s own (user)</MenuItem>
                                <MenuItem value="custom">Custom</MenuItem>
                            </TextField>
                            {values.ssh_username_mode === "custom" && (
                                <TextField
                                    label="Custom username"
                                    value={values.ssh_username_custom}
                                    onChange={(e) => onChange({ ssh_username_custom: e.target.value })}
                                    fullWidth
                                    size="small"
                                />
                            )}
                            <TextField
                                label="Login password"
                                value={values.ssh_password_mode}
                                onChange={(e) =>
                                    onChange({ ssh_password_mode: e.target.value as SshCredentialMode })
                                }
                                select
                                fullWidth
                                size="small"
                            >
                                <MenuItem value="userId">The VM&apos;s own (generated)</MenuItem>
                                <MenuItem value="custom">Custom</MenuItem>
                            </TextField>
                            {values.ssh_password_mode === "custom" && (
                                <TextField
                                    label="Custom password"
                                    value={values.ssh_password_custom}
                                    onChange={(e) => onChange({ ssh_password_custom: e.target.value })}
                                    fullWidth
                                    size="small"
                                    type="password"
                                />
                            )}
                        </>
                    )}

                    {values.connection_type === "web" && (
                        <>
                            <TextField
                                label="Web UI port"
                                value={values.web_port}
                                onChange={(e) => onChange({ web_port: e.target.value })}
                                placeholder="443"
                                fullWidth
                                size="small"
                                type="number"
                                slotProps={{ htmlInput: { min: 1, max: 65535 } }}
                            />
                            <TextField
                                label="Web UI protocol"
                                value={values.web_protocol}
                                onChange={(e) => onChange({ web_protocol: e.target.value })}
                                select
                                fullWidth
                                size="small"
                            >
                                <MenuItem value="https">HTTPS</MenuItem>
                                <MenuItem value="http">HTTP</MenuItem>
                            </TextField>
                        </>
                    )}

                    {showVisibility && (
                        <FormControlLabel
                            control={
                                <Switch
                                    checked={values.visible_to_students}
                                    onChange={(event) =>
                                        onChange({
                                            visible_to_students:
                                                event.target.checked,
                                        })
                                    }
                                />
                            }
                            label="Visible to students"
                        />
                    )}
                </Stack>
            </DialogContent>
            <DialogActions>
                <Button onClick={onClose} disabled={loading}>
                    Cancel
                </Button>
                <Button
                    type="submit"
                    variant="contained"
                    disabled={submitDisabled}
                    loading={loading}
                >
                    {submitLabel}
                </Button>
            </DialogActions>
            </Box>
        </Dialog>
    );
}
