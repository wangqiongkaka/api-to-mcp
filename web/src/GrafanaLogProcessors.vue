<script setup lang="ts">
import { computed, reactive, ref, type DirectiveBinding } from "vue";
import HelpHint from "./HelpHint.vue";
import type { LogProcessor, LogProcessorType } from "./types";
import { generateRegexFromSelections, type SelectionMark } from "./regexGenerator";

const props = defineProps<{
  modelValue?: LogProcessor[];
  scopeLabel: string;
  sampleHint?: string;
  samplesHint?: { text: string; splitLines: boolean; count: number };
  disabled?: boolean;
}>();

const emit = defineEmits<{
  (e: "update:modelValue", value: LogProcessor[] | undefined): void;
}>();

const typeLabels: Record<LogProcessorType, string> = {
  regex: "正则解析",
  json: "JSON 解析",
  split_array: "拆分数组",
  filter_rows: "行过滤",
  keep_fields: "保留字段",
  drop_fields: "剔除字段",
  dedupe: "模板去重",
};

// 把校验提示挂到原生表单校验上，保存时由浏览器拦截并定位到出错的输入框。
const vValidity = {
  mounted: (el: HTMLInputElement, binding: DirectiveBinding<string>) => el.setCustomValidity(binding.value),
  updated: (el: HTMLInputElement, binding: DirectiveBinding<string>) => el.setCustomValidity(binding.value),
};

const processors = computed(() => props.modelValue ?? []);
const sample = ref("");
const splitLines = ref(false);
const previewBusy = ref(false);
const previewError = ref("");
const previewResult = ref<{
  input: unknown;
  rowCount?: number;
  output: unknown;
  steps: Array<{
    index: number;
    type: LogProcessorType;
    matched: boolean;
    rowCount?: number;
    output: unknown;
  }>;
} | null>(null);

interface RegexHelperState {
  open: boolean;
  sample: string;
  pendingStart: number;
  pendingEnd: number;
  pendingText: string;
  marks: SelectionMark[];
  generated: { regex: string; values: string[] } | null;
  error: string;
}

const regexHelpers = reactive<Record<number, RegexHelperState>>({});

function helperOf(index: number): RegexHelperState {
  if (!regexHelpers[index]) {
    regexHelpers[index] = {
      open: false,
      sample: sample.value || props.sampleHint || "",
      pendingStart: 0,
      pendingEnd: 0,
      pendingText: "",
      marks: [],
      generated: null,
      error: "",
    };
  }
  return regexHelpers[index];
}

function toggleRegexHelper(index: number) {
  const h = helperOf(index);
  h.open = !h.open;
  if (h.open && !h.sample) {
    h.sample = sample.value || props.sampleHint || "";
  }
  h.error = "";
}

function fillHelperFromDebug(index: number) {
  if (!props.sampleHint) return;
  const h = helperOf(index);
  h.sample = props.sampleHint;
  h.marks = [];
  h.pendingText = "";
  h.error = "";
}

function fillPreviewFromDebug() {
  if (props.samplesHint?.text && props.samplesHint.count > 1) {
    sample.value = props.samplesHint.text;
    splitLines.value = props.samplesHint.splitLines;
    previewError.value = "";
    return;
  }
  if (!props.sampleHint) return;
  sample.value = props.sampleHint;
  splitLines.value = false;
  previewError.value = "";
}

function captureSelection(index: number, el: HTMLTextAreaElement | null) {
  if (!el) return;
  const h = helperOf(index);
  const start = el.selectionStart ?? 0;
  const end = el.selectionEnd ?? 0;
  if (end > start) {
    const text = h.sample.slice(start, end);
    h.pendingStart = start;
    h.pendingEnd = end;
    h.pendingText = text;
    h.error = "";
  }
}

function addSelectionMark(index: number) {
  const h = helperOf(index);
  h.error = "";
  if (!h.pendingText || h.pendingEnd <= h.pendingStart) {
    h.error = "请先在上方样例中用鼠标划选一段文本";
    return;
  }
  if (h.marks.some((m) => h.pendingStart < m.end && h.pendingEnd > m.start)) {
    h.error = "该选区与已标记片段重叠，请重新划选";
    return;
  }
  h.marks = [...h.marks, { start: h.pendingStart, end: h.pendingEnd }].sort(
    (a, b) => a.start - b.start,
  );
  h.pendingStart = 0;
  h.pendingEnd = 0;
  h.pendingText = "";
}

function removeSelectionMark(index: number, markIndex: number) {
  const h = helperOf(index);
  h.marks = h.marks.filter((_, i) => i !== markIndex);
  h.error = "";
}

// 参考 SLS：划选只用于生成正则，字段名（Key）在生成后由人逐个填写。
function applyGeneratedRegex(index: number) {
  const h = helperOf(index);
  h.error = "";
  try {
    const generated = generateRegexFromSelections(h.sample, h.marks);
    patchProcessor(index, { regex: generated.regex, keys: generated.keys });
    h.generated = {
      regex: generated.regex,
      values: h.marks.map((m) => h.sample.slice(m.start, m.end)),
    };
    if (!sample.value.trim()) {
      sample.value = h.sample;
    }
  } catch (e) {
    h.error = e instanceof Error ? e.message : "生成正则失败";
  }
}

function generatedKeysOf(p: LogProcessor, index: number) {
  const g = regexHelpers[index]?.generated;
  return g && p.regex === g.regex ? g.values : null;
}

function setRegexKey(index: number, keyIndex: number, value: string) {
  const values = generatedKeysOf(processors.value[index], index) ?? [];
  const keys = Array.from({ length: values.length }, (_, i) => processors.value[index].keys?.[i] ?? "");
  keys[keyIndex] = value.trim();
  patchProcessor(index, { keys });
}

function regexKeyIssue(p: LogProcessor, keyIndex: number) {
  const name = p.keys?.[keyIndex]?.trim() ?? "";
  if (!name) return "";
  return p.keys!.some((k, i) => i !== keyIndex && k.trim() === name) ? `字段名「${name}」重复` : "";
}

function updateList(next: LogProcessor[]) {
  emit("update:modelValue", next.length ? next : undefined);
}

function newProcessor(type: LogProcessorType): LogProcessor {
  if (type === "dedupe") {
    return { type: "dedupe", sourceKey: "", timeKey: "", masks: [] };
  }
  if (type === "filter_rows") {
    return { type: "filter_rows", filterMode: "keep", sourceKey: "", regex: "" };
  }
  return type === "json"
      ? {
          type: "json",
          sourceKey: "",
          expandDepth: 1,
          expandConnector: ".",
          prefix: "",
          keepSource: false,
          keepSourceIfParseError: true,
        }
      : type === "regex"
        ? {
            type: "regex",
            sourceKey: "",
            regex: "",
            keys: [],
            keepSource: false,
            keepSourceIfParseError: true,
          }
        : type === "split_array"
          ? {
              type: "split_array",
              sourceKey: "",
              targetKey: "",
              keepSource: false,
              keepSourceIfParseError: true,
            }
          : {
              type,
              fields: [],
            };
}

function addProcessor(type: LogProcessorType) {
  if (processors.value.length >= 10) return;
  updateList([...processors.value, newProcessor(type)]);
}

type PresetKind = "json" | "regex";
const presetLabels: Record<PresetKind, string> = { json: "JSON 日志", regex: "正则日志" };
const presetPending = ref<PresetKind | null>(null);
const presetError = ref("");

function presetSteps(kind: PresetKind): LogProcessor[] {
  const first = kind === "json" ? { ...newProcessor("json"), expandDepth: 0 } : newProcessor("regex");
  return [first, newProcessor("keep_fields"), newProcessor("dedupe")];
}

function choosePreset(kind: string) {
  presetError.value = "";
  if (kind !== "json" && kind !== "regex") return;
  if (processors.value.length) {
    presetPending.value = kind;
    return;
  }
  applyPreset(kind, "replace");
}

function applyPreset(kind: PresetKind, mode: "replace" | "append") {
  const steps = presetSteps(kind);
  const next = mode === "replace" ? steps : [...processors.value, ...steps];
  if (next.length > 10) {
    presetError.value = `追加后共 ${next.length} 步，超过 10 步上限，请改为替换或先删除部分步骤`;
    return;
  }
  if (mode === "replace") {
    for (const key of Object.keys(regexHelpers)) delete regexHelpers[Number(key)];
    previewResult.value = null;
  }
  updateList(next);
  presetPending.value = null;
  if (kind === "regex") {
    helperOf(next.length - steps.length).open = true;
  }
}

function setOptionalNumber(index: number, key: "topValues" | "samples" | "maxPatterns", raw: string) {
  const value = raw.trim() === "" ? undefined : Number(raw);
  patchProcessor(index, { [key]: Number.isFinite(value) ? value : undefined });
}

function patchProcessor(index: number, patch: Partial<LogProcessor>) {
  const next = processors.value.map((item, i) => (i === index ? { ...item, ...patch } : item));
  updateList(next);
}

function removeProcessor(index: number) {
  const next = processors.value.filter((_, i) => i !== index);
  delete regexHelpers[index];
  updateList(next);
  if (!next.length) previewResult.value = null;
}

function moveProcessor(index: number, delta: -1 | 1) {
  const target = index + delta;
  if (target < 0 || target >= processors.value.length) return;
  const next = [...processors.value];
  [next[index], next[target]] = [next[target], next[index]];
  updateList(next);
}

function splitList(raw: string): string[] {
  return raw
    .split(/[,，\n\r]+/)
    .map((item) => item.trim())
    .filter(Boolean);
}

async function runPreviewWith(list: LogProcessor[], sampleText: string) {
  if (!sampleText.trim() || !list.length) return;
  previewError.value = "";
  previewResult.value = null;
  previewBusy.value = true;
  try {
    const response = await fetch("/api/grafana/log-processors/preview", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        sample: sampleText,
        splitLines: splitLines.value,
        processors: list,
      }),
    });
    const data = await response.json();
    if (!response.ok) {
      throw new Error(data.error || `验证失败（${response.status}）`);
    }
    previewResult.value = data;
  } catch (e) {
    previewError.value = e instanceof Error ? e.message : "验证失败，请检查规则配置";
  } finally {
    previewBusy.value = false;
  }
}

async function runPreview() {
  await runPreviewWith(processors.value, sample.value);
}

// 字段表：用后端按「保留字段 / 模板去重」之前的步骤处理样例，列出实际输出的字段。
const fieldTable = ref<Array<{ name: string; sample: string }> | null>(null);
const fieldTableBusy = ref(false);
const fieldTableError = ref("");
const fieldTableWarning = ref("");
const unmatchedReasons: Partial<Record<LogProcessorType, string>> = {
  json: "样例不是有效的 JSON 对象，或找不到原始字段",
  regex: "正则没有匹配到样例，或找不到原始字段",
  split_array: "原始字段不是数组",
};
const keepIndex = computed(() => processors.value.findIndex((p) => p.type === "keep_fields"));
const dedupeIndex = computed(() => processors.value.findIndex((p) => p.type === "dedupe"));

function previewValueText(value: unknown) {
  const text = typeof value === "string" ? value : JSON.stringify(value);
  return text.length > 120 ? `${text.slice(0, 120)}…` : text;
}

async function buildFieldTable() {
  fieldTableError.value = "";
  fieldTableWarning.value = "";
  fieldTable.value = null;
  const stop = processors.value.findIndex((p) => p.type === "keep_fields" || p.type === "dedupe");
  const parsing = stop < 0 ? processors.value : processors.value.slice(0, stop);
  fieldTableBusy.value = true;
  try {
    const response = await fetch("/api/grafana/log-processors/preview", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ sample: sample.value, splitLines: splitLines.value, processors: parsing }),
    });
    const data = await response.json();
    if (!response.ok) throw new Error(data.error || `生成字段表失败（${response.status}）`);
    const miss = (data.steps ?? []).find((step: { matched: boolean }) => !step.matched);
    if (miss) {
      fieldTableWarning.value = `#${miss.index + 1} ${typeLabels[miss.type as LogProcessorType]}未匹配：${
        unmatchedReasons[miss.type as LogProcessorType] ?? "样例未被处理"
      }。下表按未解析的内容列出字段。`;
    }
    const rows = (Array.isArray(data.output) ? data.output : [data.output]).slice(0, 50);
    const fields: Array<{ name: string; sample: string }> = [];
    for (const row of rows) {
      if (!row || typeof row !== "object") continue;
      for (const [name, value] of Object.entries(row as Record<string, unknown>)) {
        if (!fields.some((f) => f.name === name)) fields.push({ name, sample: previewValueText(value) });
      }
    }
    if (!fields.length) throw new Error("样例处理后没有可选字段，请检查样例或前面的解析步骤");
    fieldTable.value = fields;
  } catch (e) {
    fieldTableError.value = e instanceof Error ? e.message : "生成字段表失败";
  } finally {
    fieldTableBusy.value = false;
  }
}

function isKept(name: string) {
  return keepIndex.value >= 0 && (processors.value[keepIndex.value].fields ?? []).includes(name);
}

function withKeptField(list: LogProcessor[], name: string, keep: boolean): LogProcessor[] {
  const idx = list.findIndex((p) => p.type === "keep_fields");
  if (idx < 0) {
    if (!keep) return list;
    const at = list.findIndex((p) => p.type === "dedupe");
    const next = [...list];
    next.splice(at < 0 ? next.length : at, 0, { type: "keep_fields", fields: [name] });
    return next;
  }
  const fields = list[idx].fields ?? [];
  const nextFields = keep ? (fields.includes(name) ? fields : [...fields, name]) : fields.filter((f) => f !== name);
  return list.map((p, i) => (i === idx ? { ...p, fields: nextFields } : p));
}

function toggleKeep(name: string, keep: boolean) {
  const next = withKeptField(processors.value, name, keep);
  if (next.length > 10) {
    fieldTableError.value = "处理步骤已达 10 步上限，无法再添加保留字段步骤";
    return;
  }
  updateList(next);
}

function setDedupeTarget(name: string) {
  const idx = dedupeIndex.value;
  if (idx < 0) return;
  let next = processors.value.map((p, i) => (i === idx ? { ...p, sourceKey: name } : p));
  if (next.some((p) => p.type === "keep_fields")) next = withKeptField(next, name, true);
  updateList(next);
}
</script>

<template>
  <details class="log-processor-box" :open="processors.length > 0">
    <summary>
      <span>数据处理（JSON / 正则 / 拆数组 / 字段过滤 / 模板去重）</span>
      <span v-if="processors.length" class="badge neutral">已配置 {{ processors.length }} 步</span>
    </summary>
    <div class="log-processor-body">
      <div class="log-processor-toolbar">
        <div class="group-title">
          <span class="muted">按顺序处理该输出字段的值（支持数组逐项、对象与文本），精简后再返回给大模型。</span>
          <HelpHint
            label="SLS 数据处理说明"
            text="参考阿里云 SLS 处理器链：支持正则解析（兼容前瞻/后顾断言与划选生成）、JSON 展开、JSONArray 拆分为多行、字段保留/剔除，以及模板去重（把 IP、数字、UUID、时间等变量替换为占位符后分组计数，并列出各变量最常见的值）。原始字段留空时自动识别 _msg / Line / content / message。"
          />
        </div>
        <div v-if="!disabled" class="button-row">
          <select
            class="preset-select"
            aria-label="套用处理预设"
            value=""
            @change="choosePreset(($event.target as HTMLSelectElement).value); ($event.target as HTMLSelectElement).value = ''"
          >
            <option value="" disabled>套用预设…</option>
            <option value="json">JSON 日志</option>
            <option value="regex">正则日志</option>
          </select>
          <button
            type="button"
            class="button small"
            :disabled="processors.length >= 10"
            @click="addProcessor('regex')"
          >＋ 正则解析</button>
          <button
            type="button"
            class="button small"
            :disabled="processors.length >= 10"
            @click="addProcessor('json')"
          >＋ JSON 解析</button>
          <button
            type="button"
            class="button small"
            :disabled="processors.length >= 10"
            @click="addProcessor('split_array')"
          >＋ 拆分数组</button>
          <button
            type="button"
            class="button small"
            :disabled="processors.length >= 10"
            @click="addProcessor('filter_rows')"
          >＋ 行过滤</button>
          <button
            type="button"
            class="button small"
            :disabled="processors.length >= 10"
            @click="addProcessor('keep_fields')"
          >＋ 保留字段</button>
          <button
            type="button"
            class="button small"
            :disabled="processors.length >= 10"
            @click="addProcessor('drop_fields')"
          >＋ 剔除字段</button>
          <button
            type="button"
            class="button small"
            :disabled="processors.length >= 10"
            @click="addProcessor('dedupe')"
          >＋ 模板去重</button>
        </div>
      </div>
      <div v-if="presetPending" class="preset-confirm" role="group" aria-label="套用预设确认">
        <span>已有 {{ processors.length }} 个处理步骤，「{{ presetLabels[presetPending] }}」预设要怎么处理？</span>
        <div class="button-row">
          <button type="button" class="button small primary" @click="applyPreset(presetPending, 'replace')">替换现有步骤</button>
          <button type="button" class="button small" @click="applyPreset(presetPending, 'append')">追加到末尾</button>
          <button type="button" class="text-button" @click="presetPending = null; presetError = ''">取消</button>
        </div>
      </div>
      <div v-if="presetError" class="alert error" role="alert">{{ presetError }}</div>

      <div v-if="processors.length" class="log-processor-list">
        <div
          v-for="(p, idx) in processors"
          :key="idx"
          class="log-processor-step"
        >
          <div class="log-processor-step-head">
            <div class="group-title">
              <strong>#{{ idx + 1 }}</strong>
              <span :class="['badge', p.type === 'keep_fields' || p.type === 'drop_fields' ? 'neutral' : 'data-type logs']">
                {{ typeLabels[p.type] }}
              </span>
            </div>
            <div v-if="!disabled" class="button-row">
              <button
                type="button"
                class="icon-button small-icon"
                :disabled="idx === 0"
                :aria-label="`${scopeLabel} 处理器 ${idx + 1} 上移`"
                @click="moveProcessor(idx, -1)"
              >↑</button>
              <button
                type="button"
                class="icon-button small-icon"
                :disabled="idx === processors.length - 1"
                :aria-label="`${scopeLabel} 处理器 ${idx + 1} 下移`"
                @click="moveProcessor(idx, 1)"
              >↓</button>
              <button
                type="button"
                class="icon-button danger-text small-icon"
                :aria-label="`删除 ${scopeLabel} 处理器 ${idx + 1}`"
                @click="removeProcessor(idx)"
              >×</button>
            </div>
          </div>

          <template v-if="p.type === 'json'">
            <div class="log-processor-grid">
              <label>
                原始字段（选填）
                <input
                  :value="p.sourceKey ?? ''"
                  maxlength="128"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 原始字段`"
                  placeholder="留空自动识别 _msg / Line / content"
                  @input="patchProcessor(idx, { sourceKey: ($event.target as HTMLInputElement).value })"
                />
              </label>
              <label>
                展开深度（0 为全部展开）
                <input
                  type="number"
                  min="0"
                  max="20"
                  :value="p.expandDepth ?? 1"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 展开深度`"
                  @input="patchProcessor(idx, { expandDepth: Number(($event.target as HTMLInputElement).value) || 0 })"
                />
              </label>
              <label>
                嵌套连接符
                <input
                  :value="p.expandConnector ?? '.'"
                  maxlength="8"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 连接符`"
                  placeholder="."
                  @input="patchProcessor(idx, { expandConnector: ($event.target as HTMLInputElement).value })"
                />
              </label>
              <label>
                字段前缀（选填）
                <input
                  :value="p.prefix ?? ''"
                  maxlength="64"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 前缀`"
                  placeholder="如 payload"
                  @input="patchProcessor(idx, { prefix: ($event.target as HTMLInputElement).value })"
                />
              </label>
            </div>
            <div class="log-processor-checks">
              <label class="check-label compact-check">
                <input
                  type="checkbox"
                  :checked="!!p.keepSource"
                  @change="patchProcessor(idx, { keepSource: ($event.target as HTMLInputElement).checked })"
                />
                解析成功时保留原始字段
              </label>
              <label class="check-label compact-check">
                <input
                  type="checkbox"
                  :checked="p.keepSourceIfParseError !== false"
                  @change="patchProcessor(idx, { keepSourceIfParseError: ($event.target as HTMLInputElement).checked })"
                />
                解析失败时保留原始字段
              </label>
            </div>
          </template>

          <template v-else-if="p.type === 'split_array'">
            <div class="log-processor-grid two-col">
              <label>
                数组原始字段（选填）
                <input
                  :value="p.sourceKey ?? ''"
                  maxlength="128"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 原始字段`"
                  placeholder="如 events；留空自动识别 _msg / Line / content"
                  @input="patchProcessor(idx, { sourceKey: ($event.target as HTMLInputElement).value })"
                />
              </label>
              <label>
                拆分目标字段名（选填）
                <input
                  :value="p.targetKey ?? ''"
                  maxlength="128"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 目标字段`"
                  placeholder="留空时对象元素直接合并进当前行，标量放入 item"
                  @input="patchProcessor(idx, { targetKey: ($event.target as HTMLInputElement).value })"
                />
              </label>
            </div>
            <div class="log-processor-checks">
              <label class="check-label compact-check">
                <input
                  type="checkbox"
                  :checked="!!p.keepSource"
                  @change="patchProcessor(idx, { keepSource: ($event.target as HTMLInputElement).checked })"
                />
                拆分成功时保留原数组字段
              </label>
              <label class="check-label compact-check">
                <input
                  type="checkbox"
                  :checked="p.keepSourceIfParseError !== false"
                  @change="patchProcessor(idx, { keepSourceIfParseError: ($event.target as HTMLInputElement).checked })"
                />
                非数组或解析失败时保留原字段
              </label>
            </div>
          </template>

          <template v-else-if="p.type === 'regex'">
            <div class="log-processor-grid two-col">
              <label>
                原始字段（选填）
                <input
                  :value="p.sourceKey ?? ''"
                  maxlength="128"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 原始字段`"
                  placeholder="留空自动识别 _msg / Line / content"
                  @input="patchProcessor(idx, { sourceKey: ($event.target as HTMLInputElement).value })"
                />
              </label>
              <label>
                提取字段名（逗号分隔，命名捕获组可留空）
                <input
                  :value="(p.keys ?? []).join(', ')"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 提取字段`"
                  placeholder="例如：ip, level, payload"
                  @input="patchProcessor(idx, { keys: splitList(($event.target as HTMLInputElement).value) })"
                />
              </label>
            </div>
            <div>
              <div class="url-heading">
                <label :for="`regex-input-${scopeLabel}-${idx}`">
                  正则表达式（支持 (...)、(?P&lt;名&gt;...) 及前瞻/后顾断言）
                </label>
                <button
                  v-if="!disabled"
                  type="button"
                  class="text-button"
                  @click="toggleRegexHelper(idx)"
                >
                  {{ helperOf(idx).open ? "收起划选生成" : "划选样例自动生成正则" }}
                </button>
              </div>
              <input
                :id="`regex-input-${scopeLabel}-${idx}`"
                class="code-input"
                required
                maxlength="4096"
                spellcheck="false"
                :value="p.regex ?? ''"
                :aria-label="`${scopeLabel} 处理器 ${idx + 1} 正则表达式`"
                placeholder='例如：^(\S+)\s+\[(\w+)\]\s+(\{.*\})$'
                @input="patchProcessor(idx, { regex: ($event.target as HTMLInputElement).value })"
              />
            </div>

            <div v-if="helperOf(idx).open && !disabled" class="regex-helper">
              <div class="url-heading">
                <label :for="`regex-sample-${scopeLabel}-${idx}`">1. 粘贴或填入调试样例，用鼠标划选要提取的片段</label>
                <button
                  v-if="sampleHint"
                  type="button"
                  class="text-button"
                  @click="fillHelperFromDebug(idx)"
                >填入调试样例</button>
              </div>
              <textarea
                :id="`regex-sample-${scopeLabel}-${idx}`"
                v-model="helperOf(idx).sample"
                rows="2"
                spellcheck="false"
                class="code-input"
                :aria-label="`${scopeLabel} 处理器 ${idx + 1} 划选样例`"
                placeholder='例如：10.20.30.40 [ERROR] {"trace_id":"tr-1","msg":"timeout"}'
                @select="captureSelection(idx, $event.target as HTMLTextAreaElement)"
                @mouseup="captureSelection(idx, $event.target as HTMLTextAreaElement)"
                @keyup="captureSelection(idx, $event.target as HTMLTextAreaElement)"
                @input="helperOf(idx).marks = []; helperOf(idx).pendingText = ''"
              />
              <div class="regex-mark-row">
                <div class="grow">
                  <span class="muted">当前划选：</span>
                  <code v-if="helperOf(idx).pendingText">{{ helperOf(idx).pendingText }}</code>
                  <span v-else class="muted">请在上方文本框拖拽选中片段</span>
                </div>
                <button
                  type="button"
                  class="button small"
                  :disabled="!helperOf(idx).pendingText"
                  @click="addSelectionMark(idx)"
                >标记片段</button>
              </div>
              <div v-if="helperOf(idx).marks.length" class="regex-marks">
                <span
                  v-for="(m, mIdx) in helperOf(idx).marks"
                  :key="`${m.start}-${m.end}`"
                  class="regex-mark-chip"
                >
                  <strong>#{{ mIdx + 1 }}</strong>
                  <code>{{ helperOf(idx).sample.slice(m.start, m.end) }}</code>
                  <button
                    type="button"
                    class="icon-button small-icon"
                    :aria-label="`移除标记片段 ${mIdx + 1}`"
                    @click="removeSelectionMark(idx, mIdx)"
                  >×</button>
                </span>
              </div>
              <div v-if="helperOf(idx).error" class="alert error" role="alert">{{ helperOf(idx).error }}</div>
              <div class="button-row">
                <button
                  type="button"
                  class="button small primary"
                  :disabled="!helperOf(idx).marks.length"
                  @click="applyGeneratedRegex(idx)"
                >生成正则</button>
                <button
                  v-if="helperOf(idx).marks.length"
                  type="button"
                  class="text-button"
                  @click="helperOf(idx).marks = []"
                >清空标记</button>
              </div>
            </div>

            <div v-if="generatedKeysOf(p, idx)" class="field-table-wrap">
              <p class="field-help">2. 为每个提取到的值填写字段名（Key），全部填写且不重复后才能保存。</p>
              <table class="field-table">
                <thead>
                  <tr>
                    <th scope="col">#</th>
                    <th scope="col">提取到的值</th>
                    <th scope="col">字段名（Key）</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="(value, kIdx) in generatedKeysOf(p, idx)" :key="kIdx">
                    <td>{{ kIdx + 1 }}</td>
                    <td><code>{{ value }}</code></td>
                    <td>
                      <input
                        v-validity="regexKeyIssue(p, kIdx)"
                        required
                        maxlength="128"
                        :value="p.keys?.[kIdx] ?? ''"
                        :disabled="disabled"
                        :aria-label="`${scopeLabel} 处理器 ${idx + 1} 字段名 ${kIdx + 1}`"
                        placeholder="填写字段名"
                        @input="setRegexKey(idx, kIdx, ($event.target as HTMLInputElement).value)"
                      />
                      <span v-if="regexKeyIssue(p, kIdx)" class="field-error" role="alert">{{ regexKeyIssue(p, kIdx) }}</span>
                    </td>
                  </tr>
                </tbody>
              </table>
            </div>

            <div class="log-processor-checks">
              <label class="check-label compact-check">
                <input
                  type="checkbox"
                  :checked="!!p.keepSource"
                  @change="patchProcessor(idx, { keepSource: ($event.target as HTMLInputElement).checked })"
                />
                解析成功时保留原始字段
              </label>
              <label class="check-label compact-check">
                <input
                  type="checkbox"
                  :checked="p.keepSourceIfParseError !== false"
                  @change="patchProcessor(idx, { keepSourceIfParseError: ($event.target as HTMLInputElement).checked })"
                />
                不匹配时保留原始字段
              </label>
            </div>
          </template>

          <template v-else-if="p.type === 'filter_rows'">
            <div class="log-processor-grid two-col">
              <label>
                过滤方式
                <select
                  :value="p.filterMode ?? 'keep'"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 过滤方式`"
                  @change="patchProcessor(idx, { filterMode: ($event.target as HTMLSelectElement).value as 'keep' | 'drop' })"
                >
                  <option value="keep">仅保留匹配行</option>
                  <option value="drop">丢弃匹配行</option>
                </select>
              </label>
              <label>
                匹配字段（选填）
                <input
                  :value="p.sourceKey ?? ''"
                  maxlength="128"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 匹配字段`"
                  placeholder="留空自动识别 _msg / Line / content"
                  @input="patchProcessor(idx, { sourceKey: ($event.target as HTMLInputElement).value })"
                />
              </label>
            </div>
            <label>
              匹配规则（正则或关键词，支持前瞻/后顾断言）
              <input
                class="code-input"
                required
                maxlength="4096"
                spellcheck="false"
                :value="p.regex ?? ''"
                :aria-label="`${scopeLabel} 处理器 ${idx + 1} 匹配正则`"
                placeholder="例如：(?i)\b(?:error|fatal|exception)\b 或 /healthz"
                @input="patchProcessor(idx, { regex: ($event.target as HTMLInputElement).value })"
              />
            </label>
          </template>

          <template v-else-if="p.type === 'dedupe'">
            <div class="log-processor-grid">
              <label>
                去重字段（选填）
                <input
                  :value="p.sourceKey ?? ''"
                  maxlength="128"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 去重字段`"
                  placeholder="留空自动识别 _msg / Line / content"
                  @input="patchProcessor(idx, { sourceKey: ($event.target as HTMLInputElement).value })"
                />
              </label>
              <label>
                时间字段（选填）
                <input
                  :value="p.timeKey ?? ''"
                  maxlength="128"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 时间字段`"
                  placeholder="留空自动识别 _time / Time / timestamp"
                  @input="patchProcessor(idx, { timeKey: ($event.target as HTMLInputElement).value })"
                />
              </label>
              <label>
                变量值 Top N
                <input
                  type="number"
                  min="1"
                  max="20"
                  step="1"
                  :value="p.topValues ?? ''"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 变量值 Top N`"
                  placeholder="默认 5"
                  @input="setOptionalNumber(idx, 'topValues', ($event.target as HTMLInputElement).value)"
                />
              </label>
              <label>
                每个模板的样例条数
                <input
                  type="number"
                  min="1"
                  max="5"
                  step="1"
                  :value="p.samples ?? ''"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 样例条数`"
                  placeholder="默认 1"
                  @input="setOptionalNumber(idx, 'samples', ($event.target as HTMLInputElement).value)"
                />
              </label>
              <label>
                最多模板数
                <input
                  type="number"
                  min="1"
                  max="500"
                  step="1"
                  :value="p.maxPatterns ?? ''"
                  :aria-label="`${scopeLabel} 处理器 ${idx + 1} 最多模板数`"
                  placeholder="默认 50，其余合并为一行"
                  @input="setOptionalNumber(idx, 'maxPatterns', ($event.target as HTMLInputElement).value)"
                />
              </label>
            </div>
            <label>
              自定义遮蔽规则（选填，每行一条正则；可用 (?P&lt;名称&gt;...) 自定义占位符名）
              <textarea
                rows="2"
                spellcheck="false"
                class="code-input"
                :value="(p.masks ?? []).join('\n')"
                :aria-label="`${scopeLabel} 处理器 ${idx + 1} 自定义遮蔽规则`"
                placeholder="例如：(?P<order>order-\d+)&#10;user \w+"
                @input="patchProcessor(idx, { masks: ($event.target as HTMLTextAreaElement).value.split(/\r?\n/) })"
              />
            </label>
            <p class="field-help">
              内置遮蔽：时间、UUID、K8s Pod 名、IP、十六进制串和数字。超上限时优先保留含错误关键词的模板；仅统计本次返回的行（totalRows 注明基数）。
            </p>
          </template>

          <template v-else>
            <label>
              {{ p.type === "keep_fields" ? "仅保留以下字段（逗号分隔）" : "剔除以下字段（逗号分隔）" }}
              <input
                required
                :value="(p.fields ?? []).join(', ')"
                :aria-label="`${scopeLabel} 处理器 ${idx + 1} 字段列表`"
                placeholder="例如：Time, ip, level, trace_id, msg"
                @input="patchProcessor(idx, { fields: splitList(($event.target as HTMLInputElement).value) })"
              />
            </label>
          </template>
        </div>
      </div>

      <div v-if="processors.length" class="log-processor-preview">
        <div class="url-heading">
          <label :for="`log-sample-${scopeLabel}`">样例验证（支持单条、多行文本或 JSON 数组 / NDJSON）</label>
          <div class="button-row">
            <label class="check-label compact-check">
              <input
                v-model="splitLines"
                type="checkbox"
                :aria-label="`${scopeLabel} 按行拆为多条`"
              />
              按行拆为多条
            </label>
            <button
              v-if="sampleHint || (samplesHint && samplesHint.count > 0)"
              type="button"
              class="text-button"
              @click="fillPreviewFromDebug"
            >{{ samplesHint && samplesHint.count > 1 ? `填入调试样例（${samplesHint.count} 条）` : "填入调试样例" }}</button>
            <button
              type="button"
              class="button small"
              :disabled="fieldTableBusy || !sample.trim()"
              @click="buildFieldTable"
            >
              {{ fieldTableBusy ? "生成中…" : "从样例生成字段表" }}
            </button>
            <button
              type="button"
              class="button small"
              :disabled="previewBusy || !sample.trim()"
              @click="runPreview"
            >
              {{ previewBusy ? "验证中…" : "验证处理效果" }}
            </button>
          </div>
        </div>
        <textarea
          :id="`log-sample-${scopeLabel}`"
          v-model="sample"
          rows="2"
          spellcheck="false"
          class="code-input"
          :aria-label="`${scopeLabel} 日志样例`"
          placeholder='粘贴一条或多条日志（或 JSON 数组 / NDJSON），或点击上方「填入调试样例」'
        />
        <div v-if="fieldTableError" class="alert error" role="alert">{{ fieldTableError }}</div>
        <div v-if="fieldTableWarning" class="alert warning" role="status">{{ fieldTableWarning }}</div>
        <div v-if="fieldTable" class="field-table-wrap">
          <table class="field-table" :aria-label="`${scopeLabel} 字段表`">
            <thead>
              <tr>
                <th scope="col">字段名</th>
                <th scope="col">样例值</th>
                <th scope="col" class="checkbox-cell">保留</th>
                <th scope="col" class="checkbox-cell">去重目标</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="f in fieldTable" :key="f.name">
                <td><code>{{ f.name }}</code></td>
                <td class="field-sample">{{ f.sample }}</td>
                <td class="checkbox-cell">
                  <input
                    type="checkbox"
                    :checked="isKept(f.name)"
                    :disabled="disabled"
                    :aria-label="`保留字段 ${f.name}`"
                    @change="toggleKeep(f.name, ($event.target as HTMLInputElement).checked)"
                  />
                </td>
                <td class="checkbox-cell">
                  <input
                    type="radio"
                    :name="`dedupe-target-${scopeLabel}`"
                    :checked="dedupeIndex >= 0 && processors[dedupeIndex].sourceKey === f.name"
                    :disabled="disabled || dedupeIndex < 0"
                    :aria-label="`去重目标 ${f.name}`"
                    @change="setDedupeTarget(f.name)"
                  />
                </td>
              </tr>
            </tbody>
          </table>
          <p class="field-help">
            字段来自后端按「保留字段 / 模板去重」之前的步骤处理样例的实际输出。{{ dedupeIndex < 0 ? "添加「模板去重」步骤后可选择去重目标。" : "" }}
          </p>
        </div>
        <div v-if="previewError" class="alert error" role="alert">{{ previewError }}</div>
        <div v-if="previewResult" class="log-preview-output">
          <div class="log-preview-steps">
            <span
              v-for="s in previewResult.steps"
              :key="s.index"
              :class="['badge', s.matched ? 'success' : 'warning']"
            >
              #{{ s.index + 1 }} {{ typeLabels[s.type] }} ·
              {{ s.type === "split_array" && s.matched ? `拆出 ${s.rowCount ?? 0} 行`
                : s.type === "filter_rows" && s.matched ? `保留 ${s.rowCount ?? 0} 行`
                : s.type === "dedupe" && s.matched ? `归并为 ${s.rowCount ?? 0} 个模板`
                : s.matched ? "已匹配" : "未匹配" }}
            </span>
          </div>
          <pre :aria-label="`${scopeLabel} 处理预览结果`">{{ JSON.stringify(previewResult.output, null, 2) }}</pre>
        </div>
      </div>
    </div>
  </details>
</template>
