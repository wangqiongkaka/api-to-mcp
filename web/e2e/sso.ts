import { expect } from "@playwright/test";
import type { BrowserContext, Page } from "@playwright/test";
import { createHash, randomUUID } from "node:crypto";

export const ssoTestSalt = "browser-tests-only-sso-salt";
export const ssoAdminUsername = "sso_e2e_admin";

export async function setSSOCookies(context: BrowserContext, username: string, userId: string) {
  const signature = createHash("sha1").update(`${username}|${userId}${ssoTestSalt}`).digest("hex").toUpperCase();
  await context.addCookies(Object.entries({
    sysop_privilege_user_name: encodeURIComponent(username),
    sysop_privilege_user_id: encodeURIComponent(userId),
    sysop_privilege_idcode: signature,
  }).map(([name, value]) => ({ name, value, url: "http://127.0.0.1:8089", sameSite: "Lax" as const })));
}

export async function loginSSO(page: Page, username = `browser_${randomUUID()}`, userId = username) {
  await setSSOCookies(page.context(), username, userId);
  await page.goto("/");
  await expect(page.getByRole("heading", { name: "接口库", exact: false })).toBeVisible();
}
