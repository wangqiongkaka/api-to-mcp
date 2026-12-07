import { test, expect } from "@playwright/test";
import { randomUUID } from "node:crypto";
import { setSSOCookies, ssoAdminUsername } from "./sso";

test("管理员在接口库中变更创建人，原创建人随后看不到该接口", async ({ page, browser }, testInfo) => {
  const owner = `owner_${randomUUID().slice(0, 8)}`;
  const name = `owner_${randomUUID().slice(0, 8)}`;
  // 成员创建一份接口，再由管理员登录页面接管。
  const member = await browser.newContext({ baseURL: "http://127.0.0.1:8089" });
  await setSSOCookies(member, owner, owner);
  const created = await member.request.post("/api/tools", { data: {
    name, description: "用于验证创建人变更", method: "GET", url: "http://127.0.0.1:8099/pods",
    timeoutSeconds: 5, parameters: [],
  } });
  expect(created.status()).toBe(201);
  const tool = await created.json();
  try {
    await setSSOCookies(page.context(), ssoAdminUsername, "e2e-admin");
    const me = await (await page.request.get("/api/user/me")).json();
    await page.goto("/");
    await page.getByPlaceholder("搜索名称、描述或地址").fill(name);
    const select = page.getByRole("combobox", { name: "变更创建人" });
    await expect(select).toHaveValue(String(tool.ownerId));

    // 取消确认时不发起变更。
    page.once("dialog", (dialog) => dialog.dismiss());
    await select.selectOption({ label: ssoAdminUsername });
    await expect(select).toHaveValue(String(tool.ownerId));

    page.once("dialog", (dialog) => dialog.accept());
    await select.selectOption({ label: ssoAdminUsername });
    await expect(select).toHaveValue(String(me.id));
    await page.screenshot({ path: testInfo.outputPath("owner-change-table.png"), fullPage: true });

    await page.getByRole("button", { name: "卡片", exact: true }).click();
    await expect(page.locator(".tool-card .owner-select")).toHaveValue(String(me.id));
    await page.screenshot({ path: testInfo.outputPath("owner-change-card.png"), fullPage: true });

    const list = await (await member.request.get("/api/tools")).json();
    expect(list.some((item: { id: number }) => item.id === tool.id)).toBe(false);
  } finally {
    await page.request.delete(`/api/tools/${tool.id}`).catch(() => {});
    await member.close();
  }
});
