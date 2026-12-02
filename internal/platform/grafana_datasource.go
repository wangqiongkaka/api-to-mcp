package platform

import (
	"net/http"
	"strings"
)

// grafanaDatasourceSpec 收拢一类 Grafana 数据源的全部差异：归类关键词、转义方言、默认数据类型、
// 查询模式与请求体字段。结果处理（时序分析、日志处理）只依赖 Grafana DataFrame，与数据源无关，不在这里。
// 新增一类数据源：新建 grafana_ds_<名称>.go 定义 spec，并加入 grafanaDatasourceSpecs。
type grafanaDatasourceSpec struct {
	Family string `json:"family"`
	// Keywords 在数据源类型（小写）中按子串匹配，命中任一即归入本类。
	Keywords        []string           `json:"keywords"`
	DefaultDataType string             `json:"defaultDataType"`
	Placeholder     string             `json:"placeholder"`
	Modes           []grafanaQueryMode `json:"modes"`
	// Options 为编辑页要展示的可选配置项：interval、maxDataPoints、maxLines、timeField。
	Options []string `json:"options"`
	// RequireMaxLinesExpr 表示该数据源协议不支持独立 maxLines 字段，日志查询须在语句中通过 {{maxLines}} 限制条数。
	RequireMaxLinesExpr bool `json:"requireMaxLinesExpr,omitempty"`
	// dialect 接收数据源类型，同一类内部可再细分（如 MySQL 与 PostgreSQL 的反斜杠规则相反）。
	dialect func(dsType string) grafanaDialect
	// payload 把渲染后的查询语句写入 /api/ds/query 的单条查询；refId 与 datasource 已由调用方填好。
	payload func(item map[string]any, q GrafanaQuery, expr string, groupBy []string)
}

type grafanaQueryMode struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// grafanaDatasourceSpecs 按顺序匹配，先命中先用：victorialogs 的 victoriametrics-logs 必须排在 prometheus 的 victoriametrics 之前。
var grafanaDatasourceSpecs = []grafanaDatasourceSpec{
	victoriaLogsDatasource,
	lokiDatasource,
	prometheusDatasource,
	clickhouseDatasource,
	sqlDatasource,
	elasticsearchDatasource,
}

// genericDatasource 兜底未识别的数据源：只写 expr，引号内拒绝任何引号、反斜杠或换行。
var genericDatasource = grafanaDatasourceSpec{
	Family:          "generic",
	Keywords:        []string{},
	DefaultDataType: "metrics",
	Placeholder:     "输入查询语句，使用 {{host_ip}} 声明变量",
	Modes:           []grafanaQueryMode{},
	Options:         []string{},
	dialect: func(string) grafanaDialect {
		return grafanaDialect{quotes: map[byte]quoteEscape{'"': escapeStrict, '\'': escapeStrict, '`': escapeStrict}}
	},
	payload: func(item map[string]any, _ GrafanaQuery, expr string, _ []string) {
		item["expr"] = expr
	},
}

func grafanaSpecOf(dsType string) grafanaDatasourceSpec {
	t := strings.ToLower(strings.TrimSpace(dsType))
	for _, spec := range grafanaDatasourceSpecs {
		for _, kw := range spec.Keywords {
			if strings.Contains(t, kw) {
				return spec
			}
		}
	}
	return genericDatasource
}

func grafanaDatasourceFamily(dsType string) string {
	return grafanaSpecOf(dsType).Family
}

func defaultGrafanaDataType(dsType string) string {
	return grafanaSpecOf(dsType).DefaultDataType
}

func grafanaDialectOf(dsType string) grafanaDialect {
	return grafanaSpecOf(dsType).dialect(dsType)
}

func buildGrafanaQueryPayload(q GrafanaQuery, renderedExpr string, groupBy []string) map[string]any {
	item := map[string]any{
		"refId": strings.TrimSpace(q.RefID),
		"datasource": map[string]any{
			"uid":  strings.TrimSpace(q.DatasourceUID),
			"type": strings.TrimSpace(q.DatasourceType),
		},
	}
	grafanaSpecOf(q.DatasourceType).payload(item, q, renderedExpr, groupBy)
	return item
}

// grafanaDatasourceTypes 把注册表下发给前端，前端据此归类数据源、展示查询模式与示例，不再维护一份副本。
func (a *App) grafanaDatasourceTypes(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, map[string]any{"specs": grafanaDatasourceSpecs, "fallback": genericDatasource})
}
