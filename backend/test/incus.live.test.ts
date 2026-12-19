// -----------------------------------------------------------
//  [*] Tests — the Incus client against a real Incus
//
//  Opt-in: runs only when INCUS_URL is set (and
//  INCUS_CERT_DIR holds client.crt, client.key, server.crt),
//  e.g. against the scratch VM:
//
//    ./labnet/spike/scratch-vm.sh incus   # prints both
//    INCUS_URL=... INCUS_CERT_DIR=... npm test
//
//  Needs the image alias t-alpine in project "lab". Never
//  runs in CI.
// -----------------------------------------------------------

import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { IncusClient, IncusError, vmConfig } from "../src/incus";

const skip = process.env.INCUS_URL ? false : "INCUS_URL is not set";

test("a VM's whole life on a real Incus", { skip, timeout: 600_000 }, async () => {
    const c = IncusClient.fromEnv();
    const id = randomBytes(3).toString("hex");
    const vm = { name: `lab-t${id}`, image: "t-alpine", tap: `lnt-t${id}`, mac: `02:00:0a:c8:fe:${id.slice(0, 2)}` };
    try {
        assert.equal((await c.info()).auth, "trusted");
        assert.ok((await c.listImages()).some((i) => i.aliases.some((a) => a.name === "t-alpine")), "t-alpine is listed");

        const config = { ...vmConfig({ cpu: 1, memory_mib: 512 }, { properties: {} }, "s3cret-pw", vm.mac), "security.secureboot": "false" };
        await c.createVm({ ...vm, config });
        await c.setState(vm.name, "start");
        await c.setState(vm.name, "start"); // already running: a no-op
        assert.equal((await c.getState(vm.name)).status, "Running");

        const listed = (await c.listInstances()).find((i) => i.name === vm.name);
        assert.equal(listed?.status, "Running");
        assert.equal(listed?.config["limits.memory"], "512MiB");
        assert.match(listed?.config["cloud-init.user-data"] ?? "", /s3cret-pw/);
        // What the incus_* gauges can rely on without an agent in the guest.
        console.log("live state fields:", JSON.stringify({
            cpu: listed?.state?.cpu, memory: listed?.state?.memory, disk: listed?.state?.disk,
        }));
        // A VM's state has no network section without incus-agent in the
        // guest; the running NIC is in the instance's volatile config.
        const raw = (c as unknown as { request: (m: string, p: string) => Promise<any> }).request.bind(c);
        const inst = await raw("GET", `/1.0/instances/${vm.name}`);
        assert.equal(inst.config["volatile.eth0.host_name"], vm.tap);
        assert.deepEqual(inst.devices.eth0, { type: "nic", nictype: "p2p", host_name: vm.tap, hwaddr: vm.mac, mtu: "1500" });

        await c.setState(vm.name, "restart", true);
        await c.setState(vm.name, "stop", true);
        await c.setState(vm.name, "stop", true); // already stopped: a no-op
        assert.equal((await c.getState(vm.name)).status, "Stopped");
    } finally {
        await c.deleteVm(vm.name);
        await c.deleteVm(vm.name); // already gone: fine
        await c.close();
    }
});

// The macvlan gap: the lab project refuses any NIC with a parent, so even a
// request the client would never build is refused by Incus itself.
test("the lab project refuses a macvlan NIC", { skip, timeout: 120_000 }, async () => {
    const c = IncusClient.fromEnv();
    try {
        const raw = (c as unknown as { request: (m: string, p: string, b: unknown) => Promise<unknown> }).request.bind(c);
        await assert.rejects(
            raw("POST", "/1.0/instances", {
                name: "lab-macvlan", type: "virtual-machine", source: { type: "image", alias: "t-alpine" }, profiles: [],
                devices: {
                    root: { type: "disk", path: "/", pool: "default" },
                    eth0: { type: "nic", nictype: "macvlan", parent: "enp1s0" },
                },
            }),
            (e: unknown) => e instanceof IncusError && /Network not allowed in project/.test(e.message),
        );
    } finally {
        await c.deleteVm("lab-macvlan");
        await c.close();
    }
});

test("a server certificate that is not the pinned one is refused", { skip }, async () => {
    const dir = process.env.INCUS_CERT_DIR!;
    const c = new IncusClient({
        url: process.env.INCUS_URL!,
        cert: fs.readFileSync(path.join(dir, "client.crt"), "utf-8"),
        key: fs.readFileSync(path.join(dir, "client.key"), "utf-8"),
        serverCert: fs.readFileSync(path.join(__dirname, "fixtures", "incus-other.crt"), "utf-8"),
    });
    try {
        await assert.rejects(c.info());
    } finally {
        await c.close();
    }
});
