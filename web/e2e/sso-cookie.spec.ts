import { test, expect } from "@playwright/test";
import { loginSSO } from "./sso";
import { resolve } from "node:path";

test("附带 SSO Cookie 的域名限制、保存和登录失效提示", async ({ page }) => {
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

  await page.getByRole("button", { name: "SSO Cookie 说明" }).focus();
  await expect(page.getByRole("tooltip").filter({ hasText: "无需另填 Cookie 请求头" })).toBeVisible();
  // 上游凭据链路由 Go 集成测试验证；这里模拟其响应，核对页面呈现。
  const result = {
    statusCode: 401,
    body: JSON.stringify({ error: "未登录" }),
    contentType: "application/json",
    durationMs: 12,
    hint: "上游返回 401，SSO 登录状态可能已失效，请重新登录并访问工作台更新 Cookie；平台未自动重试，写操作请先核实上游执行状态。",
  };
  let calls = 0;
  await page.route("**/api/tools/*/call", async (route) => {
    calls++;
    await route.fulfill({ json: result });
  });
  await page.getByRole("button", { name: "调试", exact: true }).click();
  await page.getByRole("button", { name: "发送请求" }).click();
  await expect(page.locator(".call-result")).toContainText("HTTP 401");
  await expect(page.locator(".call-result [role=status]")).toHaveText(result.hint);
  await expect(page.locator(".call-result pre")).toContainText("未登录");
  expect(calls).toBe(1);
  await page.locator(".call-panel").screenshot({ path: resolve(import.meta.dirname, "../../docs/screenshots/sso-cookie-expired.png") });

  const item = {
    id: 90001,
    toolName: "ssoCookieCall",
    method: "POST",
    description: "更新主机记录",
    requester: "测试申请人",
    approver: "测试审批人",
    status: "upstream_error",
    canDecide: false,
    createdAt: new Date().toISOString(),
    expiresAt: new Date(Date.now() + 86400000).toISOString(),
    arguments: { host_ip: "192.0.2.1" },
    result,
  };
  await page.route("**/api/approvals", (route) => route.fulfill({ json: [item] }));
  await page.route("**/api/approvals/90001", (route) => route.fulfill({ json: item }));
  await page.getByRole("button", { name: /^✓?审批/ }).click();
  await page.getByRole("button", { name: "详情" }).click();
  await expect(page.locator(".approval-detail [role=status]")).toHaveText(result.hint);
  await expect(page.locator(".approval-detail")).toContainText("HTTP 401");
  await page.locator(".approval-detail").screenshot({ path: resolve(import.meta.dirname, "../../docs/screenshots/sso-cookie-approval-expired.png") });
});
