// -----------------------------------------------------------
//  [*] Components — what labnet saw on one VM's port
//
//  GET /instances/:id/traffic, every 5 s while open: labnet's
//  recent decisions for the port (drops, and allowed proxied
//  connections, identical ones merged with a count) and the
//  flows the VM started (one row per destination, protocol
//  and port). Both are labnet's in-memory rings: they start
//  empty when labnet restarts and hold the latest only.
//
//  Used by:
//    - pages/admin/AdminInstances.tsx — the Traffic action
// -----------------------------------------------------------

import { useEffect, useState } from "react";
import axios from "axios";
import Alert from "@mui/material/Alert";
import Button from "@mui/material/Button";
import Dialog from "@mui/material/Dialog";
import DialogActions from "@mui/material/DialogActions";
import DialogContent from "@mui/material/DialogContent";
import DialogTitle from "@mui/material/DialogTitle";
import Table from "@mui/material/Table";
import TableBody from "@mui/material/TableBody";
import TableCell from "@mui/material/TableCell";
import TableHead from "@mui/material/TableHead";
import TableRow from "@mui/material/TableRow";
import Typography from "@mui/material/Typography";
import { getErrorMessage } from "@/utils/errors";

// labnet's PortLog (labnet/log.go).
interface PortLog {
    entries: {
        time: string;
        reason: string; // a drop reason, or "forward"
        proto?: number;
        src?: string;
        dst?: string;
        sport?: number;
        dport?: number;
        name?: string; // the server name a proxied connection was checked against
        count: number;
    }[];
    flows: { dst: string; proto: number; dport?: number; starts: number; first: string; last: string }[];
    flows_dropped: number;
}

const PROTO: Record<number, string> = { 1: "ICMP", 6: "TCP", 17: "UDP" };
const proto = (p?: number) => (p === undefined ? "" : PROTO[p] ?? String(p));
const time = (t: string) => new Date(t).toLocaleTimeString();
const port = (p?: number) => (p ? `:${p}` : "");

interface TrafficDialogProps {
    instance: { id: number; name: string } | null;
    onClose: () => void;
}

export function TrafficDialog({ instance, onClose }: TrafficDialogProps) {
    const [log, setLog] = useState<{ id: number; data?: PortLog; error?: string } | null>(null);
    const id = instance?.id;

    useEffect(() => {
        if (id === undefined) return;
        let cancelled = false;
        const load = () =>
            axios.get<PortLog>(`/api/instances/${id}/traffic`)
                .then(({ data }) => !cancelled && setLog({ id, data }))
                .catch((err) => !cancelled && setLog({ id, error: getErrorMessage(err, "Could not read the traffic.") }));
        load();
        const timer = setInterval(load, 5000);
        return () => {
            cancelled = true;
            clearInterval(timer);
        };
    }, [id]);

    const current = log?.id === id ? log : null;
    const entries = [...(current?.data?.entries ?? [])].reverse(); // newest first

    return (
        <Dialog open={instance !== null} onClose={onClose} fullWidth maxWidth="lg">
            <DialogTitle>Traffic — {instance?.name}</DialogTitle>
            <DialogContent>
                {current?.error && <Alert severity="warning">{current.error}</Alert>}

                <Typography variant="subtitle2" sx={{ mt: 1 }}>Decisions (newest first)</Typography>
                <Table size="small">
                    <TableHead>
                        <TableRow>
                            <TableCell>Time</TableCell>
                            <TableCell>Decision</TableCell>
                            <TableCell>Protocol</TableCell>
                            <TableCell>From → to</TableCell>
                            <TableCell>Name</TableCell>
                            <TableCell align="right">Count</TableCell>
                        </TableRow>
                    </TableHead>
                    <TableBody>
                        {entries.map((e, i) => (
                            <TableRow key={i}>
                                <TableCell>{time(e.time)}</TableCell>
                                <TableCell>{e.reason}</TableCell>
                                <TableCell>{proto(e.proto)}</TableCell>
                                <TableCell>{e.src ? `${e.src}${port(e.sport)} → ${e.dst}${port(e.dport)}` : ""}</TableCell>
                                <TableCell>{e.name ?? ""}</TableCell>
                                <TableCell align="right">{e.count}</TableCell>
                            </TableRow>
                        ))}
                        {current?.data && entries.length === 0 && (
                            <TableRow><TableCell colSpan={6}>Nothing yet.</TableCell></TableRow>
                        )}
                    </TableBody>
                </Table>

                <Typography variant="subtitle2" sx={{ mt: 3 }}>Flows the VM started</Typography>
                <Table size="small">
                    <TableHead>
                        <TableRow>
                            <TableCell>Destination</TableCell>
                            <TableCell>Protocol</TableCell>
                            <TableCell align="right">Starts</TableCell>
                            <TableCell>First</TableCell>
                            <TableCell>Last</TableCell>
                        </TableRow>
                    </TableHead>
                    <TableBody>
                        {(current?.data?.flows ?? []).map((f) => (
                            <TableRow key={`${f.dst}-${f.proto}-${f.dport ?? 0}`}>
                                <TableCell>{f.dst}{port(f.dport)}</TableCell>
                                <TableCell>{proto(f.proto)}</TableCell>
                                <TableCell align="right">{f.starts}</TableCell>
                                <TableCell>{time(f.first)}</TableCell>
                                <TableCell>{time(f.last)}</TableCell>
                            </TableRow>
                        ))}
                    </TableBody>
                </Table>
                {!!current?.data?.flows_dropped && (
                    <Typography variant="caption" color="text.secondary">
                        {current.data.flows_dropped} more flows were not recorded (the summary is full).
                    </Typography>
                )}
            </DialogContent>
            <DialogActions>
                <Button onClick={onClose}>Close</Button>
            </DialogActions>
        </Dialog>
    );
}
