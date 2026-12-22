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
//    incus()               — the shared client (INCUS_URL + INCUS_CERT_DIR)
//    info / listImages / listInstances / createVm / setState / getState / deleteVm
//    openConsole / websocket — a VM's screen (SPICE) or serial console
//    vmConfig              — a template + image + password to instance config
//
//  Used by:
//    - controllers/instances.controller.ts — the VM lifecycle
//    - routes/templates.route.ts — image validation
//    - utils/metrics-poller.ts — incus_* gauges
//    - sessions.ts — console websockets
// -----------------------------------------------------------

import { X509Certificate } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { ConnectionOptions } from "node:tls";
import { Agent, fetch } from "undici";
import WebSocket from "ws";
import { incusApiErrorsTotal } from "@/utils/metrics";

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

// One instance with its state, as GET /1.0/instances?recursion=2 returns it.
// Without incus-agent in the guest, Incus still fills cpu/memory/disk from
// QEMU and the pool; network stays empty.
export type IncusInstance = {
    name: string;
    status: string;
    config: Record<string, string>;
    state: {
        status: string;
        cpu?: { usage: number }; // nanoseconds
        memory?: { usage: number; total: number };
        disk?: Record<string, { usage: number }>;
    } | null;
};

export type IncusState = {
    status: string; // "Running", "Stopped", ...
    status_code: number;
    // Empty for a VM without incus-agent in the guest: never rely on it.
    // Addresses are allocated by the backend, not read back.
    network: Record<string, { host_name: string; hwaddr: string; state: string }> | null;
};

const NAME = /^lab-[a-z0-9]{1,11}$/;
const STILL_RUNNING = /context deadline exceeded/;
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
    private readonly tls: ConnectionOptions;

    constructor(private readonly cfg: IncusConfig) {
        const pin = new X509Certificate(cfg.serverCert).fingerprint256;
        this.project = cfg.project ?? "lab";
        this.tls = {
            cert: cfg.cert,
            key: cfg.key,
            // The pinned certificate is the only trust anchor. Its names are
            // the host's, not the address the backend uses, so the name check
            // is replaced by comparing fingerprints.
            ca: cfg.serverCert,
            checkServerIdentity: (_host, peer) =>
                peer.fingerprint256 === pin ? undefined : new Error("incus: server certificate does not match the pinned one"),
        };
        this.agent = new Agent({ connect: this.tls });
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
        try {
            return await this.rawOnce(method, p, body, timeoutMs);
        } catch (err) {
            // Instance names and operation ids are folded, so the label set stays small.
            // "Already running/stopped" is how setState's no-ops arrive, and a
            // wait that ran out is an operation still running: not failures.
            if (!(err instanceof IncusError && (/already (running|stopped)/i.test(err.message) || STILL_RUNNING.test(err.message)))) {
                const op = `${method} ${p.split("?")[0].replace(/lab-[a-z0-9]+/g, ":name").replace(/operations\/[^/]+/, "operations/:id")}`;
                incusApiErrorsTotal.inc({ op });
            }
            throw err;
        }
    }

    private async rawOnce(method: string, p: string, body: unknown, timeoutMs: number): Promise<Envelope> {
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
    // 200 done, 400 failed, 401 cancelled, anything else still running. An
    // operation still running when the 30 s run out comes back as the error
    // "context deadline exceeded" (Incus 6.0), which means: ask again.
    async wait(operation: string, deadlineMs: number): Promise<unknown> {
        const deadline = Date.now() + deadlineMs;
        for (;;) {
            if (Date.now() > deadline) {
                throw new IncusError(504, `operation ${operation} did not finish in time`);
            }
            let env: Envelope;
            try {
                env = await this.raw("GET", `${operation}/wait?timeout=30`, undefined, 45_000);
            } catch (err) {
                if (err instanceof IncusError && STILL_RUNNING.test(err.message)) continue;
                throw err;
            }
            const op = env.metadata as { status_code: number; err: string; metadata: unknown };
            if (op.status_code === 200) return op.metadata;
            if (op.status_code === 400 || op.status_code === 401) {
                throw new IncusError(op.status_code, op.err || "operation failed");
            }
        }
    }

    info(): Promise<{ auth: string; api_version: string }> {
        return this.request("GET", "/1.0");
    }

    // Only lab VMs: names the backend gave them (lab-<base36 id>).
    async listInstances(): Promise<IncusInstance[]> {
        const all = await this.request<IncusInstance[]>("GET", "/1.0/instances?recursion=2");
        return all.filter((i) => NAME.test(i.name));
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
                // The NoCloud seed (an ISO labelled cidata) carrying the
                // cloud-init.* config. Without it a VM's cloud-init finds no
                // datasource and ignores the user-data (found on Kali).
                "cloud-init": { type: "disk", source: "cloud-init:config" },
                // mtu must be explicit: Incus 6.0.4 otherwise fails to start the tap.
                eth0: { type: "nic", nictype: "p2p", host_name: vm.tap, hwaddr: vm.mac, mtu: "1500" },
            },
        }, 600_000);
    }

    // Installer ISOs on the host: custom volumes of content type iso
    // (scripts/import-iso.sh puts them there).
    async listIsos(): Promise<{ name: string }[]> {
        const all = await this.request<{ name: string; content_type: string }[]>(
            "GET", "/1.0/storage-pools/default/volumes/custom?recursion=1");
        return all.filter((v) => v.content_type === "iso").map((v) => ({ name: v.name }));
    }

    // Creates a stopped, empty VM with ISOs attached: for installing an OS by
    // hand. The root disk boots first: while it is blank the firmware falls
    // through to the first ISO, and once the installer has put a system on
    // it, it boots that (an ISO ranked first would boot the installer again).
    // Further ISOs (Windows' VirtIO drivers) are only attached. Same NIC as
    // createVm; no cloud-init seed, since nothing in the guest reads one yet.
    async createEmptyVm(vm: {
        name: string; tap: string; mac: string; config: Record<string, string>; diskGiB: number; isos: string[];
    }): Promise<void> {
        if (!NAME.test(vm.name) || !TAP.test(vm.tap) || !MAC.test(vm.mac)) {
            throw new Error(`incus: refusing VM ${vm.name} with tap ${vm.tap} and MAC ${vm.mac}`);
        }
        const isos = Object.fromEntries(vm.isos.map((source, i) => [
            `iso${i}`, { type: "disk", pool: "default", source, ...(i === 0 ? { "boot.priority": "5" } : {}) },
        ]));
        await this.request("POST", "/1.0/instances", {
            name: vm.name,
            type: "virtual-machine",
            source: { type: "none" },
            profiles: [],
            start: false,
            config: vm.config,
            devices: {
                root: { type: "disk", path: "/", pool: "default", size: `${vm.diskGiB}GiB`, "boot.priority": "10" },
                ...isos,
                eth0: { type: "nic", nictype: "p2p", host_name: vm.tap, hwaddr: vm.mac, mtu: "1500" },
            },
        }, 600_000);
    }

    // One VM's config (what security.csm says decides a published image's firmware).
    async instanceConfig(name: string): Promise<Record<string, string>> {
        return (await this.request<{ config: Record<string, string> }>(
            "GET", `/1.0/instances/${encodeURIComponent(name)}`)).config;
    }

    // Publishes a stopped VM's disk as an image under a new alias. Minutes for
    // a large disk.
    async publishImage(name: string, alias: string, properties: Record<string, string>): Promise<void> {
        if (!NAME.test(name)) throw new Error(`incus: refusing to publish ${name}`);
        await this.request("POST", "/1.0/images", {
            source: { type: "instance", name },
            aliases: [{ name: alias }],
            properties,
        }, 30 * 60_000);
    }

    // Idempotent: starting a running VM or stopping a stopped one succeeds
    // (Incus refuses both; the session route starts on every connect).
    async setState(name: string, action: "start" | "stop" | "restart", force = false): Promise<void> {
        try {
            await this.request("PUT", `/1.0/instances/${encodeURIComponent(name)}/state`, { action, timeout: 30, force });
        } catch (err) {
            const already = action === "start" ? /already running/i : action === "stop" ? /already stopped|not running/i : null;
            if (err instanceof IncusError && already?.test(err.message)) return;
            throw err;
        }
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

    // Opens a console session: "vga" is the VM's screen as raw SPICE,
    // "console" its serial port as raw bytes. force takes the console over
    // from any session already attached (Incus refuses a second one). The
    // operation lives as long as its control socket stays open.
    async openConsole(name: string, type: "vga" | "console"): Promise<{ op: string; data: string; control: string }> {
        const env = await this.raw("POST", `/1.0/instances/${encodeURIComponent(name)}/console`, {
            type, width: 0, height: 0, force: true,
        });
        const fds = (env.metadata as { metadata?: { fds?: Record<string, string> } })?.metadata?.fds;
        if (env.type !== "async" || !env.operation || !fds?.["0"] || !fds.control) {
            throw new IncusError(500, "console: no websocket secrets in the response");
        }
        return { op: env.operation, data: fds["0"], control: fds.control };
    }

    // A websocket to an operation (op is its /1.0/operations/<id> path). Incus
    // only accepts it from the certificate that started the operation, so the
    // browser can never connect itself. A VGA session takes one socket per
    // SPICE channel, all with the data secret.
    websocket(op: string, secret: string): WebSocket {
        const url = new URL(`${op}/websocket`, this.cfg.url);
        url.protocol = url.protocol === "http:" ? "ws:" : "wss:";
        url.searchParams.set("secret", secret);
        url.searchParams.set("project", this.project);
        // ws hands these to tls.connect; its typings narrow checkServerIdentity.
        return new WebSocket(url, { ...this.tls, maxPayload: 1 << 20 } as WebSocket.ClientOptions);
    }
}

let shared: IncusClient | undefined;

// The backend's one client, built on first use so that importing a module
// never needs INCUS_* (tests replace IncusClient.fromEnv).
export function incus(): IncusClient {
    shared ??= IncusClient.fromEnv();
    return shared;
}

// Instance config for a VM: the template's size, the image's firmware, a
// cloud-init user "user" with the VM's own password and a serial login, and
// DHCP on the NIC
// with this MAC (labnet answers it). Images saved from Proxmox carry
// properties.firmware=legacy-bios: they boot SeaBIOS (CSM), which Incus only
// allows with Secure Boot off. The network-config is explicit because, once
// cloud-init has a datasource, an image may otherwise bring back a static
// address cached from its Proxmox life (Kali came up as 10.10.10.50).
export function vmConfig(
    template: { cpu: number; memory_mib: number },
    image: Pick<IncusImage, "properties">,
    password: string,
    mac: string,
): Record<string, string> {
    const config: Record<string, string> = {
        "limits.cpu": String(template.cpu),
        "limits.memory": `${template.memory_mib}MiB`,
        // JSON is valid YAML, so the password needs no quoting rules.
        "cloud-init.user-data": "#cloud-config\n" + JSON.stringify({
            user: "user",
            password,
            chpasswd: { expire: false },
            ssh_pwauth: true,
            // A login on the serial port, for the console page's serial view:
            // images need not have one (Kali did not).
            runcmd: [["systemctl", "enable", "--now", "serial-getty@ttyS0.service"]],
        }),
        "cloud-init.network-config": JSON.stringify({
            version: 2,
            ethernets: { lab: { match: { macaddress: mac }, dhcp4: true } },
        }),
    };
    return { ...config, ...firmwareConfig(image.properties?.firmware) };
}

// An image's properties.firmware (or an ISO VM's choice) as VM config:
// "legacy-bios" is SeaBIOS through CSM, which Incus only allows with Secure
// Boot off; "uefi-no-secureboot" is for systems whose boot loader is not
// signed; anything else boots Incus's default, UEFI with Secure Boot.
export function firmwareConfig(firmware: string | undefined): Record<string, string> {
    if (firmware === "legacy-bios") return { "security.csm": "true", "security.secureboot": "false" };
    if (firmware === "uefi-no-secureboot") return { "security.secureboot": "false" };
    return {};
}

// The reverse, for an image published from a VM: the firmware property that
// makes VMs from it boot the way this one does (undefined: the default).
export function firmwareOf(config: Record<string, string>): string | undefined {
    if (config["security.csm"] === "true") return "legacy-bios";
    if (config["security.secureboot"] === "false") return "uefi-no-secureboot";
    return undefined;
}
