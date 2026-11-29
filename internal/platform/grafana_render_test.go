package platform

import (
	"strings"
	"testing"
)

func TestRenderGrafanaExprEscapesByDialect(t *testing.T) {
	client := func(s string) grafanaRenderValue { return grafanaRenderValue{text: s} }
	cases := []struct {
		name, dsType, expr string
		value              grafanaRenderValue
		want               string
		wantErr            string
	}{
		// VictoriaLogs：双引号与单引号都用反斜杠转义，反引号串不能含反引号，# 是注释。
		{"vmlogs 双引号注入", "victoriametrics-logs-datasource", `host:"{{v}}" | limit 10`, client(`a" or 1=1 | delete`), `host:"a\" or 1=1 | delete" | limit 10`, ""},
		{"vmlogs 反斜杠结尾", "victoriametrics-logs-datasource", `host:"{{v}}"`, client(`a\`), `host:"a\\"`, ""},
		{"vmlogs 单引号", "victoriametrics-logs-datasource", `host:'{{v}}'`, client(`it's "x"`), `host:'it\'s "x"'`, ""},
		{"vmlogs 反引号含反引号", "victoriametrics-logs-datasource", "host:`{{v}}`", client("a`b"), "", "原样字符串"},
		{"vmlogs 引号外时间", "victoriametrics-logs-datasource", `_time:[{{v}}, now]`, client("2026-11-29T06:30:00+08:00"), `_time:[2026-11-29T06:30:00+08:00, now]`, ""},
		{"vmlogs 引号外相对时间", "victoriametrics-logs-datasource", `_time:{{v}}`, client("now-1h"), `_time:now-1h`, ""},
		{"vmlogs 引号外空格", "victoriametrics-logs-datasource", `host:{{v}}`, client("a or b"), "", "引号外"},
		{"vmlogs 引号外注释符", "victoriametrics-logs-datasource", `host:{{v}}`, client("a#x"), "", "引号外"},
		{"vmlogs 注释中的引号不影响判断", "victoriametrics-logs-datasource", "# it's\nhost:{{v}}", client("a b"), "", "引号外"},
		// Loki：只有双引号和反引号是字符串。
		{"loki 双引号", "loki", `{host="{{v}}"}`, client(`x"}`), `{host="x\"}"}`, ""},
		{"loki 反引号", "loki", "{host=`{{v}}`}", client("x`"), "", "原样字符串"},
		// ClickHouse：单引号字符串，反斜杠是转义符。
		{"ck 单引号注入", "grafana-clickhouse-datasource", `SELECT 1 WHERE h = '{{v}}'`, client(`x' OR 1=1 --`), `SELECT 1 WHERE h = 'x'' OR 1=1 --'`, ""},
		{"ck 引号外列名", "grafana-clickhouse-datasource", `WHERE tenant_id = {{v}}`, client("tenant_id"), "", "只能是数字"},
		{"ck 引号外数字", "grafana-clickhouse-datasource", `WHERE code = {{v}} LIMIT 1`, client("-404.5"), `WHERE code = -404.5 LIMIT 1`, ""},
		{"ck 引号外相对时间", "grafana-clickhouse-datasource", `WHERE ts >= {{v}}`, client("now-1h"), "", "只能是数字"},
		{"ck 反斜杠结尾", "grafana-clickhouse-datasource", `WHERE h = '{{v}}' AND t = 1`, client(`x\`), `WHERE h = 'x\\' AND t = 1`, ""},
		{"ck 注释中的引号", "grafana-clickhouse-datasource", "-- it's\nWHERE h = {{v}}", client("1 OR 1=1"), "", "引号外"},
		{"ck 块注释中的引号", "grafana-clickhouse-datasource", "/* it's */ WHERE h = {{v}}", client("1 OR 1=1"), "", "引号外"},
		{"ck 引号外双横线", "grafana-clickhouse-datasource", `WHERE h = {{v}}`, client("1--"), "", "引号外"},
		// MySQL：反斜杠是转义符。
		{"mysql 单引号", "mysql", `WHERE h = '{{v}}'`, client(`a\' OR 1=1`), `WHERE h = 'a\\'' OR 1=1'`, ""},
		{"mysql 引号外列名", "mysql", `WHERE tenant_id = {{v}}`, client("tenant_id"), "", "只能是数字"},
		{"snowflake 单引号", "snowflake", `WHERE h = '{{v}}'`, client(`x\' OR 1=1`), `WHERE h = 'x\\'' OR 1=1'`, ""},
		{"mysql 反引号标识符", "mysql", "SELECT `{{v}}` FROM t", client("a`b"), "SELECT `a``b` FROM t", ""},
		// PostgreSQL：引号写两遍，反斜杠原样保留；E'' 字符串按反斜杠转义。
		{"postgres 单引号", "grafana-postgresql-datasource", `WHERE h = '{{v}}'`, client(`a\' OR 1=1`), `WHERE h = 'a\'' OR 1=1'`, ""},
		{"postgres E 字符串", "grafana-postgresql-datasource", `WHERE h = E'{{v}}'`, client(`a\'`), `WHERE h = E'a\\'''`, ""},
		{"postgres 已有两个引号", "grafana-postgresql-datasource", `WHERE n = 'it''s' AND h = {{v}}`, client("x y"), "", "引号外"},
		// Elasticsearch：短语转义，引号外转义 Lucene 保留字符。
		{"es 短语", "elasticsearch", `host:"{{v}}"`, client(`a" OR level:*`), `host:"a\" OR level:*"`, ""},
		{"es 引号外", "elasticsearch", `host:{{v}}`, client("www.baidu-x.com:80"), `host:www.baidu\-x.com\:80`, ""},
		// 工具配置中的值（固定参数、默认时间、枚举）引号外不受限制，也不额外转义。
		{"受信值引号外", "elasticsearch", `{{v}}`, grafanaRenderValue{text: "level:error AND -debug", trusted: true}, `level:error AND -debug`, ""},
		{"受信值引号内仍转义", "victoriametrics-logs-datasource", `host:"{{v}}"`, grafanaRenderValue{text: `a"b`, trusted: true}, `host:"a\"b"`, ""},
		// 未知数据源：引号内拒绝引号、反斜杠和换行。
		{"未知数据源", "some-plugin", `x="{{v}}"`, client(`a"b`), "", "无法确认转义规则"},
		{"未知数据源普通值", "some-plugin", `x="{{v}}"`, client("a b"), `x="a b"`, ""},
		// 未填写的选填参数仍渲染为空字符串。
		{"空值", "victoriametrics-logs-datasource", `host:{{v}}`, grafanaRenderValue{trusted: true}, `host:`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := renderGrafanaExpr(tc.expr, tc.dsType, "A", map[string]grafanaRenderValue{"v": tc.value})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("应报错包含 %q，实际 %v（输出 %q）", tc.wantErr, err, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错：%v", err)
			}
			if got != tc.want {
				t.Fatalf("渲染结果不符\n期望：%s\n实际：%s", tc.want, got)
			}
		})
	}
}

func TestResolveOptionalSegments(t *testing.T) {
	filled := map[string]bool{"domain": true, "from": true}
	cases := map[string]string{
		`host:="{{domain}}" [[status:={{status}}]] | stats count()`:    `host:="{{domain}}"  | stats count()`,
		`[[host:="{{domain}}"]] [[up:="{{upstream}}"]]`:                `host:="{{domain}}" `,
		`[[a:{{status}} b:{{domain}}]]`:                                `a:{{status}} b:{{domain}}`,
		`SELECT [[1,2],[3]] AS arr WHERE 1=1 [[AND s = '{{status}}']]`: `SELECT [[1,2],[3]] AS arr WHERE 1=1 `,
		`x [[outer [[AND y = {{status}}]] end`:                         `x [[outer  end`,
		`unclosed [[ {{status}}`:                                       `unclosed [[ {{status}}`,
	}
	for in, want := range cases {
		if got := resolveOptionalSegments(in, filled); got != want {
			t.Errorf("可选片段处理不符\n输入：%s\n期望：%s\n实际：%s", in, want, got)
		}
	}
}
