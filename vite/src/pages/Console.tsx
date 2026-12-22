// -----------------------------------------------------------
//  [*] Pages — a VM's console, full window
//
//  /console/:id?kind=screen|serial|ssh, opened in its own
//  tab by Connect or "Open screen". One view at a time:
//
//    screen — the VM's display over SPICE (Screen)
//    serial — its serial console (Terminal, no resize)
//    ssh    — an SSH terminal, for SSH templates (Terminal)
//
//  Screen and serial first ask the backend for a console
//  session (POST /console → a sid only this user can use),
//  then connect to /api/instances/:id/console/:sid. SSH goes
//  to /ssh/:id, which the endpoint checks with the backend
//  before handing it to the ssh-bridge. Every view needs the
//  guest's own login (vm_login: user "user" and the VM's
//  password, or a template's fixed login), which the bar
//  copies.
//
//  Used by:
//    - router.tsx — /console/:id, outside PageLayout
// -----------------------------------------------------------

import { useCallback, useEffect, useState } from "react";
import { useParams, useSearchParams } from "react-router-dom";
import axios from "axios";
import Box from "@mui/material/Box";
import Button from "@mui/material/Button";
import CircularProgress from "@mui/material/CircularProgress";
import Snackbar from "@mui/material/Snackbar";
import ToggleButton from "@mui/material/ToggleButton";
import ToggleButtonGroup from "@mui/material/ToggleButtonGroup";
import Tooltip from "@mui/material/Tooltip";
import Typography from "@mui/material/Typography";
import KeyOutlined from "@mui/icons-material/KeyOutlined";
import { Screen } from "@/components/console/Screen";
import { sendCtrlAltDel } from "@/lib/spice/src/main.js";
import { Terminal } from "@/components/console/Terminal";
import type { Instance } from "@/types/instances";
import { getErrorMessage } from "@/utils/errors";

type Kind = "screen" | "serial" | "ssh";

// The connection for one attempt at one view: the websocket URL once there
// is one, or why there is none.
type Connection = { key: string; url?: string; error?: string };

const wsBase = () => `${location.protocol === "https:" ? "wss:" : "ws:"}//${location.host}`;

export default function Console() {
    const { id } = useParams();
    const [params, setParams] = useSearchParams();
    const kind: Kind = params.get("kind") === "serial" ? "serial" : params.get("kind") === "ssh" ? "ssh" : "screen";

    const [instance, setInstance] = useState<Instance | null>(null);
    const [loadError, setLoadError] = useState<string | null>(null);
    const [attempt, setAttempt] = useState(0);
    const [conn, setConn] = useState<Connection | null>(null);
    const [copied, setCopied] = useState<string | null>(null);
    const key = `${kind}:${attempt}`;

    useEffect(() => {
        axios.get<Instance>(`/api/instances/${id}`)
            .then(({ data }) => {
                setInstance(data);
                document.title = `${data.name} — console`;
            })
            .catch((err) => setLoadError(getErrorMessage(err, "Could not load the VM.")));
    }, [id]);

    useEffect(() => {
        let cancelled = false;
        const url = kind === "ssh"
            ? Promise.resolve(`${wsBase()}/ssh/${id}`)
            : axios.post<{ sid: string }>(`/api/instances/${id}/console`, { type: kind === "screen" ? "vga" : "console" })
                .then(({ data }) => `${wsBase()}/api/instances/${id}/console/${data.sid}`);
        url.then((u) => !cancelled && setConn({ key, url: u }))
            .catch((err) => !cancelled && setConn({ key, error: getErrorMessage(err, "Could not open the console.") }));
        return () => {
            cancelled = true;
        };
    }, [id, kind, key]);

    const closed = useCallback((reason: string) => setConn({ key, error: reason }), [key]);

    const copyPassword = async () => {
        if (!instance?.vm_login) return;
        try {
            await navigator.clipboard.writeText(instance.vm_login.password);
            setCopied(`Password copied — log in as ${instance.vm_login.user}`);
        } catch {
            setCopied("The browser refused the clipboard");
        }
    };

    const current = conn?.key === key ? conn : null;
    const views: [Kind, string][] = [["screen", "Screen"], ["serial", "Serial"]];
    if (instance?.connection_type === "ssh") views.push(["ssh", "SSH"]);

    return (
        <Box sx={{ height: "100vh", display: "flex", flexDirection: "column", bgcolor: "#000" }}>
            <Box sx={{ display: "flex", alignItems: "center", gap: 2, px: 2, py: 0.5, bgcolor: "background.paper", flexWrap: "wrap" }}>
                <Typography variant="subtitle1" sx={{ fontWeight: 600 }}>
                    {instance ? `${instance.name} · ${instance.ipv4}` : "Console"}
                </Typography>
                <ToggleButtonGroup
                    size="small"
                    exclusive
                    value={kind}
                    onChange={(_e, v: Kind | null) => v && setParams({ kind: v })}
                >
                    {views.map(([v, label]) => <ToggleButton key={v} value={v}>{label}</ToggleButton>)}
                </ToggleButtonGroup>
                <Box sx={{ flex: 1 }} />
                {kind === "screen" && (
                    <Button size="small" onClick={() => window.spice_connection && sendCtrlAltDel(window.spice_connection)}>
                        Ctrl+Alt+Del
                    </Button>
                )}
                <Tooltip title={`Copy the VM's login password (user: ${instance?.vm_login?.user ?? "user"})`}>
                    <span>
                        <Button size="small" startIcon={<KeyOutlined />} disabled={!instance?.vm_login} onClick={copyPassword}>
                            Password
                        </Button>
                    </span>
                </Tooltip>
            </Box>

            <Box sx={{ flex: 1, minHeight: 0, display: "flex", position: "relative" }}>
                {/* Kept under the overlay after a close, so the bridge's last
                    line ("[connection failed: ...]") stays readable. */}
                {current?.url && (
                    kind === "screen"
                        ? <Screen key={key} url={current.url} onClose={closed} />
                        : <Terminal key={key} url={current.url} resize={kind === "ssh"} onClose={closed} />
                )}
                {(loadError || current?.error || !current) && (
                    <Box sx={{ position: "absolute", left: 0, right: 0, bottom: 0, display: "flex", flexDirection: "column", alignItems: "center", gap: 1, py: 2, color: "#fff", bgcolor: "rgba(0,0,0,0.8)" }}>
                        {loadError || current?.error ? (
                            <>
                                <Typography>{loadError ?? current?.error}</Typography>
                                <Button variant="contained" onClick={() => setAttempt((a) => a + 1)}>Reconnect</Button>
                            </>
                        ) : (
                            <CircularProgress color="inherit" />
                        )}
                    </Box>
                )}
            </Box>

            <Snackbar open={!!copied} autoHideDuration={3000} onClose={() => setCopied(null)} message={copied} />
        </Box>
    );
}
