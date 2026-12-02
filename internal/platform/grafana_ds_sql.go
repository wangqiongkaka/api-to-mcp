package platform

import (
	"regexp"
	"strings"
)

var sqlModes = []grafanaQueryMode{
	{Value: "", Label: "表格（table，默认）"},
	{Value: "time_series", Label: "时序（time_series）"},
}

const sqlPlaceholder = "例如：SELECT * FROM events WHERE host_ip = '{{host_ip}}' LIMIT 100"

var clickhouseDatasource = grafanaDatasourceSpec{
	Family:              "clickhouse",
	Keywords:            []string{"clickhouse"},
	DefaultDataType:     "metrics",
	Placeholder:         sqlPlaceholder,
	Modes:               sqlModes,
	Options:             []string{},
	RequireMaxLinesExpr: true,
	dialect: func(string) grafanaDialect {
		return grafanaDialect{
			quotes:        map[byte]quoteEscape{'\'': escapeBackslashDouble, '"': escapeBackslashDouble, '`': escapeBackslashDouble},
			lineComments:  []string{"--", "#"},
			blockComments: true,
			numericOnly:   true,
			listArray:     &listArraySyntax{prefix: sqlArrayPrefix, quote: '\'', sep: ", ", hint: "IN ({{参数}})"},
		}
	},
	payload: func(item map[string]any, q GrafanaQuery, expr string, _ []string) {
		formatCode := 1 // 1 = Table, 0 = TimeSeries
		if q.QueryMode == "time_series" {
			formatCode = 0
		}
		item["rawSql"] = expr
		item["queryType"] = "sql"
		item["format"] = formatCode
	},
}

var sqlDatasource = grafanaDatasourceSpec{
	Family:              "sql",
	Keywords:            []string{"mysql", "postgres", "mssql", "sqlite", "trino", "oracle", "snowflake"},
	DefaultDataType:     "metrics",
	Placeholder:         sqlPlaceholder,
	Modes:               sqlModes,
	Options:             []string{},
	RequireMaxLinesExpr: true,
	// MySQL 与 PostgreSQL 的反斜杠规则相反，需按具体类型区分。
	dialect: func(dsType string) grafanaDialect {
		t := strings.ToLower(dsType)
		list := &listArraySyntax{prefix: sqlArrayPrefix, quote: '\'', sep: ", ", hint: "IN ({{参数}})"}
		switch {
		case strings.Contains(t, "mysql"):
			return grafanaDialect{quotes: map[byte]quoteEscape{'\'': escapeBackslashDouble, '"': escapeBackslashDouble, '`': escapeDouble}, lineComments: []string{"--", "#"}, blockComments: true, numericOnly: true, listArray: list}
		case strings.Contains(t, "snowflake"):
			return grafanaDialect{quotes: map[byte]quoteEscape{'\'': escapeBackslashDouble, '"': escapeDouble}, lineComments: []string{"--", "//"}, blockComments: true, numericOnly: true, listArray: list}
		}
		return grafanaDialect{quotes: map[byte]quoteEscape{'\'': escapeDouble, '"': escapeDouble}, lineComments: []string{"--"}, blockComments: true, postgresE: strings.Contains(t, "postgres"), numericOnly: true, listArray: list}
	},
	payload: func(item map[string]any, q GrafanaQuery, expr string, _ []string) {
		format := q.QueryMode
		if format != "table" && format != "time_series" {
			format = "table"
		}
		item["rawSql"] = expr
		item["rawQuery"] = true
		item["format"] = format
	},
}

// sqlTrailingLimit 匹配语句末尾手写的数字 LIMIT（含 OFFSET 或 MySQL 的 a, b 写法），自动追加前须拒绝以免出现两个 LIMIT。
var sqlTrailingLimit = regexp.MustCompile(`(?is)\blimit\s+\d+(\s*,\s*\d+|\s+offset\s+\d+)?[\s;]*$`)

// sqlAutoLimit 表示未写 {{maxLines}} 的 SQL 日志查询可在末尾自动追加 LIMIT；MSSQL（TOP）与 Oracle（FETCH）语法不同，仍须手写。
func sqlAutoLimit(dsType string) bool {
	t := strings.ToLower(dsType)
	return !strings.Contains(t, "mssql") && !strings.Contains(t, "oracle")
}
