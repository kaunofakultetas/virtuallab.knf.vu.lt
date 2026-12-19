// -----------------------------------------------------------
//  [*] End-to-end — a student's VM, from login to its consoles
//
//  Against a running lab (opt-in, see playwright.config.ts):
//
//    E2E_BASE_URL                   the endpoint, e.g. http://localhost:8080
//    E2E_STUDENT_USER / _PASSWORD   a student whose default lab profile
//                                   offers E2E_SSH_TEMPLATE
//    E2E_ADMIN_USER / _PASSWORD     an admin
//    E2E_SSH_TEMPLATE               an SSH template's name (default kali-ssh)
//
//  One VM is built from the SSH template and used for every
//  view (any VM has a screen and a serial console), then
//  deleted. The checks run in order and share it.
// -----------------------------------------------------------

import { expect, test, type Page } from "@playwright/test";

const env = (name: string) => {
    const v = process.env[name];
    if (!v) throw new Error(`${name} must be set`);
    return v;
};
const student = { user: env("E2E_STUDENT_USER"), password: env("E2E_STUDENT_PASSWORD") };
const admin = { user: env("E2E_ADMIN_USER"), password: env("E2E_ADMIN_PASSWORD") };
const sshTemplate = process.env.E2E_SSH_TEMPLATE ?? "kali-ssh";

test.describe.configure({ mode: "serial" });

let vmId: number | undefined;

async function login(page: Page, who: { user: string; password: string }) {
    await page.goto("/login");
    await page.getByLabel("VU ID").fill(who.user);
    await page.getByLabel("Password").fill(who.password);
    await page.getByRole("button", { name: "Login", exact: true }).click();
    await expect(page).not.toHaveURL(/\/login/);
}

test("a student builds a VM, opens its screen, serial console and SSH, and copies its password", async ({ page, context }) => {
    await context.grantPermissions(["clipboard-read", "clipboard-write"]);
    await login(page, student);

    await page.goto("/instances");
    await page.getByRole("button", { name: "New instance" }).click();
    const create = page.getByRole("dialog");
    await create.getByRole("combobox").nth(0).click(); // Lab profile
    await page.getByRole("option").first().click();
    await create.getByRole("combobox").nth(1).click(); // Template
    await page.getByRole("option", { name: sshTemplate }).click();
    await create.getByRole("button", { name: "Create", exact: true }).click();

    const row = page.getByRole("row").filter({ hasText: sshTemplate });
    await expect(row.getByLabel("Connect")).toBeVisible({ timeout: 180_000 });

    // Connect opens the template's own session: an SSH terminal, logged in.
    const [tab] = await Promise.all([context.waitForEvent("page"), row.getByLabel("Connect").click()]);
    await tab.waitForURL(/\/console\/\d+\?kind=ssh$/);
    vmId = Number(/\/console\/(\d+)/.exec(tab.url())![1]);
    const terminal = tab.locator(".xterm-rows");
    // The tab opens as the VM starts; until sshd answers, the bridge's
    // connection fails and the page offers Reconnect.
    const reconnect = tab.getByRole("button", { name: "Reconnect" });
    await expect(async () => {
        if (await reconnect.isVisible()) await reconnect.click();
        await expect(terminal).toContainText("$", { timeout: 10_000 });
    }).toPass({ timeout: 180_000 });
    await tab.locator(".xterm").click();
    await tab.keyboard.type("echo e2e-$((6*7))\n");
    await expect(terminal).toContainText("e2e-42");

    // The screen: spice-html5 draws a canvas once SPICE is up.
    await tab.getByRole("button", { name: "Screen" }).click();
    await expect(tab.locator("#spice-screen canvas")).toBeVisible({ timeout: 60_000 });
    await expect(tab.getByRole("button", { name: "Reconnect" })).toBeHidden();

    // The serial console: attached, and still attached a moment later.
    await tab.getByRole("button", { name: "Serial" }).click();
    await expect(tab.locator(".xterm")).toBeVisible();
    await tab.waitForTimeout(3000);
    await expect(tab.getByRole("button", { name: "Reconnect" })).toBeHidden();
    await tab.close();

    // The password on the clipboard is the VM's, as the API serves it.
    await row.getByLabel("Copy VM password (user: user)").click();
    await expect(page.getByText("log in as user")).toBeVisible();
    const copied = await page.evaluate("navigator.clipboard.readText()");
    const served = await (await page.request.get(`/api/instances/${vmId}`)).json();
    expect(copied).toBe(served.vm_password);
});

test("an admin sees the VM's traffic and edits a profile", async ({ page }) => {
    test.skip(vmId === undefined, "no VM from the student check");
    await login(page, admin);

    await page.goto("/admin/instances");
    const row = page.getByRole("row").filter({ hasText: sshTemplate }).first();
    await row.getByLabel("Traffic (labnet's log for this VM)").click();
    const dialog = page.getByRole("dialog");
    await expect(dialog.getByText("Flows the VM started")).toBeVisible();
    await expect(dialog.getByRole("alert")).toBeHidden(); // labnet answered
    await dialog.getByRole("button", { name: "Close" }).click();

    await page.goto("/admin/lab-profiles");
    await page.getByLabel("Edit profile").first().click();
    const description = `Edited by the e2e check ${Date.now()}`;
    await page.getByLabel("Description").fill(description);
    await page.getByRole("button", { name: "Save" }).click();
    await expect(page.getByRole("dialog")).toBeHidden();
    await expect(page.getByRole("table").getByText(description)).toBeVisible();
});

test.afterAll(async ({ browser }) => {
    if (vmId === undefined) return;
    const page = await browser.newPage();
    await login(page, student);
    expect((await page.request.delete(`/api/instances/${vmId}`)).ok()).toBe(true);
    await page.close();
});
