// -----------------------------------------------------------
//  [*] Admin — the network control panel
//
//  The UI over /network/*: the group table and the peering
//  list and dialog. Groups come and go with their VMs; a
//  peering change is pushed to labnet, which enforces it
//  within seconds.
//
//  Used by:
//    - router.tsx — route /admin/network
// -----------------------------------------------------------

import { useEffect, useState } from "react";
import axios from "axios";
import Alert from "@mui/material/Alert";
import Box from "@mui/material/Box";
import Button from "@mui/material/Button";
import CircularProgress from "@mui/material/CircularProgress";
import Dialog from "@mui/material/Dialog";
import DialogActions from "@mui/material/DialogActions";
import DialogContent from "@mui/material/DialogContent";
import DialogTitle from "@mui/material/DialogTitle";
import Divider from "@mui/material/Divider";
import FormControl from "@mui/material/FormControl";
import IconButton from "@mui/material/IconButton";
import InputLabel from "@mui/material/InputLabel";
import MenuItem from "@mui/material/MenuItem";
import Paper from "@mui/material/Paper";
import Select from "@mui/material/Select";
import Snackbar from "@mui/material/Snackbar";
import Stack from "@mui/material/Stack";
import Table from "@mui/material/Table";
import TableBody from "@mui/material/TableBody";
import TableCell from "@mui/material/TableCell";
import TableHead from "@mui/material/TableHead";
import TableRow from "@mui/material/TableRow";
import Typography from "@mui/material/Typography";
import AddOutlinedIcon from "@mui/icons-material/AddOutlined";
import DeleteOutlinedIcon from "@mui/icons-material/DeleteOutlined";
import RefreshOutlinedIcon from "@mui/icons-material/RefreshOutlined";
import type { GroupPeering, NetworkGroupSummary } from "@/types/network";
import { getErrorMessage } from "@/utils/errors";

// Every group owns 10.200.<slot>.0/24 (backend labnet addressing).
const groupSubnet = (group: NetworkGroupSummary) => `10.200.${group.slot}.0/24`;

export default function AdminNetwork() {
    const [groups, setGroups] = useState<NetworkGroupSummary[]>([]);
    const [peerings, setPeerings] = useState<GroupPeering[]>([]);
    const [fetching, setFetching] = useState(true);
    const [error, setError] = useState<string | null>(null);
    const [peeringDialogOpen, setPeeringDialogOpen] = useState(false);
    const [peeringDraft, setPeeringDraft] = useState<{ a: number | ""; b: number | "" }>({
        a: "",
        b: "",
    });
    const [savingPeering, setSavingPeering] = useState(false);
    const [removingPeering, setRemovingPeering] = useState<string | null>(null);
    const [snackbar, setSnackbar] = useState<{
        message: string;
        severity: "success" | "error";
    } | null>(null);

    // The mount load starts from the initial fetching/error state, so only
    // later reloads need to reset them first. State is only set in promise
    // callbacks, so the mount effect never sets it synchronously.
    const loadData = (showLoading: boolean) =>
        Promise.all([
            axios.get<NetworkGroupSummary[]>("/api/network/groups"),
            axios.get<GroupPeering[]>("/api/network/peerings"),
        ])
            .then(([groupsResponse, peeringsResponse]) => {
                setGroups(Array.isArray(groupsResponse.data) ? groupsResponse.data : []);
                setPeerings(Array.isArray(peeringsResponse.data) ? peeringsResponse.data : []);
            })
            .catch((err: unknown) => {
                if (showLoading) {
                    setError(getErrorMessage(err, "Failed to load network state."));
                }
            })
            .finally(() => {
                if (showLoading) setFetching(false);
            });

    const fetchData = async (showLoading = true) => {
        if (showLoading) {
            setFetching(true);
            setError(null);
        }
        await loadData(showLoading);
    };

    useEffect(() => {
        void loadData(true);
    }, []);

    const groupLabel = (id: number) => {
        const group = groups.find((candidate) => candidate.id === id);
        if (!group) return `Group ${id}`;
        return `${id} · ${group.owner_id} · ${groupSubnet(group)}`;
    };

    const savePeering = async () => {
        if (peeringDraft.a === "" || peeringDraft.b === "") return;
        setSavingPeering(true);
        try {
            await axios.post("/api/network/peerings", {
                group_a_id: Number(peeringDraft.a),
                group_b_id: Number(peeringDraft.b),
            });
            setPeeringDialogOpen(false);
            setPeeringDraft({ a: "", b: "" });
            setSnackbar({
                message: "Peering added. It takes effect within seconds.",
                severity: "success",
            });
            await fetchData(false);
        } catch (err) {
            setSnackbar({
                message: getErrorMessage(err, "Failed to add the peering."),
                severity: "error",
            });
        } finally {
            setSavingPeering(false);
        }
    };

    const removePeering = async (peering: GroupPeering) => {
        const key = `${peering.group_a_id}-${peering.group_b_id}`;
        setRemovingPeering(key);
        try {
            await axios.delete(
                `/api/network/peerings/${peering.group_a_id}/${peering.group_b_id}`,
            );
            setPeerings((current) =>
                current.filter(
                    (candidate) =>
                        candidate.group_a_id !== peering.group_a_id ||
                        candidate.group_b_id !== peering.group_b_id,
                ),
            );
            setSnackbar({
                message: "Peering removed. It takes effect within seconds.",
                severity: "success",
            });
        } catch (err) {
            setSnackbar({
                message: getErrorMessage(err, "Failed to remove the peering."),
                severity: "error",
            });
        } finally {
            setRemovingPeering(null);
        }
    };

    return (
        <Stack spacing={2.5}>
            <Stack
                direction="row"
                sx={{ alignItems: "center", justifyContent: "space-between" }}
            >
                <Box>
                    <Typography variant="h5" sx={{ fontWeight: 700 }}>Network</Typography>
                    <Typography variant="body2" color="text.secondary">
                        Per-group subnets and group peering.
                    </Typography>
                </Box>
                <Stack direction="row" spacing={1}>
                    <Button
                        variant="outlined"
                        startIcon={<RefreshOutlinedIcon />}
                        onClick={() => void fetchData(true)}
                        disabled={fetching}
                    >
                        Refresh
                    </Button>
                </Stack>
            </Stack>

            {error && <Alert severity="error">{error}</Alert>}

            {fetching ? (
                <Paper variant="outlined" sx={{ overflow: "hidden" }}>
                    <Box sx={{ display: "grid", placeItems: "center", minHeight: 220 }}>
                        <CircularProgress size={28} />
                    </Box>
                </Paper>
            ) : (
                <>
                    <Paper variant="outlined" sx={{ overflow: "hidden" }}>
                        <Box sx={{ px: 2, pt: 2, pb: 1 }}>
                            <Typography variant="subtitle1" sx={{ fontWeight: 600 }}>
                                Network groups
                            </Typography>
                            <Typography variant="body2" color="text.secondary">
                                One subnet per owner and lab profile. A group keeps its subnet
                                until every VM on it is gone.
                            </Typography>
                        </Box>
                        <Divider />
                        <Table size="small">
                            <TableHead>
                                <TableRow>
                                    <TableCell>ID</TableCell>
                                    <TableCell>Owner</TableCell>
                                    <TableCell>Profile</TableCell>
                                    <TableCell>Subnet</TableCell>
                                    <TableCell align="right">VMs</TableCell>
                                </TableRow>
                            </TableHead>
                            <TableBody>
                                {groups.length === 0 ? (
                                    <TableRow>
                                        <TableCell colSpan={5}>
                                            <Typography variant="body2" color="text.secondary">
                                                No network groups yet.
                                            </Typography>
                                        </TableCell>
                                    </TableRow>
                                ) : (
                                    groups.map((group) => (
                                        <TableRow key={group.id} hover>
                                            <TableCell>{group.id}</TableCell>
                                            <TableCell>{group.owner_id}</TableCell>
                                            <TableCell>{group.profile_name}</TableCell>
                                            <TableCell sx={{ fontFamily: "monospace" }}>
                                                {groupSubnet(group)}
                                            </TableCell>
                                            <TableCell align="right">
                                                {group.instance_count}
                                            </TableCell>
                                        </TableRow>
                                    ))
                                )}
                            </TableBody>
                        </Table>
                    </Paper>

                    <Paper variant="outlined" sx={{ overflow: "hidden" }}>
                        <Stack
                            direction="row"
                            sx={{
                                alignItems: "center",
                                justifyContent: "space-between",
                                px: 2,
                                pt: 2,
                                pb: 1,
                            }}
                        >
                            <Box>
                                <Typography variant="subtitle1" sx={{ fontWeight: 600 }}>
                                    Group peering
                                </Typography>
                                <Typography variant="body2" color="text.secondary">
                                    Deny-by-default. A peering opens traffic in both directions and
                                    takes effect within seconds.
                                </Typography>
                            </Box>
                            <Button
                                size="small"
                                variant="contained"
                                startIcon={<AddOutlinedIcon />}
                                onClick={() => setPeeringDialogOpen(true)}
                                disabled={groups.length < 2}
                            >
                                Add peering
                            </Button>
                        </Stack>
                        <Divider />
                        <Table size="small">
                            <TableHead>
                                <TableRow>
                                    <TableCell>Group A</TableCell>
                                    <TableCell>Group B</TableCell>
                                    <TableCell align="right">Actions</TableCell>
                                </TableRow>
                            </TableHead>
                            <TableBody>
                                {peerings.length === 0 ? (
                                    <TableRow>
                                        <TableCell colSpan={3}>
                                            <Typography variant="body2" color="text.secondary">
                                                {groups.length < 2
                                                    ? "At least two groups are needed before they can be peered."
                                                    : "No peerings. Groups cannot reach each other."}
                                            </Typography>
                                        </TableCell>
                                    </TableRow>
                                ) : (
                                    peerings.map((peering) => {
                                        const key = `${peering.group_a_id}-${peering.group_b_id}`;
                                        return (
                                            <TableRow key={key} hover>
                                                <TableCell>
                                                    {groupLabel(peering.group_a_id)}
                                                </TableCell>
                                                <TableCell>
                                                    {groupLabel(peering.group_b_id)}
                                                </TableCell>
                                                <TableCell align="right">
                                                    <IconButton
                                                        size="small"
                                                        onClick={() => void removePeering(peering)}
                                                        disabled={removingPeering === key}
                                                    >
                                                        <DeleteOutlinedIcon fontSize="small" />
                                                    </IconButton>
                                                </TableCell>
                                            </TableRow>
                                        );
                                    })
                                )}
                            </TableBody>
                        </Table>
                    </Paper>

                </>
            )}

            <Dialog
                open={peeringDialogOpen}
                onClose={() => setPeeringDialogOpen(false)}
                fullWidth
                maxWidth="sm"
            >
                <DialogTitle>Add group peering</DialogTitle>
                <DialogContent>
                    <Stack spacing={2} sx={{ mt: 1 }}>
                        <Typography variant="body2" color="text.secondary">
                            Peering is undirected: either group may initiate traffic to the other.
                            labnet enforces it within seconds.
                        </Typography>
                        <FormControl fullWidth>
                            <InputLabel id="peering-a">Group A</InputLabel>
                            <Select
                                labelId="peering-a"
                                label="Group A"
                                value={peeringDraft.a}
                                onChange={(event) =>
                                    setPeeringDraft((current) => ({
                                        ...current,
                                        a: Number(event.target.value),
                                    }))
                                }
                            >
                                {groups.map((group) => (
                                    <MenuItem key={group.id} value={group.id}>
                                        {groupLabel(group.id)}
                                    </MenuItem>
                                ))}
                            </Select>
                        </FormControl>
                        <FormControl fullWidth>
                            <InputLabel id="peering-b">Group B</InputLabel>
                            <Select
                                labelId="peering-b"
                                label="Group B"
                                value={peeringDraft.b}
                                onChange={(event) =>
                                    setPeeringDraft((current) => ({
                                        ...current,
                                        b: Number(event.target.value),
                                    }))
                                }
                            >
                                {groups
                                    .filter((group) => group.id !== peeringDraft.a)
                                    .map((group) => (
                                        <MenuItem key={group.id} value={group.id}>
                                            {groupLabel(group.id)}
                                        </MenuItem>
                                    ))}
                            </Select>
                        </FormControl>
                    </Stack>
                </DialogContent>
                <DialogActions>
                    <Button onClick={() => setPeeringDialogOpen(false)}>Cancel</Button>
                    <Button
                        variant="contained"
                        onClick={() => void savePeering()}
                        disabled={
                            savingPeering ||
                            peeringDraft.a === "" ||
                            peeringDraft.b === "" ||
                            peeringDraft.a === peeringDraft.b
                        }
                    >
                        {savingPeering ? "Adding…" : "Add peering"}
                    </Button>
                </DialogActions>
            </Dialog>

            <Snackbar
                open={snackbar !== null}
                autoHideDuration={5000}
                onClose={() => setSnackbar(null)}
                anchorOrigin={{ vertical: "bottom", horizontal: "center" }}
            >
                <Alert
                    severity={snackbar?.severity ?? "success"}
                    onClose={() => setSnackbar(null)}
                    variant="filled"
                >
                    {snackbar?.message}
                </Alert>
            </Snackbar>
        </Stack>
    );
}
