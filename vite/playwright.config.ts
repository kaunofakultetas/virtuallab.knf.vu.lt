// -----------------------------------------------------------
//  [*] Tooling — Playwright, for the end-to-end checks in e2e/
//
//  Opt-in: they need the whole lab running (backend, labnet,
//  Incus with a real template image, the ssh-bridge, and an
//  endpoint in front), so they run against E2E_BASE_URL and
//  never in CI. See e2e/lab.spec.ts for the variables and
//  labnet/spike/e2e.Caddyfile for the scratch VM setup.
// -----------------------------------------------------------

import { defineConfig, devices } from "@playwright/test";

if (!process.env.E2E_BASE_URL) {
    console.log("The end-to-end checks are opt-in: set E2E_BASE_URL (see e2e/lab.spec.ts).");
    process.exit(0);
}

export default defineConfig({
    testDir: "e2e",
    workers: 1,
    timeout: 300_000, // a VM is built and booted
    expect: { timeout: 30_000 },
    reporter: "list",
    use: {
        baseURL: process.env.E2E_BASE_URL,
        // A test host's endpoint uses Caddy's internal CA (install.sh without --acme-email).
        ignoreHTTPSErrors: true,
        trace: "retain-on-failure",
        ...devices["Desktop Chrome"],
    },
});
