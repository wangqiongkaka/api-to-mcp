import { test, expect } from "@playwright/test";
import { randomUUID } from "node:crypto";
import { resolve } from "node:path";
import { loginSSO, setSSOCookies, ssoAdminUsername } from "./sso";

const loginPattern = "https://s.sysop.yy.com/login.html**";
async function mockLogin(page: import("@playwright/test").Page) {
  await page.route(loginPattern, route => route.fulfill({
    contentType: "text/html; charset=utf-8",
    body: "<h1>YY SSO 测试登录页</h1>",
  }));
}

test("未登录页面由后端跳转 SSO 并保留路径和查询", async ({ page }) => {
  const response = await page.request.get("/editor?filter=a%26b", { maxRedirects: 0 });
  expect(response.status()).toBe(302);
  const target = new URL(response.headers().location);
  expect(target.origin).toBe("https://s.sysop.yy.com");
  expect(target.searchParams.get("callback")).toBe("http://127.0.0.1:8089/editor?filter=a%26b");
});

for (const status of [200, 401]) {
  test(`初始认证 ${status} 未登录时跳转且不加载业务数据`, async ({ page }) => {
    const name = `bootstrap_${randomUUID()}`;
    await setSSOCookies(page.context(), name, name);
    await mockLogin(page);
    const businessRequests: string[] = [];
    page.on("request", request => {
      if (/\/api\/(tools|approvals|settings|grafana)/.test(request.url())) businessRequests.push(request.url());
    });
    await page.route("**/api/user/me", route => route.fulfill({
      status,
      json: { authenticated: false, error: "unauthorized", loginUrl: "https://s.sysop.yy.com/login.html" },
    }));
    await page.goto("/#approvals");
    await expect(page.getByRole("heading", { name: "YY SSO 测试登录页" })).toBeVisible();
    expect(new URL(page.url()).searchParams.get("callback")).toBe("http://127.0.0.1:8089/#approvals");
    expect(businessRequests).toEqual([]);
  });
}

test("后续 API 的 401 触发 SSO 跳转", async ({ page }) => {
  await loginSSO(page);
  await mockLogin(page);
  await page.context().clearCookies();
  await page.getByRole("button", { name: "连接与令牌", exact: true }).click();
  await expect(page.getByRole("heading", { name: "YY SSO 测试登录页" })).toBeVisible();
  expect(new URL(page.url()).searchParams.get("callback")).toBe("http://127.0.0.1:8089/");
});

test("认证服务异常显示原因，支持重试且无手机溢出", async ({ page }) => {
  const name = `retry_${randomUUID()}`;
  await setSSOCookies(page.context(), name, name);
  await page.route("**/api/user/me", route => route.fulfill({status: 503, json: {error: "身份验证暂时不可用"}}));
  await page.goto("/");
  await expect(page.getByRole("heading", {name: "YY 统一登录"})).toBeVisible();
  await expect(page.getByRole("alert")).toHaveText("身份验证暂时不可用");
  await expect(page.getByLabel("密码", {exact:true})).toHaveCount(0);
  await page.screenshot({path: resolve(import.meta.dirname, "../../docs/screenshots/sso-unavailable-desktop.png"), fullPage: true});
  await page.setViewportSize({width:393,height:852});
  await page.screenshot({path: resolve(import.meta.dirname, "../../docs/screenshots/sso-unavailable-mobile.png"), fullPage: true});
  expect(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth)).toBe(true);
  await page.unroute("**/api/user/me");
  await page.getByRole("button", {name: "重新验证"}).click();
  await expect(page.getByRole("heading", {name: "接口库"})).toBeVisible();
});

test("禁用账号显示错误，不循环跳转", async ({ page }) => {
  const name = `disabled_${randomUUID()}`;
  await setSSOCookies(page.context(), name, name);
  await page.route("**/api/user/me", route => route.fulfill({status:403,json:{error:"账号已被停用，请联系管理员"}}));
  await page.goto("/");
  await expect(page.getByRole("alert")).toHaveText("账号已被停用，请联系管理员");
  await expect(page.getByRole("heading",{name:"YY 统一登录"})).toBeVisible();
  expect(new URL(page.url()).origin).toBe("http://127.0.0.1:8089");
});

test("不同 SSO 账号的本地视图偏好隔离", async ({ page }) => {
  const alice = `view_alice_${randomUUID()}`;
  const bob = `view_bob_${randomUUID()}`;
  await loginSSO(page, alice);
  const views = page.getByRole("group",{name:"视图模式"});
  await views.getByRole("button",{name:"卡片"}).click();
  await loginSSO(page, bob);
  await expect(views.getByRole("button",{name:"列表"})).toHaveAttribute("aria-pressed","true");
  await loginSSO(page, alice);
  await expect(views.getByRole("button",{name:"卡片"})).toHaveAttribute("aria-pressed","true");
  const username = page.locator(".user-box strong");
  await expect(username).toHaveAttribute("title", alice);
  await expect(username).toHaveCSS("white-space", "nowrap");
  await page.screenshot({path: resolve(import.meta.dirname, "../../docs/screenshots/sso-workspace-desktop.png"), fullPage: true});
  await page.setViewportSize({width:393,height:852});
  expect(await page.evaluate(()=>document.documentElement.scrollWidth<=window.innerWidth)).toBe(true);
  await page.screenshot({path: resolve(import.meta.dirname, "../../docs/screenshots/sso-workspace-mobile.png"), fullPage: true});
});

test("令牌页拆分个人令牌与管理员其他用户令牌视图", async ({ page }) => {
  const member = `token_member_${randomUUID().slice(0, 8)}`;
  const memberTokenName = `成员令牌_${randomUUID().slice(0, 6)}`;
  const adminTokenName = `管理员令牌_${randomUUID().slice(0, 6)}`;

  await loginSSO(page, member);
  await page.getByRole("button", { name: "连接与令牌", exact: true }).click();
  const myPanel = page.getByRole("region", { name: "我的访问令牌" });
  const otherPanel = page.getByRole("region", { name: "其他用户访问令牌" });
  await expect(myPanel).toBeVisible();
  await expect(otherPanel).toHaveCount(0);
  await myPanel.getByLabel("令牌名称").fill(memberTokenName);
  await myPanel.getByRole("button", { name: "创建令牌", exact: true }).click();
  await expect(myPanel.getByRole("cell", { name: memberTokenName })).toBeVisible();

  await loginSSO(page, ssoAdminUsername, "e2e-admin");
  await page.getByRole("button", { name: "连接与令牌", exact: true }).click();
  await expect(myPanel).toBeVisible();
  await expect(otherPanel).toBeVisible();
  await myPanel.getByLabel("令牌名称").fill(adminTokenName);
  await myPanel.getByRole("button", { name: "创建令牌", exact: true }).click();
  await expect(myPanel.locator(".token-reveal")).toBeVisible();

  await expect(myPanel.getByRole("cell", { name: adminTokenName })).toBeVisible();
  await expect(myPanel.getByRole("cell", { name: memberTokenName })).toHaveCount(0);
  const memberRow = otherPanel.locator("tbody tr", { hasText: memberTokenName });
  await expect(memberRow).toContainText(member);
  await expect(memberRow.getByRole("button", { name: "复制", exact: true })).toHaveCount(0);
  await expect(otherPanel.getByRole("cell", { name: adminTokenName })).toHaveCount(0);

  page.once("dialog", (dialog) => {
    expect(dialog.message()).toContain(member);
    dialog.accept();
  });
  await memberRow.getByRole("button", { name: "撤销", exact: true }).click();
  await expect(otherPanel.getByRole("cell", { name: memberTokenName })).toHaveCount(0);
  await expect(myPanel.locator(".token-reveal")).toBeVisible();
  await expect(myPanel.getByRole("cell", { name: adminTokenName })).toBeVisible();

  page.once("dialog", (dialog) => dialog.accept());
  await myPanel.locator("tbody tr", { hasText: adminTokenName }).getByRole("button", { name: "撤销", exact: true }).click();
  await expect(myPanel.getByRole("cell", { name: adminTokenName })).toHaveCount(0);
});

test("管理员删除用户：禁删本人、名下有接口阻断、无接口可删除", async ({ page }) => {
  const memberWithTool = `del_busy_${randomUUID().slice(0, 8)}`;
  const memberClean = `del_clean_${randomUUID().slice(0, 8)}`;

  await loginSSO(page, memberWithTool);
  const created = await page.evaluate(async () => {
    const res = await fetch("/api/tools", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        name: "block_user_delete",
        description: "用于验证名下有接口时阻止删除用户",
        url: "http://127.0.0.1:8099/ok",
        method: "GET",
        timeoutSeconds: 5,
        parameters: [],
      }),
    });
    return { status: res.status, body: await res.json() };
  });
  expect(created.status).toBe(201);

  await loginSSO(page, memberClean);
  await loginSSO(page, ssoAdminUsername, "e2e-admin");
  await page.getByRole("button", { name: "用户管理", exact: true }).click();

  const selfRow = page.locator("tbody tr", { hasText: ssoAdminUsername });
  await expect(selfRow).toContainText("当前账户");
  await expect(selfRow.getByRole("button", { name: "删除" })).toHaveCount(0);

  const busyRow = page.locator("tbody tr", { hasText: memberWithTool });
  page.once("dialog", (dialog) => dialog.accept());
  await busyRow.getByRole("button", { name: "删除", exact: true }).click();
  await expect(page.getByRole("alert")).toContainText("1 个接口配置");
  await expect(busyRow).toBeVisible();

  const cleanRow = page.locator("tbody tr", { hasText: memberClean });
  page.once("dialog", (dialog) => dialog.accept());
  await cleanRow.getByRole("button", { name: "删除", exact: true }).click();
  await expect(page.getByRole("status")).toContainText("用户已删除");
  await expect(page.locator("tbody tr", { hasText: memberClean })).toHaveCount(0);

  // 清理测试工具和用户
  await page.evaluate(async (id) => {
    await fetch(`/api/tools/${id}`, { method: "DELETE" });
  }, created.body.id);
  page.once("dialog", (dialog) => dialog.accept());
  await busyRow.getByRole("button", { name: "删除", exact: true }).click();
  await expect(page.locator("tbody tr", { hasText: memberWithTool })).toHaveCount(0);
});

test("管理员修改用户角色：成员与管理员互转且不能修改本人", async ({ page }) => {
  const target = `role_user_${randomUUID().slice(0, 8)}`;

  await loginSSO(page, target);
  await loginSSO(page, ssoAdminUsername, "e2e-admin");
  await page.getByRole("button", { name: "用户管理", exact: true }).click();

  const selfRow = page.locator("tbody tr", { hasText: ssoAdminUsername });
  await expect(selfRow.getByRole("button", { name: /设为/ })).toHaveCount(0);

  const row = page.locator("tbody tr", { hasText: target });
  await expect(row).toContainText("成员");
  page.once("dialog", (dialog) => dialog.accept());
  await row.getByRole("button", { name: "设为管理员", exact: true }).click();
  await expect(row).toContainText("管理员");
  await expect(row.getByRole("button", { name: "设为成员", exact: true })).toBeVisible();
  await expect(row.getByRole("button", { name: "停用账户", exact: true })).toHaveCount(0);

  page.once("dialog", (dialog) => dialog.accept());
  await row.getByRole("button", { name: "设为成员", exact: true }).click();
  await expect(row).toContainText("成员");
  await expect(row.getByRole("button", { name: "设为管理员", exact: true })).toBeVisible();
  await expect(row.getByRole("button", { name: "停用账户", exact: true })).toBeVisible();

  // 清理测试账号
  page.once("dialog", (dialog) => dialog.accept());
  await row.getByRole("button", { name: "删除", exact: true }).click();
  await expect(page.locator("tbody tr", { hasText: target })).toHaveCount(0);
});
