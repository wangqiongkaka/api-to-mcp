import { test, expect } from "@playwright/test";
import { randomUUID } from "node:crypto";
import { resolve } from "node:path";
import { loginSSO, setSSOCookies } from "./sso";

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
