package platform

import "strings"

// prometheusDatasource 覆盖 Prometheus 及兼容其查询协议的时序库（VictoriaMetrics、Thanos、Mimir 等）。
var prometheusDatasource = grafanaDatasourceSpec{
	Family:          "prometheus",
	Keywords:        []string{"prometheus", "victoriametrics"},
	DefaultDataType: "metrics",
	Placeholder:     `例如：up{instance=~"{{host_ip}}.*"}`,
	Modes: []grafanaQueryMode{
		{Value: "", Label: "区间查询（range，默认）"},
		{Value: "instant", Label: "即时查询（instant）"},
	},
	Options: []string{"interval", "maxDataPoints"},
	dialect: func(string) grafanaDialect {
		return grafanaDialect{
			quotes:       map[byte]quoteEscape{'"': escapeBackslash, '\'': escapeBackslash, '`': escapeRaw},
			lineComments: []string{"#"},
			regexOps:     []string{"=~", "!~"},
		}
	},
	payload: func(item map[string]any, q GrafanaQuery, expr string, _ []string) {
		instant := q.QueryMode == "instant"
		item["expr"] = expr
		item["instant"] = instant
		item["range"] = !instant
		if q.Interval != "" {
			item["interval"] = strings.TrimSpace(q.Interval)
		}
		if q.MaxDataPoints > 0 {
			item["maxDataPoints"] = q.MaxDataPoints
		}
	},
}
