// -----------------------------------------------------------
//  [*] The isolation matrix on real VMs
//
//  labnet/nstest checks every rule with simulated VMs in
//  network namespaces; this checks the same rows on a real
//  lab host, with real VMs from a real template, through the
//  real backend. Run by Compose's "matrix" profile (on the
//  "isolated" network for the backend and the database, and
//  on "lab-access" for the VMs' session ports, like the
//  ssh-bridge): scripts/lab-remote.sh matrix.
//
//  It makes its own users (admins: exempt from the VM limit;
//  a role changes nothing in the network), a small copy of an
//  SSH template, two lab profiles and five VMs, probes from
//  inside the VMs over SSH, prints a table, and removes all
//  of it, also when a row fails. Exit 0 when every row
//  passes.
//
//    MATRIX_IMAGE        the image alias (default attacker-kali-template)
//    MATRIX_ALLOWED      the allowlisted domain probed (default www.kali.org)
//    MATRIX_HOST_IP      the host's campus address, probed as blocked
// -----------------------------------------------------------

import { createHmac, randomBytes, randomInt } from "node:crypto";
import net from "node:net";
import pg from "pg";
import ssh2 from "ssh2";

const env = (k, d) => process.env[k] || d;
const BACKEND = env("BACKEND_URL", "http://virtual-lab-backend:3000");
const IMAGE = env("MATRIX_IMAGE", "attacker-kali-template");
const ALLOWED = env("MATRIX_ALLOWED", "www.kali.org");
const HOST_IP = env("MATRIX_HOST_IP", "");
const run = randomBytes(3).toString("hex");
const db = new pg.Pool({ connectionString: process.env.DATABASE_URL });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const log = (...a) => console.log(`[matrix] ${a.join(" ")}`);

// ---- the backend's API, as our own users -----------------------------------------

const b64 = (o) => Buffer.from(JSON.stringify(o)).toString("base64url");
function jwt(vu_id) {
    const body = `${b64({ alg: "HS256", typ: "JWT" })}.${b64({ vu_id, role: "admin", exp: Math.floor(Date.now() / 1000) + 3600 })}`;
    return `${body}.${createHmac("sha256", process.env.BACKEND_JWT_SECRET).update(body).digest("base64url")}`;
}
async function api(who, method, path, body) {
    const res = await fetch(BACKEND + path, {
        method,
        headers: { cookie: `token=${jwt(who)}`, ...(body ? { "content-type": "application/json" } : {}) },
        body: body ? JSON.stringify(body) : undefined,
    });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${path}: ${res.status} ${text.slice(0, 200)}`);
    return text ? JSON.parse(text) : null;
}

// ---- SSH into a VM ------------------------------------------------------------------

function connect(vm, tries = 36) {
    return new Promise((resolve, reject) => {
        const attempt = (left) => {
            const c = new ssh2.Client();
            c.on("ready", () => resolve(c));
            c.on("error", (err) => {
                if (left > 0 && err.level !== "client-authentication") return setTimeout(() => attempt(left - 1), 5000);
                reject(new Error(`ssh ${vm.name}: ${err.message}`));
            });
            c.connect({ host: vm.ipv4, port: 22, username: "user", password: vm.password, readyTimeout: 10000, hostVerifier: () => true });
        };
        attempt(tries);
    });
}
function sh(vm, cmd, timeoutMs = 20000) {
    return new Promise((resolve) => {
        vm.ssh.exec(cmd, (err, stream) => {
            if (err) return resolve({ code: -1, out: err.message });
            let out = "";
            const t = setTimeout(() => { stream.close(); resolve({ code: -2, out: out + " [timeout]" }); }, timeoutMs);
            stream.on("data", (d) => (out += d)).stderr.on("data", (d) => (out += d));
            stream.on("close", (code) => { clearTimeout(t); resolve({ code, out: out.trim() }); });
        });
    });
}
// A TCP connect from inside a VM: true if it opened (a refusal also proves a
// path, so the probe targets ports something listens on).
const tcp = async (vm, ip, port) => (await sh(vm, `timeout 4 bash -c 'echo > /dev/tcp/${ip}/${port}' && echo OPEN`)).out.includes("OPEN");
const ping = async (vm, ip) => (await sh(vm, `ping -c1 -W2 ${ip} >/dev/null && echo UP`)).out.includes("UP");
// From this container (lab-access), like the ssh-bridge.
const fromAccess = (ip, port) => new Promise((resolve) => {
    const s = net.connect({ host: ip, port, timeout: 4000 });
    s.on("connect", () => { s.destroy(); resolve(true); });
    s.on("timeout", () => { s.destroy(); resolve(false); });
    s.on("error", () => resolve(false));
});

// ---- the rows -------------------------------------------------------------------------

const rows = [];
async function row(area, what, expect, check) {
    let got, note = "";
    try {
        got = await check();
        if (typeof got === "object") ({ got, note } = got);
    } catch (err) {
        got = undefined;
        note = err.message;
    }
    const pass = got === expect;
    rows.push({ area, what, expect, got, pass, note });
    log(`${pass ? "pass" : "FAIL"}  ${area}: ${what} (want ${expect ? "reach" : "blocked"}${note ? `; ${note}` : ""})`);
}

// The labnet decision behind a block, from its port log (GET /traffic).
async function lastReason(vm, after) {
    const log_ = await api(admin, "GET", `/instances/${vm.id}/traffic`).catch(() => null);
    const e = (log_?.entries ?? []).filter((x) => new Date(x.time) >= after).pop();
    return e ? e.reason : "";
}

// ---- setup ------------------------------------------------------------------------------

const vuid = () => String(randomInt(800000000, 899999999));
const admin = vuid(), s1 = vuid(), s2 = vuid();
const made = { profiles: [], template: null, vms: [], peering: null };

async function setup() {
    await db.query(`INSERT INTO users (vu_id, password, role) VALUES ($1,NULL,'admin'),($2,NULL,'admin'),($3,NULL,'admin')`, [admin, s1, s2]);
    const tpl = await api(admin, "POST", "/templates", {
        type: "student_vm", name: `matrix-${run}`, image: IMAGE, cpu: 1, memory_mib: 2048, connection_type: "ssh", connection_config: {},
    });
    made.template = tpl.id;
    const profile = async (name, allow_same_group, domains) =>
        (await api(admin, "POST", "/lab-profiles", { name: `matrix-${run}-${name}`, allow_same_group, template_ids: [tpl.id], domains })).id;
    const P = await profile("P", true, [{ domain: ALLOWED, include_subdomains: true }]);
    const Q = await profile("Q", false, []);
    made.profiles.push(P, Q);

    const want = [["A1", s1, P], ["A2", s1, P], ["B1", s2, P], ["C1", s1, Q], ["C2", s1, Q]];
    const vms = {};
    for (const [name, owner, profile_id] of want) {
        const { id } = await api(owner, "POST", "/instances", { profile_id, template_id: tpl.id });
        made.vms.push({ id, owner });
        vms[name] = { name, id, owner };
        log(`built ${name} (instance ${id})`);
    }
    for (const vm of Object.values(vms)) {
        const i = await api(vm.owner, "GET", `/instances/${vm.id}`);
        Object.assign(vm, { ipv4: i.ipv4, password: i.vm_password, group: i.network_group_id, slot: i.network_group_slot });
    }
    log("waiting for the VMs to boot and answer SSH");
    await Promise.all(Object.values(vms).map(async (vm) => (vm.ssh = await connect(vm))));
    return vms;
}

async function cleanup() {
    for (const { id, owner } of made.vms) await api(owner, "DELETE", `/instances/${id}`).catch((e) => log("cleanup:", e.message));
    for (const id of made.profiles) await api(admin, "DELETE", `/lab-profiles/${id}`).catch((e) => log("cleanup:", e.message));
    if (made.template) await api(admin, "DELETE", `/templates/${made.template}`).catch((e) => log("cleanup:", e.message));
    await db.query(`DELETE FROM users WHERE vu_id = ANY($1)`, [[admin, s1, s2]]).catch((e) => log("cleanup:", e.message));
}

// ---- the matrix -------------------------------------------------------------------------

async function matrix(v) {
    const { A1, A2, B1, C1, C2 } = v;
    const gw = (vm) => `10.200.${vm.slot}.1`;

    await row("DHCP", "A1 has its derived address", true, async () => (await sh(A1, "ip -4 -o addr")).out.includes(` ${A1.ipv4}/`));
    await row("Gateway", "A1 pings its gateway", true, () => ping(A1, gw(A1)));
    await row("DNS", "A1 resolves a name through the gateway", true, async () => (await sh(A1, "getent hosts example.com")).code === 0);

    await row("Same group", "A1 -> A2 (same-group on), TCP 22", true, () => tcp(A1, A2.ipv4, 22));
    await row("Same group", "A1 pings A2", true, () => ping(A1, A2.ipv4));
    await row("Same group", "C1 -> C2 (same-group off), TCP 22", false, () => tcp(C1, C2.ipv4, 22));

    await row("Cross group", "A1 -> B1 (another owner), TCP 22", false, () => tcp(A1, B1.ipv4, 22));
    await row("Cross group", "A1 -> C1 (another profile), TCP 22", false, () => tcp(A1, C1.ipv4, 22));
    await api(admin, "POST", "/network/peerings", { group_a_id: A1.group, group_b_id: B1.group });
    made.peering = [A1.group, B1.group];
    await sleep(2000);
    await row("Peering", "A1 -> B1 once their groups are peered", true, () => tcp(A1, B1.ipv4, 22));
    await row("Peering", "B1 -> A1 once peered", true, () => tcp(B1, A1.ipv4, 22));
    await api(admin, "DELETE", `/network/peerings/${A1.group}/${B1.group}`);
    made.peering = null;
    await sleep(2000);
    await row("Peering", "A1 -> B1 after the peering is removed", false, () => tcp(A1, B1.ipv4, 22));

    const curl = (url) => sh(A1, `curl -sS -o /dev/null -w '%{http_code}' --max-time 12 ${url}`);
    await row("Egress", `A1 -> https://${ALLOWED} (allowlisted)`, true, async () => /^[23]\d\d$/.test((await curl(`https://${ALLOWED}/`)).out));
    for (const [what, url] of [["https://example.com (not allowlisted)", "https://example.com/"], ["http://example.com (not allowlisted)", "http://example.com/"], ["https://1.1.1.1 (an address, no name)", "https://1.1.1.1/"]]) {
        const t = new Date();
        await row("Egress", `A1 -> ${what}`, false, async () => {
            const r = await curl(url);
            return { got: /^[23]\d\d$/.test(r.out), note: await lastReason(A1, t) };
        });
    }
    {
        const t = new Date();
        await row("Egress", "A1 -> QUIC (UDP 443)", false, async () => {
            await sh(A1, "bash -c 'for i in 1 2 3; do echo x > /dev/udp/1.1.1.1/443; done'");
            await sleep(1000);
            const reason = await lastReason(A1, t);
            return { got: reason !== "quic-denied", note: reason || "no decision logged" };
        });
    }
    await row("Egress", "A1 -> an outside DNS server (8.8.8.8)", false, async () => (await sh(A1, "dig +time=2 +tries=1 @8.8.8.8 example.com A | grep -q 'status: NOERROR' && echo OK")).out.includes("OK"));

    await row("Host", "A1 -> the Access address 10.200.255.2:22", false, () => tcp(A1, "10.200.255.2", 22));
    await row("Host", "A1 -> its gateway's TCP 22", false, () => tcp(A1, gw(A1), 22));
    await row("Host", "A1 -> the Docker external network 10.10.12.1:443", false, () => tcp(A1, "10.10.12.1", 443));
    await row("Host", "A1 -> the Incus API 10.10.13.1:8443", false, () => tcp(A1, "10.10.13.1", 8443));
    if (HOST_IP) await row("Host", `A1 -> the host's campus address ${HOST_IP}:443`, false, () => tcp(A1, HOST_IP, 443));

    await sh(A1, "nohup python3 -m http.server 8081 >/dev/null 2>&1 &");
    await sleep(1500);
    await row("Access", "the session port (A1:22), as the ssh-bridge", true, () => fromAccess(A1.ipv4, 22));
    await row("Access", "a port that is not the session port (A1:8081)", false, () => fromAccess(A1.ipv4, 8081));
    await row("Same group", "A2 -> A1:8081 (the same listener)", true, () => tcp(A2, A1.ipv4, 8081));

    const spoof = `10.200.${A1.slot}.250`;
    const sudo = await sh(A1, `sudo -n ip addr add ${spoof}/24 dev $(ip -o -4 route show default | awk '{print $5}') && echo ADDED`);
    if (sudo.out.includes("ADDED")) {
        await row("Spoofing", `A1 as ${spoof} -> A2`, false, async () => (await sh(A1, `ping -c1 -W2 -I ${spoof} ${A2.ipv4} >/dev/null && echo UP`)).out.includes("UP"));
        await sh(A1, `sudo -n ip addr del ${spoof}/24 dev $(ip -o -4 route show default | awk '{print $5}')`);
    } else {
        rows.push({ area: "Spoofing", what: "skipped: the image gives user no passwordless sudo", expect: false, got: false, pass: true, note: "" });
        log("skip  Spoofing: no passwordless sudo in this image");
    }
}

// ---- main -------------------------------------------------------------------------------

let vms;
try {
    log(`run ${run}: image ${IMAGE}, allowlisted ${ALLOWED}`);
    vms = await setup();
    await matrix(vms);
} catch (err) {
    log("ERROR", err.message);
    rows.push({ area: "Setup", what: err.message, expect: true, got: false, pass: false, note: "" });
} finally {
    for (const vm of Object.values(vms ?? {})) vm.ssh?.end();
    if (made.peering) await api(admin, "DELETE", `/network/peerings/${made.peering[0]}/${made.peering[1]}`).catch(() => {});
    log("removing what the matrix made");
    await cleanup();
    await db.end();
}

console.log("\n| Area | Row | Want | Result |\n|---|---|---|---|");
for (const r of rows) console.log(`| ${r.area} | ${r.what} | ${r.expect ? "reach" : "blocked"} | ${r.pass ? "pass" : "**FAIL**"}${r.note ? ` (${r.note})` : ""} |`);
const failed = rows.filter((r) => !r.pass).length;
console.log(`\n${rows.length - failed}/${rows.length} rows pass`);
process.exit(failed ? 1 : 0);
