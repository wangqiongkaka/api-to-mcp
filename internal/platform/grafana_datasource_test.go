package platform

import (
	"encoding/json"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// 固定数据源归类结果：注册表按顺序匹配，victoriametrics-logs 必须先于 prometheus 的 victoriametrics 命中。
func TestGrafanaDatasourceFamilyAndDefaults(t *testing.T) {
	cases := []struct{ dsType, family, dataType string }{
		{"prometheus", "prometheus", "metrics"},
		{"victoriametrics-metrics-datasource", "prometheus", "metrics"},
		{"victoriametrics-logs-datasource", "victorialogs", "logs"},
		{"VictoriaLogs", "victorialogs", "logs"},
		{"loki", "loki", "logs"},
		{"grafana-clickhouse-datasource", "clickhouse", "metrics"},
		{"mysql", "sql", "metrics"},
		{"grafana-postgresql-datasource", "sql", "metrics"},
		{"elasticsearch", "elasticsearch", "logs"},
		{"grafana-opensearch-datasource", "elasticsearch", "logs"},
		{"influxdb", "generic", "metrics"},
		{"", "generic", "metrics"},
	}
	for _, c := range cases {
		if got := grafanaDatasourceFamily(c.dsType); got != c.family {
			t.Errorf("%q 应归为 %s，实际 %s", c.dsType, c.family, got)
		}
		if got := defaultGrafanaDataType(c.dsType); got != c.dataType {
			t.Errorf("%q 默认数据类型应为 %s，实际 %s", c.dsType, c.dataType, got)
		}
	}
}

func TestGrafanaArrayParameter(t *testing.T) {
	def := Definition{
		Kind: "grafana", Name: "cpu_multi", Description: "多主机 CPU", TimeoutSeconds: 15,
		Grafana: &GrafanaConfig{ConnectionID: 1, DefaultFrom: "now-1h", DefaultTo: "now", Queries: []GrafanaQuery{
			{RefID: "A", DatasourceUID: "p", DatasourceType: "prometheus",
				Expr: `avg by (mode, ip) (irate(node_cpu_seconds_total{mode!="idle", ip=~"{{host_ip}}"}[2m])) * 100`},
			{RefID: "B", DatasourceUID: "p", DatasourceType: "prometheus",
				Expr: `up{instance=~"{{host_ip}}:9100"[[, job!~"{{skip_jobs}}"]]}`},
			{RefID: "C", DatasourceUID: "l", DatasourceType: "loki",
				Expr: `{ip=~"{{host_ip}}"} |~ "{{host_ip}}"`},
			{RefID: "D", DatasourceUID: "ch", DatasourceType: "grafana-clickhouse-datasource",
				Expr: `SELECT * FROM logs WHERE ip IN ({{host_ip}}) [[AND job NOT IN ({{skip_jobs}})]]`},
			{RefID: "E", DatasourceUID: "pg", DatasourceType: "grafana-postgresql-datasource",
				Expr: `SELECT * FROM logs WHERE ip IN ({{host_ip}})`},
			{RefID: "F", DatasourceUID: "vl", DatasourceType: "victoriametrics-logs-datasource",
				Expr: `ip:in({{host_ip}}) [[NOT job:in({{skip_jobs}})]]`},
			{RefID: "G", DatasourceUID: "es", DatasourceType: "elasticsearch",
				Expr: `ip:({{host_ip}})`},
		}},
		Parameters: []Parameter{
			{Name: "host_ip", In: "query", Type: "array", Required: true, NonEmpty: true},
			{Name: "skip_jobs", In: "query", Type: "array"},
		},
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("合法多数据源数组参数应通过校验：%v", err)
	}
	hostSchema := def.InputSchema()["properties"].(map[string]any)["host_ip"].(map[string]any)
	if !reflect.DeepEqual(hostSchema["items"], map[string]any{"type": "string"}) || hostSchema["maxItems"] != grafanaMaxArrayItems || hostSchema["minItems"] != 1 {
		t.Fatalf("数组参数的输入结构不符：%#v", hostSchema)
	}

	conn := grafanaConnectionRecord{GrafanaConnection: GrafanaConnection{ID: 1, BaseURL: "https://grafana.example.com", AuthType: "bearer"}, Credentials: grafanaCredentials{Token: "t"}}
	exprs := func(args map[string]any) ([]string, error) {
		req, _, _, err := def.buildGrafanaRequest(conn, args)
		if err != nil {
			return nil, err
		}
		var payload struct {
			Queries []map[string]any `json:"queries"`
		}
		body, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(body, &payload)
		out := make([]string, len(payload.Queries))
		for i, q := range payload.Queries {
			if s, ok := q["expr"].(string); ok {
				out[i] = s
			} else if s, ok := q["rawSql"].(string); ok {
				out[i] = s
			} else if s, ok := q["query"].(string); ok {
				out[i] = s
			}
		}
		return out, nil
	}
	got, err := exprs(map[string]any{"host_ip": []any{"192.168.1.1", " 10.0.0.2 "}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`avg by (mode, ip) (irate(node_cpu_seconds_total{mode!="idle", ip=~"(?:192\\.168\\.1\\.1|10\\.0\\.0\\.2)"}[2m])) * 100`,
		`up{instance=~"(?:192\\.168\\.1\\.1|10\\.0\\.0\\.2):9100"}`,
		`{ip=~"(?:192\\.168\\.1\\.1|10\\.0\\.0\\.2)"} |~ "(?:192\\.168\\.1\\.1|10\\.0\\.0\\.2)"`,
		`SELECT * FROM logs WHERE ip IN ('192.168.1.1', '10.0.0.2') `,
		`SELECT * FROM logs WHERE ip IN ('192.168.1.1', '10.0.0.2')`,
		`ip:in("192.168.1.1", "10.0.0.2") `,
		`ip:("192.168.1.1" OR "10.0.0.2")`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("数组应按各数据源方言展开：\n got=%q\nwant=%q", got, want)
	}
	got, err = exprs(map[string]any{"host_ip": []any{"1.1.1.1"}, "skip_jobs": []any{"a'b", `x"y\`}})
	if err != nil ||
		got[1] != `up{instance=~"(?:1\\.1\\.1\\.1):9100", job!~"(?:a'b|x\"y\\\\)"}` ||
		got[3] != `SELECT * FROM logs WHERE ip IN ('1.1.1.1') AND job NOT IN ('a''b', 'x"y\\')` ||
		got[5] != `ip:in("1.1.1.1") NOT job:in("a'b", "x\"y\\")` {
		t.Fatalf("可选数组与防注入转义不符：%v %q", err, got)
	}

	for name, args := range map[string]map[string]any{
		"必填数组为空": {"host_ip": []any{}},
		"元素非字符串": {"host_ip": []any{float64(1)}},
		"元素为空白":  {"host_ip": []any{" "}},
		"超过上限":   {"host_ip": make([]any, grafanaMaxArrayItems+1)},
	} {
		if _, err := exprs(args); err == nil {
			t.Errorf("%s 应被拦截", name)
		}
	}

	bad := map[string]GrafanaQuery{
		"等值匹配引号内":       {DatasourceType: "prometheus", Expr: `up{ip="{{host_ip}}"}`},
		"引号外":           {DatasourceType: "prometheus", Expr: `up{ip=~{{host_ip}}}`},
		"注释中":           {DatasourceType: "prometheus", Expr: "up # ip=~\"{{host_ip}}\"\n"},
		"VictoriaLogs引号内": {DatasourceType: "victoriametrics-logs-datasource", Expr: `ip:~"{{host_ip}}"`},
		"VictoriaLogs错误语法": {DatasourceType: "victoriametrics-logs-datasource", Expr: `ip:{{host_ip}}`},
		"SQL正则写法":        {DatasourceType: "mysql", Expr: `SELECT 1 WHERE ip REGEXP '{{host_ip}}'`},
		"SQL引号内IN":       {DatasourceType: "grafana-clickhouse-datasource", Expr: `SELECT 1 WHERE ip IN ('{{host_ip}}')`},
		"SQL注释内IN":       {DatasourceType: "grafana-clickhouse-datasource", Expr: `SELECT 1 -- IN ({{host_ip}})`},
		"SQL未闭合括号":       {DatasourceType: "mysql", Expr: `SELECT 1 WHERE ip IN ({{host_ip}} OR 1=1)`},
		"ES等值写法":         {DatasourceType: "elasticsearch", Expr: `ip:{{host_ip}}`},
		"ES 分组字段":       {DatasourceType: "elasticsearch", QueryMode: "count", Expr: `*`, GroupBy: "{{host_ip}}"},
		"可选片段内仍须合规":     {DatasourceType: "prometheus", Expr: `up[[{ip="{{host_ip}}"}]]`},
	}
	for name, q := range bad {
		d := def
		g := *def.Grafana
		q.RefID, q.DatasourceUID = "A", "x"
		g.Queries = []GrafanaQuery{q}
		d.Grafana = &g
		d.Parameters = def.Parameters[:1]
		if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "数组") {
			t.Errorf("%s：数组参数位置不合规应在保存时拦截，实际 %v", name, err)
		}
	}
}

// 新增数据源时漏填字段会在这里报错；Options 只能取前端认识的配置项。
func TestGrafanaDatasourceSpecsComplete(t *testing.T) {
	known := map[string]bool{"interval": true, "maxDataPoints": true, "maxLines": true, "timeField": true}
	seen := map[string]bool{}
	for _, spec := range append(slices.Clone(grafanaDatasourceSpecs), genericDatasource) {
		if spec.Family == "" || seen[spec.Family] || spec.dialect == nil || spec.payload == nil || spec.Placeholder == "" ||
			(spec.DefaultDataType != "metrics" && spec.DefaultDataType != "logs") || spec.Modes == nil || spec.Options == nil {
			t.Fatalf("数据源定义不完整或重复：%+v", spec)
		}
		seen[spec.Family] = true
		if spec.Family != "generic" && len(spec.Keywords) == 0 {
			t.Fatalf("%s 缺少归类关键词", spec.Family)
		}
		for _, o := range spec.Options {
			if !known[o] {
				t.Fatalf("%s 的配置项 %s 前端无法识别", spec.Family, o)
			}
		}
		wantRequireExpr := spec.Family == "clickhouse" || spec.Family == "sql"
		if spec.RequireMaxLinesExpr != wantRequireExpr {
			t.Fatalf("%s 的 RequireMaxLinesExpr=%v，期望 %v", spec.Family, spec.RequireMaxLinesExpr, wantRequireExpr)
		}
	}
	b, err := json.Marshal(map[string]any{"specs": grafanaDatasourceSpecs, "fallback": genericDatasource})
	if err != nil || !strings.Contains(string(b), `"modes":[{"value":"","label":"区间查询（range，默认）"},{"value":"instant"`) {
		t.Fatalf("下发给前端的注册表不符：%v %s", err, b)
	}
}
