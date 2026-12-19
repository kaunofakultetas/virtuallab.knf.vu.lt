// -----------------------------------------------------------
//  [*] Incus — the client for the lab's VMs
//
//  Talks to Incus's HTTPS API with a client certificate that
//  is restricted to the project "lab" (never the Incus socket,
//  which is root on the host). The server's self-signed
//  certificate is pinned. Every request carries ?project=lab.
//
//  Long operations come back as an operation id; wait() polls
//  /1.0/operations/<id>/wait in 30 s steps until it succeeds,
//  fails or the deadline passes.
//
//  createVm builds the only NIC itself: a p2p tap named
//  lnt-*, with the MAC labnet expects. Callers cannot pass
//  devices, so this code can never ask for a macvlan, routed
//  or bridged NIC. (The lab project refuses every NIC with a
//  parent anyway; labnet closes any other tap to the host.)
//
//    IncusClient.fromEnv — INCUS_URL + INCUS_CERT_DIR
//    info / listImages / createVm / setState / getState / deleteVm
//
//  Used by:
//    - test/incus.test.ts, test/incus.live.test.ts
//    - (stage 3b) provisioning, status sync, templates
// -----------------------------------------------------------

import { X509Certificate } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { Agent, fetch } from "undici";

export class IncusError extends Error {
    constructor(readonly status: number, message: string) {
        super(`incus: ${message}`);
        this.name = "IncusError";
    }
}

export type IncusConfig = {
    url: string; // https://host:8443
    cert: string; // client certificate, PEM
    key: string; // client key, PEM
    serverCert: string; // the server's certificate, PEM: pinned
    project?: string; // default "lab"
};

export type IncusImage = {
    fingerprint: string;
    aliases: { name: string; description: string }[];
    properties: Record<string, string>;
    size: number;
    created_at: string;
};

export type IncusState = {
    status: string; // "Running", "Stopped", ...
    status_code: number;
    // Empty for a VM without incus-agent in the guest: never rely on it.
    // Addresses are allocated by the backend, not read back.
    network: Record<string, { host_name: string; hwaddr: string; state: string }> | null;
};

const NAME = /^lab-[a-z0-9]{1,11}$/;
const TAP = /^lnt-[a-z0-9]{1,11}$/;
const MAC = /^02:00:0a:c8:[0-9a-f]{2}:[0-9a-f]{2}$/;

type Envelope = {
    type: "sync" | "async" | "error";
    status_code: number;
    error?: string;
    error_code?: number;
    operation?: string;
    metadata: unknown;
};

export class IncusClient {
    private readonly agent: Agent;
    private readonly project: string;

    constructor(private readonly cfg: IncusConfig) {
        const pin = new X509Certificate(cfg.serverCert).fingerprint256;
        this.project = cfg.project ?? "lab";
        this.agent = new Agent({
            connect: {
                cert: cfg.cert,
                key: cfg.key,
                // The pinned certificate is the only trust anchor. Its names are
                // the host's, not the address the backend uses, so the name check
                // is replaced by comparing fingerprints.
                ca: cfg.serverCert,
                checkServerIdentity: (_host, peer) =>
                    peer.fingerprint256 === pin ? undefined : new Error("incus: server certificate does not match the pinned one"),
            },
        });
    }

    static fromEnv(): IncusClient {
        const url = process.env.INCUS_URL;
        const dir = process.env.INCUS_CERT_DIR;
        if (!url || !dir) {
            throw new Error("INCUS_URL and INCUS_CERT_DIR must be set");
        }
        const read = (f: string) => fs.readFileSync(path.join(dir, f), "utf-8");
        return new IncusClient({ url, cert: read("client.crt"), key: read("client.key"), serverCert: read("server.crt") });
    }

    close(): Promise<void> {
        return this.agent.close();
    }

    private async raw(method: string, p: string, body?: unknown, timeoutMs = 60_000): Promise<Envelope> {
        const url = new URL(p, this.cfg.url);
        url.searchParams.set("project", this.project);
        const res = await fetch(url, {
            method,
            dispatcher: this.agent,
            body: body === undefined ? undefined : JSON.stringify(body),
            headers: body === undefined ? undefined : { "Content-Type": "application/json" },
            signal: AbortSignal.timeout(timeoutMs),
        });
        const env = (await res.json()) as Envelope;
        if (env.type === "error" || !res.ok) {
            throw new IncusError(env.error_code ?? res.status, env.error ?? `HTTP ${res.status}`);
        }
        return env;
    }

    // Sync responses return their metadata; async ones are waited for.
    private async request<T>(method: string, p: string, body?: unknown, deadlineMs = 120_000): Promise<T> {
        const env = await this.raw(method, p, body);
        if (env.type === "async") {
            return (await this.wait(env.operation!, deadlineMs)) as T;
        }
        return env.metadata as T;
    }

    // Each wait call returns within 30 s with the operation as it stands:
    // 200 done, 400 failed, 401 cancelled, anything else still running.
    async wait(operation: string, deadlineMs: number): Promise<unknown> {
        const deadline = Date.now() + deadlineMs;
        for (;;) {
            const env = await this.raw("GET", `${operation}/wait?timeout=30`, undefined, 45_000);
            const op = env.metadata as { status_code: number; err: string; metadata: unknown };
            if (op.status_code === 200) return op.metadata;
            if (op.status_code === 400 || op.status_code === 401) {
                throw new IncusError(op.status_code, op.err || "operation failed");
            }
            if (Date.now() > deadline) {
                throw new IncusError(504, `operation ${operation} did not finish in time`);
            }
        }
    }

    info(): Promise<{ auth: string; api_version: string }> {
        return this.request("GET", "/1.0");
    }

    async listImages(): Promise<IncusImage[]> {
        const all = await this.request<(IncusImage & { type: string })[]>("GET", "/1.0/images?recursion=1");
        return all.filter((i) => i.type === "virtual-machine");
    }

    // Creates a stopped VM from an image alias. The NIC and the root disk are
    // built here; config is instance options (limits.*, security.*,
    // cloud-init.*), all strings as Incus expects.
    async createVm(vm: { name: string; image: string; tap: string; mac: string; config: Record<string, string> }): Promise<void> {
        if (!NAME.test(vm.name) || !TAP.test(vm.tap) || !MAC.test(vm.mac)) {
            throw new Error(`incus: refusing VM ${vm.name} with tap ${vm.tap} and MAC ${vm.mac}`);
        }
        await this.request("POST", "/1.0/instances", {
            name: vm.name,
            type: "virtual-machine",
            source: { type: "image", alias: vm.image },
            profiles: [],
            start: false,
            config: vm.config,
            devices: {
                root: { type: "disk", path: "/", pool: "default" },
                // mtu must be explicit: Incus 6.0.4 otherwise fails to start the tap.
                eth0: { type: "nic", nictype: "p2p", host_name: vm.tap, hwaddr: vm.mac, mtu: "1500" },
            },
        }, 600_000);
    }

    async setState(name: string, action: "start" | "stop" | "restart", force = false): Promise<void> {
        await this.request("PUT", `/1.0/instances/${encodeURIComponent(name)}/state`, { action, timeout: 30, force });
    }

    getState(name: string): Promise<IncusState> {
        return this.request("GET", `/1.0/instances/${encodeURIComponent(name)}/state`);
    }

    // Stops (forcibly) and deletes. A VM that is already gone counts as deleted.
    async deleteVm(name: string): Promise<void> {
        try {
            await this.setState(name, "stop", true);
        } catch (err) {
            if (err instanceof IncusError && err.status === 404) return;
            // Already stopped is fine; anything else surfaces from the DELETE.
        }
        try {
            await this.request("DELETE", `/1.0/instances/${encodeURIComponent(name)}`);
        } catch (err) {
            if (err instanceof IncusError && err.status === 404) return;
            throw err;
        }
    }
}
