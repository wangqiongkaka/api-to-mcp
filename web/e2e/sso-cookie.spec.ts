import { test, expect } from "@playwright/test";
import { loginSSO } from "./sso";

test("附带 SSO Cookie 仅允许 yy.com 地址并随配置保存", async ({ page }) => {
  await loginSSO(page);
  await page.getByRole("button", { name: "使用 Pod 查询示例" }).click();
  const sso = page.getByLabel("附带调用者 SSO 登录 Cookie");
  await expect(sso).not.toBeChecked();
  await page.getByLabel("接口地址", { exact: true }).fill("http://127.0.0.1:8099/pods");
  await sso.check();
  await page.getByRole("button", { name: "保存草稿" }).click();
  await expect(page.getByText("附带 SSO Cookie 仅支持 yy.com 及其子域的接口地址")).toBeVisible();

  await page.getByLabel("接口地址", { exact: true }).fill("https://api.yy.com/pods");
  await page.getByRole("button", { name: "保存草稿" }).click();
  await expect(page.getByRole("button", { name: "发送请求" })).toBeEnabled();
  await page.reload();
  await page.getByRole("button", { name: "配置", exact: true }).click();
  await expect(page.getByLabel("附带调用者 SSO 登录 Cookie")).toBeChecked();
  await page.locator(".url-field").screenshot({ path: "test-results/sso-cookie.png" });
});
