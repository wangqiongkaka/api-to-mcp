package platform

import "strings"

var lokiDatasource = grafanaDatasourceSpec{
	Family:          "loki",
	Keywords:        []string{"loki"},
	DefaultDataType: "logs",
	Placeholder:     `例如：{host="{{host_ip}}"} |= "error"`,
	Modes: []grafanaQueryMode{
		{Value: "", Label: "区间查询（range，默认）"},
		{Value: "instant", Label: "即时查询（instant）"},
	},
	Options: []string{"interval", "maxLines"},
	dialect: func(string) grafanaDialect {
		return grafanaDialect{
			quotes:       map[byte]quoteEscape{'"': escapeBackslash, '`': escapeRaw},
			lineComments: []string{"#"},
			// 标签正则匹配 =~ / !~，以及行过滤 |~
			regexOps: []string{"=~", "!~", "|~"},
		}
	},
	payload: func(item map[string]any, q GrafanaQuery, expr string, _ []string) {
		mode := q.QueryMode
		if mode != "instant" && mode != "range" {
			mode = "range"
		}
		maxLines := q.MaxLines
		if maxLines <= 0 {
			maxLines = grafanaDefaultMaxLines
		}
		item["expr"] = expr
		item["queryType"] = mode
		item["maxLines"] = maxLines
		if q.Interval != "" {
			item["interval"] = strings.TrimSpace(q.Interval)
		}
	},
}
