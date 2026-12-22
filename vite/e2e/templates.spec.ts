// -----------------------------------------------------------
//  [*] End-to-end — every template on a real host
//
//  Opt-in, like lab.spec.ts, and only when E2E_TEMPLATES
//  names the templates to check, as name:kind pairs:
//
//    E2E_TEMPLATES=kali:ssh,openvas:web,win10:screen
//
//  As the admin (exempt from the VM limit), each template
//  gets a VM, which must run, show its screen (a screenshot
//  is attached for checking logins by eye), attach a serial
//  console, and answer its session: a shell for ssh, a page
//  through :8888 for web. The VM is deleted after.
// -----------------------------------------------------------

import { expect, test, type Page } from "@playwright/test";

const templates = (process.env.E2E_TEMPLATES ?? "")
    .split(",")
    .filter(Boolean)
    .map((pair) => {
        const [name, kind] = pair.split(":");
        return { name, kind: (kind ?? "screen") as "ssh" | "web" | "screen" };
    });

test.skip(templates.length === 0, "set E2E_TEMPLATES to check templates");

async function login(page: Page) {
    await page.goto("/login");
    await page.getByLabel("VU ID").fill(process.env.E2E_ADMIN_USER ?? "");
    await page.getByLabel("Password").fill(process.env.E2E_ADMIN_PASSWORD ?? "");
    await page.getByRole("button", { name: "Login", exact: true }).click();
    await expect(page).not.toHaveURL(/\/login/);
}

for (const t of templates) {
    test(`template ${t.name} (${t.kind})`, async ({ page, context }, info) => {
        test.setTimeout(600_000);
        await login(page);
        const all = await (await page.request.get("/api/templates")).json();
        const template = all.find((x: { name: string }) => x.name === t.name);
        expect(template, `a template named ${t.name}`).toBeTruthy();
        const profiles = await (await page.request.get("/api/lab-profiles")).json();
        const profile = profiles.find((p: { templates: { id: number }[] }) => p.templates.some(({ id }) => id === template.id));
        expect(profile, `a lab profile offering ${t.name}`).toBeTruthy();

        const created = await page.request.post("/api/instances", { data: { profile_id: profile.id, template_id: template.id } });
        expect(created.ok(), await created.text()).toBe(true);
        const { id } = await created.json();
        try {
            await expect.poll(async () => (await (await page.request.get(`/api/instances/${id}`)).json()).status, { timeout: 300_000 }).toBe("running");

            const screen = await context.newPage();
            await screen.goto(`/console/${id}?kind=screen`);
            await expect(screen.locator("#spice-screen canvas")).toBeVisible({ timeout: 120_000 });
            await screen.waitForTimeout(90_000); // to the login screen
            await info.attach(`${t.name}-screen`, { body: await screen.screenshot(), contentType: "image/png" });

            await screen.getByRole("button", { name: "Serial" }).click();
            await expect(screen.locator(".xterm")).toBeVisible();
            await screen.waitForTimeout(3000);
            await expect(screen.getByRole("button", { name: "Reconnect" })).toBeHidden();
            await screen.close();

            if (t.kind === "ssh") {
                const term = await context.newPage();
                await term.goto(`/console/${id}?kind=ssh`);
                const reconnect = term.getByRole("button", { name: "Reconnect" });
                await expect(async () => {
                    if (await reconnect.isVisible()) await reconnect.click();
                    await expect(term.locator(".xterm-rows")).toContainText("$", { timeout: 10_000 });
                }).toPass({ timeout: 180_000 });
                await term.close();
            }
            if (t.kind === "web") {
                const host = new URL(page.url()).hostname;
                // The session POST sets the signed target cookie; page.request shares the context's jar.
                expect((await page.request.post(`/api/instances/${id}/session`)).ok()).toBeTruthy();
                const web = await context.newPage();
                await expect(async () => {
                    const res = await web.goto(`https://${host}:8888/.virtual-lab/enter`);
                    expect(res?.status() ?? 0).toBeLessThan(500);
                }).toPass({ timeout: 300_000 });
                await info.attach(`${t.name}-web`, { body: await web.screenshot(), contentType: "image/png" });
                await web.close();
            }
        } finally {
            await page.request.delete(`/api/instances/${id}`);
        }
    });
}
