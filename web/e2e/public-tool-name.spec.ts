import { test, expect } from "@playwright/test";
import { randomUUID } from "node:crypto";
import { loginSSO, setSSOCookies, ssoAdminUsername } from "./sso";

test("成员在工作台看到公共接口原名", async ({ page, browser, baseURL }, testInfo) => {
  const name = `querySwitchMissPkt_${randomUUID().slice(0, 6)}`;
  const admin = await browser.newContext({ baseURL });
  try {
    await setSSOCookies(admin, ssoAdminUsername, "e2e-admin");
    const created = await admin.request.post("/api/tools", { data: {
      name, description: "查询交换机网口丢包信息", method: "GET",
      url: "http://127.0.0.1:8099/pods", timeoutSeconds: 5, parameters: [],
    } });
    expect(created.status()).toBe(201);
    const { id } = await created.json();
    const path = `/api/tools/${id}`;
    try {
      expect((await admin.request.patch(`${path}/visibility`, { data: { public: true } })).ok()).toBe(true);
      expect((await admin.request.post(`${path}/publish`, { data: { published: true } })).ok()).toBe(true);

      await loginSSO(page);
      await page.getByPlaceholder("搜索名称、描述或地址").fill(name);
      const row = page.getByRole("row").filter({ has: page.getByRole("button", { name, exact: true }) });
      await expect(row.getByText("公共", { exact: true })).toBeVisible();
      await page.screenshot({ path: testInfo.outputPath("public-tool-list.png") });

      await page.getByRole("button", { name: "卡片", exact: true }).click();
      await page.getByRole("listitem").getByRole("button", { name, exact: true }).click();
      await expect(page.locator(".editor-title")).toHaveText(name);
      await expect(page.locator(".schema-preview")).toContainText(`"name": "${name}.public.${id}"`);
    } finally {
      await admin.request.delete(path);
    }
  } finally {
    await admin.close();
  }
});
