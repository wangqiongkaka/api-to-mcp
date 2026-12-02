export function responsePaths(body: string) {
  let response: unknown;
  try {
    response = JSON.parse(body);
  } catch {
    return [];
  }

  const paths = new Map<string, boolean>();
  const wildcards = new Set<string>();
  function visit(value: unknown, path: string, all: string) {
    // shortcut: 候选列表最多 500 条，大响应的其他路径可手动填写。
    if (paths.size >= 500) return;
    if (path) {
      if (!paths.has(path)) paths.set(path, false);
      if (all !== path && paths.size < 500) paths.set(all, true);
    }
    if (Array.isArray(value)) {
      const wildcard = `${all}/*`;
      if (value.length) wildcards.add(wildcard);
      for (const [index, item] of value.entries()) {
        if (paths.size >= 500) break;
        visit(item, `${path}/${index}`, wildcard);
      }
    } else if (value !== null && typeof value === "object") {
      for (const [key, item] of Object.entries(value)) {
        if (paths.size >= 500) break;
        const token = key.replaceAll("~", "~0").replaceAll("/", "~1");
        visit(item, `${path}/${token}`, `${all}/${token}`);
      }
    }
  }
  visit(response, "", "");

  const byParent = new Map<string, string[]>();
  for (const path of paths.keys()) {
    const parent = path.slice(0, path.lastIndexOf("/"));
    const siblings = byParent.get(parent) ?? [];
    if (wildcards.has(path)) siblings.unshift(path);
    else siblings.push(path);
    byParent.set(parent, siblings);
  }

  const options: { path: string; all: boolean; label: string }[] = [];
  function appendOptions(parent: string, depth: number) {
    for (const path of byParent.get(parent) ?? []) {
      const key = path.slice(parent.length + 1).replaceAll("~1", "/").replaceAll("~0", "~");
      const name = key && key === key.trim() ? key : JSON.stringify(key);
      // shortcut: 缩进最多八级以保留窄屏空间，完整路径可在选中后查看。
      const indent = depth ? "\u00a0\u00a0".repeat(Math.min(depth, 8)) + "↳ " : "";
      const label = indent + (wildcards.has(path) ? "全部记录" : name);
      options.push({ path, all: paths.get(path) === true, label });
      appendOptions(path, depth + 1);
    }
  }
  appendOptions("", 0);
  return options;
}

function resolvePointerValue(body: string, pointer: string): unknown {
  if (!body || !pointer || !pointer.startsWith("/")) return undefined;
  let current: unknown;
  try {
    current = JSON.parse(body);
  } catch {
    return undefined;
  }
  const parts = pointer
    .slice(1)
    .split("/")
    .map((part) => part.replaceAll("~1", "/").replaceAll("~0", "~"));
  for (const part of parts) {
    if (Array.isArray(current)) {
      if (part === "*") {
        if (!current.length) return undefined;
        current = current[0];
        continue;
      }
      const idx = Number(part);
      if (!Number.isInteger(idx) || idx < 0 || idx >= current.length) return undefined;
      current = current[idx];
    } else if (current !== null && typeof current === "object") {
      if (!(part in (current as Record<string, unknown>))) return undefined;
      current = (current as Record<string, unknown>)[part];
    } else {
      return undefined;
    }
  }
  return current;
}

/** 按 JSON Pointer 从调试响应中提取首条真实样例，便于一键带入数据处理与划选生成正则。 */
export function extractPointerSample(body: string, pointer: string): string {
  let current = resolvePointerValue(body, pointer);
  if (Array.isArray(current)) {
    if (!current.length) return "";
    current = current[0];
  }
  if (current === null || current === undefined) return "";
  return typeof current === "string" ? current : JSON.stringify(current);
}

/** 按 JSON Pointer 提取多条真实样例，供步骤预览一次验证行过滤与模板去重效果。 */
export function extractPointerSamples(
  body: string,
  pointer: string,
  limit = 10,
): { text: string; splitLines: boolean; count: number } {
  const current = resolvePointerValue(body, pointer);
  if (Array.isArray(current) && current.length > 1) {
    const items = current.slice(0, limit).filter((item) => item !== null && item !== undefined);
    if (items.length > 1) {
      if (items.every((item) => typeof item === "object" && !Array.isArray(item))) {
        return {
          text: items.map((item) => JSON.stringify(item)).join("\n"),
          splitLines: false,
          count: items.length,
        };
      }
      if (items.every((item) => typeof item === "string" && !item.includes("\n"))) {
        return {
          text: (items as string[]).join("\n"),
          splitLines: true,
          count: items.length,
        };
      }
      return {
        text: JSON.stringify(items, null, 2),
        splitLines: false,
        count: items.length,
      };
    }
  }
  const single = extractPointerSample(body, pointer);
  return { text: single, splitLines: false, count: single ? 1 : 0 };
}
