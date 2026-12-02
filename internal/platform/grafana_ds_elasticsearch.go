package platform

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// elasticsearchDatasource 覆盖 Elasticsearch 与 OpenSearch。
var elasticsearchDatasource = grafanaDatasourceSpec{
	Family:          "elasticsearch",
	Keywords:        []string{"elasticsearch", "opensearch"},
	DefaultDataType: "logs",
	Placeholder:     `例如：host.ip:"{{host_ip}}" AND level:error`,
	Modes: []grafanaQueryMode{
		{Value: "", Label: "原始文档（raw_data，默认）"},
		{Value: "logs", Label: "日志（logs）"},
		{Value: "count", Label: "聚合统计（count）"},
	},
	Options: []string{"maxLines", "timeField"},
	dialect: func(string) grafanaDialect {
		return grafanaDialect{
			quotes:       map[byte]quoteEscape{'"': escapeBackslash},
			luceneEscape: true,
			listArray:    &listArraySyntax{prefix: esArrayPrefix, quote: '"', sep: " OR ", hint: "field:({{参数}})"},
		}
	},
	payload: elasticsearchPayload,
}

func (q GrafanaQuery) esAggregation() bool {
	return grafanaDatasourceFamily(q.DatasourceType) == "elasticsearch" && q.QueryMode == "count"
}

var esFieldName = regexp.MustCompile(`^[A-Za-z0-9_.@-]{1,128}$`)

// renderESGroupBy 把分组字段中的占位符替换为参数值；未填的字段跳过，其余必须是合法字段名。
func renderESGroupBy(q GrafanaQuery, values map[string]grafanaRenderValue) ([]string, error) {
	var fields []string
	for _, part := range strings.Split(q.GroupBy, ",") {
		var listErr error
		name := strings.TrimSpace(grafanaVarPattern.ReplaceAllStringFunc(part, func(m string) string {
			v := values[m[2:len(m)-2]]
			if v.isList {
				listErr = fmt.Errorf("查询 %s 的分组字段不能使用数组参数：%s", q.RefID, m)
			}
			return v.text
		}))
		if listErr != nil {
			return nil, listErr
		}
		if name == "" {
			continue
		}
		if !esFieldName.MatchString(name) {
			return nil, fmt.Errorf("查询 %s 的分组字段无效：%s", q.RefID, name)
		}
		fields = append(fields, name)
	}
	if len(fields) == 0 && strings.TrimSpace(q.Interval) == "" {
		return nil, fmt.Errorf("查询 %s 的聚合统计缺少分组字段或时间分桶间隔", q.RefID)
	}
	return fields, nil
}

func elasticsearchPayload(item map[string]any, q GrafanaQuery, expr string, groupBy []string) {
	// 已确定是 ES 类数据源，不能再经 esAggregation 回查注册表（会形成包级变量初始化循环）。
	if q.QueryMode == "count" {
		item["query"] = expr
		item["metrics"] = []map[string]any{{"id": "1", "type": "count"}}
		size := q.GroupSize
		if size <= 0 {
			size = 20
		}
		aggs := make([]map[string]any, 0, len(groupBy)+1)
		for _, field := range groupBy {
			aggs = append(aggs, map[string]any{
				"id": strconv.Itoa(len(aggs) + 2), "type": "terms", "field": field,
				"settings": map[string]any{"size": strconv.Itoa(size), "order": "desc", "orderBy": "_count", "min_doc_count": "1"},
			})
		}
		timeField := strings.TrimSpace(q.TimeField)
		if timeField == "" {
			timeField = "@timestamp"
		}
		if interval := strings.TrimSpace(q.Interval); interval != "" {
			// 按时间分桶须放在最后一层，Grafana 才会按时序返回。
			aggs = append(aggs, map[string]any{
				"id": strconv.Itoa(len(aggs) + 2), "type": "date_histogram", "field": timeField,
				"settings": map[string]any{"interval": interval, "min_doc_count": "0"},
			})
		}
		item["bucketAggs"] = aggs
		item["timeField"] = timeField
		return
	}
	metricType := q.QueryMode
	if metricType != "raw_data" && metricType != "logs" {
		metricType = "raw_data"
	}
	item["query"] = expr
	item["metrics"] = []map[string]any{
		{"id": "1", "type": metricType, "settings": map[string]any{"size": strconv.Itoa(q.effectiveMaxLines())}},
	}
	item["bucketAggs"] = []any{}
	if strings.TrimSpace(q.TimeField) != "" {
		item["timeField"] = strings.TrimSpace(q.TimeField)
	}
}
