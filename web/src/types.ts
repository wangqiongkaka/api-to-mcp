import { shallowRef } from "vue";

export interface User {
  id: number;
  username: string;
  role: "admin" | "member";
  disabled: boolean;
  configuredAdmin?: boolean;
}

export interface Parameter {
  name: string;
  description: string;
  in: "query" | "path" | "header" | "body";
  type: "string" | "boolean" | "integer" | "number" | "object" | "array";
  required: boolean;
  queryFilter?: boolean;
  nonEmpty?: boolean;
  enum?: string[];
  fixed: boolean;
  value: string;
}

export type GrafanaDataType = "metrics" | "logs";

export type LogProcessorType = "json" | "regex" | "split_array" | "filter_rows" | "keep_fields" | "drop_fields" | "dedupe";

export interface LogProcessor {
  type: LogProcessorType;
  sourceKey?: string;
  targetKey?: string;
  keepSource?: boolean;
  keepSourceIfParseError?: boolean;
  expandDepth?: number;
  expandConnector?: string;
  prefix?: string;
  regex?: string;
  keys?: string[];
  fields?: string[];
  filterMode?: "keep" | "drop";
  timeKey?: string;
  topValues?: number;
  samples?: number;
  maxPatterns?: number;
  masks?: string[];
}

export interface GrafanaQuery {
  refId: string;
  description?: string;
  datasourceUid: string;
  datasourceType: string;
  datasourceName?: string;
  dataType?: GrafanaDataType;
  expr: string;
  queryMode?: string;
  maxDataPoints?: number;
  interval?: string;
  maxLines?: number;
  timeField?: string;
  maxPoints?: number;
  includeSeries?: boolean;
  changePointRatio?: number;
  maxChangePoints?: number;
  logProcessors?: LogProcessor[];
  groupBy?: string;
  groupSize?: number;
}

// ES 聚合统计时分组字段也可以写 {{变量}}，与查询语句一起参与占位符识别。
export function esAggregation(q: GrafanaQuery): boolean {
  return grafanaDatasourceFamily(q.datasourceType) === "elasticsearch" && q.queryMode === "count";
}

export function queryPlaceholderText(q: GrafanaQuery): string {
  return esAggregation(q) ? `${q.expr}\n${q.groupBy ?? ""}` : q.expr;
}

export interface GrafanaConfig {
  connectionId: number;
  fromRequired: boolean;
  defaultFrom?: string;
  toRequired: boolean;
  defaultTo?: string;
  maxResultKiB?: number;
  maxRawMiB?: number;
  queries: GrafanaQuery[];
}

export interface GrafanaConnection {
  id: number;
  name: string;
  baseUrl: string;
  authType: "bearer" | "basic" | "cookie" | "none";
  username?: string;
  createdAt: string;
  updatedAt: string;
}

export interface GrafanaDatasource {
  uid: string;
  name: string;
  type: string;
  isDefault?: boolean;
}

export interface Definition {
  kind?: "http" | "grafana";
  name: string;
  description: string;
  url: string;
  method: string;
  timeoutSeconds: number;
  bodyTemplate?: string;
  ssoCookie?: boolean;
  grafana?: GrafanaConfig;
  parameters: Parameter[];
  outputFields?: OutputField[];
  approval?: ApprovalRule;
}

export interface ApprovalRule {
  approver: "self" | "admin" | "user";
  approverName?: string;
}

export interface Approval {
  id: number;
  toolId: number | null;
  toolName: string;
  method?: string;
  description?: string;
  requester: string;
  approver: string;
  status: "pending" | "expired" | "rejected" | "executing" | "executed" | "upstream_error" | "unknown" | "failed";
  canDecide: boolean;
  decidedBy?: string;
  createdAt: string;
  expiresAt: string;
  decidedAt?: string;
  finishedAt?: string;
  arguments?: unknown;
  request?: { method: string; url: string; body?: string };
  result?: CallResult;
  error?: string;
}

export interface OutputField {
  name: string;
  source: "response" | "fixed";
  value: string;
  processors?: LogProcessor[];
}

export interface Tool extends Definition {
  id: number;
  ownerId: number;
  ownerName: string;
  published: boolean;
  public: boolean;
  updatedAt: string;
}

export interface AccessToken {
  id: number;
  name: string;
  prefix: string;
  createdAt: string;
  owner: string;
  copyable: boolean;
}

export interface CallResult {
  statusCode: number;
  location?: string;
  body: string;
  rawBody?: string;
  contentType: string;
  durationMs: number;
  outputMapped?: boolean;
  hint?: string;
}

export interface GrafanaQueryMode {
  value: string;
  label: string;
}

// 数据源注册表由后端 /api/grafana/datasource-types 下发（internal/platform/grafana_datasource.go），前端不再维护副本。
export interface GrafanaDatasourceSpec {
  family: string;
  keywords: string[];
  defaultDataType: GrafanaDataType;
  placeholder: string;
  modes: GrafanaQueryMode[];
  options: string[];
  requireMaxLinesExpr?: boolean;
}

const unknownDatasource: GrafanaDatasourceSpec = {
  family: "generic",
  keywords: [],
  defaultDataType: "metrics",
  placeholder: "输入查询语句，使用 {{host_ip}} 声明变量",
  modes: [],
  options: [],
};

// 登录后加载（afterLogin），加载前按未识别数据源处理。
export const grafanaDatasourceSpecs = shallowRef<{ specs: GrafanaDatasourceSpec[]; fallback: GrafanaDatasourceSpec }>({
  specs: [],
  fallback: unknownDatasource,
});

export function grafanaSpecOf(dsType: string): GrafanaDatasourceSpec {
  const t = (dsType || "").trim().toLowerCase();
  const { specs, fallback } = grafanaDatasourceSpecs.value;
  return specs.find((spec) => spec.keywords.some((kw) => t.includes(kw))) ?? fallback;
}

export function grafanaDatasourceFamily(dsType: string): string {
  return grafanaSpecOf(dsType).family;
}

export function defaultGrafanaDataType(dsType: string): GrafanaDataType {
  return grafanaSpecOf(dsType).defaultDataType;
}

export function emptyGrafanaQuery(refId = "A", previous?: GrafanaQuery): GrafanaQuery {
  return {
    refId,
    datasourceUid: previous?.datasourceUid ?? "",
    datasourceType: previous?.datasourceType ?? "",
    datasourceName: previous?.datasourceName ?? "",
    dataType:
      previous?.dataType ??
      (previous?.datasourceType ? defaultGrafanaDataType(previous.datasourceType) : "metrics"),
    expr: "",
    queryMode: "",
    maxDataPoints: undefined,
    interval: "",
    maxLines: undefined,
    timeField: "",
    maxPoints: undefined,
    changePointRatio: undefined,
    maxChangePoints: undefined,
  };
}

export const emptyDefinition = (): Definition => ({
  name: "",
  description: "",
  url: "",
  method: "GET",
  timeoutSeconds: 15,
  parameters: [],
});

export const emptyGrafanaDefinition = (connectionId = 0): Definition => ({
  kind: "grafana",
  name: "",
  description: "",
  url: "",
  method: "",
  timeoutSeconds: 15,
  grafana: {
    connectionId,
    fromRequired: false,
    defaultFrom: "now-1h",
    toRequired: false,
    defaultTo: "now",
    queries: [emptyGrafanaQuery("A")],
  },
  parameters: [],
});

export const podExample = (): Definition => ({
  name: "getPodInstance",
  description: "按 Pod IP 查询 Kubernetes 实例，固定不查询全部 Pod。",
  url: "http://10.12.72.42:9007/ws/aquaman/kubernetes/pods/getPodInstance",
  method: "GET",
  timeoutSeconds: 15,
  parameters: [
    {
      name: "showAllPods",
      description: "固定不查询全部 Pod",
      in: "query",
      type: "boolean",
      required: false,
      fixed: true,
      value: "false",
    },
    {
      name: "podIp",
      description: "要查询的 Pod IP，例如 10.60.144.183",
      in: "query",
      type: "string",
      required: true,
      fixed: false,
      value: "",
    },
  ],
});

// 可选值只对客户端填写的字符串、整数、数值参数生效。
export function enumApplies(p: Parameter): boolean {
  return !p.fixed && (p.type === "string" || p.type === "integer" || p.type === "number");
}

function optionalNumber(value: unknown): number | undefined {
  if (value === "" || value === null || value === undefined) return undefined;
  const parsed = typeof value === "number" ? value : Number(value);
  return Number.isFinite(parsed) ? parsed : undefined;
}

export function definitionOf(d: Definition): Definition {
  const isGrafana = d.kind === "grafana";
  return {
    kind: isGrafana ? "grafana" : undefined,
    name: d.name,
    description: d.description,
    url: d.url ?? "",
    method: d.method ?? (isGrafana ? "" : "GET"),
    timeoutSeconds: d.timeoutSeconds,
    bodyTemplate: d.bodyTemplate,
    ssoCookie: !isGrafana && d.ssoCookie ? true : undefined,
    grafana: isGrafana
      ? {
          connectionId: d.grafana?.connectionId ?? 0,
          fromRequired: d.grafana?.fromRequired ?? false,
          defaultFrom: d.grafana?.defaultFrom ?? (d.grafana?.fromRequired ? "" : "now-1h"),
          toRequired: d.grafana?.toRequired ?? false,
          defaultTo: d.grafana?.defaultTo ?? (d.grafana?.toRequired ? "" : "now"),
          maxResultKiB: optionalNumber(d.grafana?.maxResultKiB),
          maxRawMiB: optionalNumber(d.grafana?.maxRawMiB),
          queries: d.grafana?.queries?.length
            ? d.grafana.queries.map((q) => {
                const resolvedType =
                  q.dataType ??
                  (q.datasourceType ? defaultGrafanaDataType(q.datasourceType) : "metrics");
                const isMetrics = resolvedType === "metrics";
                return {
                  ...q,
                  dataType: resolvedType,
                  queryMode: q.queryMode ?? "",
                  interval: q.interval ?? "",
                  timeField: q.timeField ?? "",
                  maxDataPoints: optionalNumber(q.maxDataPoints),
                  maxLines: optionalNumber(q.maxLines),
                  maxPoints: isMetrics ? optionalNumber(q.maxPoints) : undefined,
                  changePointRatio: isMetrics ? optionalNumber(q.changePointRatio) : undefined,
                  maxChangePoints: isMetrics ? optionalNumber(q.maxChangePoints) : undefined,
                  // 只有 ES 有 count 模式；不依赖注册表是否已加载，非 ES 的残留由后端规范化清掉。
                  groupBy: q.queryMode === "count" ? q.groupBy?.trim() || undefined : undefined,
                  groupSize: q.queryMode === "count" ? optionalNumber(q.groupSize) : undefined,
                  logProcessors:
                    !isMetrics && q.logProcessors?.length
                      ? q.logProcessors.map((p) => ({
                          ...p,
                          keys: p.keys ? [...p.keys] : undefined,
                          fields: p.fields ? [...p.fields] : undefined,
                          masks: p.masks ? [...p.masks] : undefined,
                        }))
                      : undefined,
                };
              })
            : [emptyGrafanaQuery("A")],
        }
      : undefined,
    parameters: (d.parameters ?? []).map((p) => ({
      ...p,
      enum: enumApplies(p) && p.enum?.length ? [...p.enum] : undefined,
    })),
    outputFields: d.outputFields?.length
      ? d.outputFields.map((field) => ({
          ...field,
          processors: field.processors?.length
            ? field.processors.map((p) => ({
                ...p,
                keys: p.keys ? [...p.keys] : undefined,
                fields: p.fields ? [...p.fields] : undefined,
                masks: p.masks ? [...p.masks] : undefined,
              }))
            : undefined,
        }))
      : undefined,
    approval: !isGrafana && d.approval ? { ...d.approval } : undefined,
  };
}
