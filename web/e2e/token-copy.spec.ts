import { test, expect } from "@playwright/test";
import { randomUUID } from "node:crypto";
import { loginSSO } from "./sso";

test.use({ permissions: ["clipboard-read", "clipboard-write"] });

test("成员可在令牌列表中复制自己的完整令牌", async ({ page }, testInfo) => {
  const tokenName = `复制令牌_${randomUUID().slice(0, 6)}`;
  await loginSSO(page, `token_copy_${randomUUID().slice(0, 8)}`);
  await page.getByRole("button", { name: "连接与令牌", exact: true }).click();
  await page.getByRole("button", { name: "复制配置", exact: true }).click();
  const expectedConfig = {
    mcpServers: {
      "api-to-mcp": {
        type: "http",
        url: new URL("/mcp", page.url()).href,
        headers: { Authorization: "Bearer <你的访问令牌>" },
      },
    },
  };
  const clipboardText = () => page.evaluate(() => navigator.clipboard.readText());
  await expect.poll(clipboardText).toBe(JSON.stringify(expectedConfig, null, 2));

  const myPanel = page.getByRole("region", { name: "我的访问令牌" });
  await myPanel.getByLabel("令牌名称").fill(tokenName);
  await myPanel.getByRole("button", { name: "创建令牌", exact: true }).click();
  const shown = (await myPanel.locator(".token-reveal code").innerText()).trim();
  await myPanel.getByRole("button", { name: "我已保存" }).click();
  await expect(myPanel.locator(".token-reveal")).toHaveCount(0);

  const row = myPanel.locator("tbody tr", { hasText: tokenName });
  await row.getByRole("button", { name: "复制", exact: true }).click();
  await expect.poll(async () => (await clipboardText()) === shown).toBe(true);
  await expect(page.locator(".toast")).toContainText("已复制");
  await page.screenshot({ path: testInfo.outputPath("token-copy.png"), fullPage: true });

  await page.setViewportSize({ width: 390, height: 844 });
  await row.scrollIntoViewIfNeeded();
  for (const name of ["复制", "撤销"]) {
    await expect(row.getByRole("button", { name, exact: true })).toBeInViewport({ ratio: 1 });
  }
  await page.screenshot({ path: testInfo.outputPath("token-copy-mobile.png"), fullPage: true });

  page.once("dialog", (dialog) => dialog.accept());
  await row.getByRole("button", { name: "撤销", exact: true }).click();
  await expect(row).toHaveCount(0);
});
