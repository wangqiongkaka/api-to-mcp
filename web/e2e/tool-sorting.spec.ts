import { test, expect } from "@playwright/test";
import { randomUUID } from "node:crypto";
import { loginSSO } from "./sso";

test("接口按已发布优先、创建顺序倒序排列，编辑不改变顺序", async ({ page }, testInfo) => {
  await loginSSO(page);
  const prefix = `sort_${randomUUID().slice(0, 8)}`;
  const records: { id: number; name: string; description: string }[] = [];
  const descriptions = ["较早创建的已发布接口", "较早创建的草稿", "最新创建的已发布接口", "最新创建的草稿"];
  try {
    for (let i = 0; i < descriptions.length; i++) {
      const response = await page.request.post("/api/tools", { data: {
        name: `${prefix}_${i + 1}`,
        description: descriptions[i],
        method: "GET",
        url: "http://127.0.0.1:8099/pods",
        timeoutSeconds: 5,
        parameters: [],
      } });
      expect(response.status()).toBe(201);
      records.push(await response.json());
    }
    for (const index of [2, 0]) {
      const response = await page.request.post(`/api/tools/${records[index].id}/publish`, { data: { published: true } });
      expect(response.ok()).toBe(true);
    }
    const updated = await page.request.put(`/api/tools/${records[1].id}`, { data: {
      name: records[1].name,
      description: `${records[1].description}（刚刚编辑）`,
      method: "GET",
      url: "http://127.0.0.1:8099/pods",
      timeoutSeconds: 5,
      parameters: [],
    } });
    expect(updated.ok()).toBe(true);
    await page.reload();
    await page.getByPlaceholder("搜索名称、描述或地址").fill(prefix);
    const names = [2, 0, 3, 1].map((index) => records[index].name);
    await expect(page.locator(".tool-table .tool-name")).toHaveText(names);
    await page.screenshot({ path: testInfo.outputPath("tool-sorting-table.png"), fullPage: true });
    await page.getByRole("button", { name: "卡片", exact: true }).click();
    await expect(page.locator(".tool-card .tool-name")).toHaveText(names);
    await page.screenshot({ path: testInfo.outputPath("tool-sorting-cards.png"), fullPage: true });
    await page.getByRole("button", { name: /^已发布/ }).click();
    await expect(page.locator(".tool-card .tool-name")).toHaveText(names.slice(0, 2));
    await page.getByRole("button", { name: /^草稿/ }).click();
    await expect(page.locator(".tool-card .tool-name")).toHaveText(names.slice(2));
  } finally {
    for (const record of records) {
      const response = await page.request.delete(`/api/tools/${record.id}`);
      expect(response.ok()).toBe(true);
    }
  }
});
