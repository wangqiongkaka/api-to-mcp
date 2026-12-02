package platform

import "strings"

var victoriaLogsDatasource = grafanaDatasourceSpec{
	Family:          "victorialogs",
	Keywords:        []string{"victoriametrics-logs", "victorialogs", "vmlogs"},
	DefaultDataType: "logs",
	Placeholder:     `例如：host:"{{host_ip}}" AND _msg:error`,
	Modes: []grafanaQueryMode{
		{Value: "", Label: "日志列表（instant，默认）"},
		{Value: "stats", Label: "聚合统计（stats）"},
		{Value: "statsRange", Label: "区间统计（statsRange）"},
		{Value: "hits", Label: "命中分布（hits）"},
	},
	Options: []string{"interval", "maxLines"},
	dialect: func(string) grafanaDialect {
		return grafanaDialect{
			quotes:       map[byte]quoteEscape{'"': escapeBackslash, '\'': escapeBackslash, '`': escapeRaw},
			lineComments: []string{"#"},
			listArray:    &listArraySyntax{prefix: vlArrayPrefix, quote: '"', sep: ", ", hint: "field:in({{参数}})"},
		}
	},
	payload: func(item map[string]any, q GrafanaQuery, expr string, _ []string) {
		mode := q.QueryMode
		switch mode {
		case "instant", "stats", "statsRange", "hits":
		default:
			mode = "instant"
		}
		item["expr"] = expr
		item["queryType"] = mode
		item["maxLines"] = q.effectiveMaxLines()
		if q.Interval != "" {
			item["step"] = strings.TrimSpace(q.Interval)
			item["interval"] = strings.TrimSpace(q.Interval)
		}
	},
}
