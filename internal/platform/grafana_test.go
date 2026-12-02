package platform

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestValidateGrafanaConnectionAndAuth(t *testing.T) {
	name, baseURL, origin, creds, err := validateGrafanaConnection(grafanaConnectionInput{
		Name:     "生产 Grafana ",
		BaseURL:  "https://Grafana.Example.com/sub/",
		AuthType: "bearer",
		Token:    "glsa_secret_token",
	}, nil)
	if err != nil {
		t.Fatalf("合法 Bearer 连接应通过校验：%v", err)
	}
	if name != "生产 Grafana" || baseURL != "https://Grafana.Example.com/sub" || origin != "https://grafana.example.com" {
		t.Fatalf("规范化结果不符：%q %q %q", name, baseURL, origin)
	}
	req, _ := http.NewRequest("GET", baseURL+"/api/datasources", nil)
	if err := applyGrafanaAuth(req, "bearer", creds); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer glsa_secret_token" {
		t.Fatalf("Bearer 头不符：%q", got)
	}

	// 编辑时留空密码应保留原 Basic Auth 凭据
	oldBasic := &grafanaCredentials{Username: "ops", Password: "old-password"}
	_, _, _, basicCreds, err := validateGrafanaConnection(grafanaConnectionInput{
		Name:     "Basic Grafana",
		BaseURL:  "http://127.0.0.1:3000",
		AuthType: "basic",
		Username: "ops",
	}, oldBasic)
	if err != nil {
		t.Fatalf("留空密码保留旧凭据失败：%v", err)
	}
	reqBasic, _ := http.NewRequest("GET", "http://127.0.0.1:3000/api/datasources", nil)
	if err := applyGrafanaAuth(reqBasic, "basic", basicCreds); err != nil {
		t.Fatal(err)
	}
	wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("ops:old-password"))
	if got := reqBasic.Header.Get("Authorization"); got != wantBasic {
		t.Fatalf("Basic Auth 头不符：%q != %q", got, wantBasic)
	}

	// Cookie 认证与防头注入校验
	_, _, _, cookieCreds, err := validateGrafanaConnection(grafanaConnectionInput{
		Name:     "Cookie Grafana",
		BaseURL:  "http://127.0.0.1:3000",
		AuthType: "cookie",
		Cookie:   "grafana_session=abc123",
	}, nil)
	if err != nil {
		t.Fatalf("合法 Cookie 连接失败：%v", err)
	}
	reqCookie, _ := http.NewRequest("GET", "http://127.0.0.1:3000/api/datasources", nil)
	if err := applyGrafanaAuth(reqCookie, "cookie", cookieCreds); err != nil {
		t.Fatal(err)
	}
	if got := reqCookie.Header.Get("Cookie"); got != "grafana_session=abc123" {
		t.Fatalf("Cookie 头不符：%q", got)
	}

	if _, _, _, _, err := validateGrafanaConnection(grafanaConnectionInput{
		Name:     "Bad Cookie",
		BaseURL:  "http://127.0.0.1:3000",
		AuthType: "cookie",
		Cookie:   "a=1\r\nX-Injected: yes",
	}, nil); err == nil {
		t.Fatal("包含换行的 Cookie 应被拒绝")
	}
}

func TestGrafanaDefinitionValidateAndSchema(t *testing.T) {
	valid := Definition{
		Kind:           "grafana",
		Name:           "query_host_overview",
		Description:    "按主机 IP 查询指标与日志",
		TimeoutSeconds: 15,
		Grafana: &GrafanaConfig{
			ConnectionID: 1,
			FromRequired: false,
			DefaultFrom:  "now-1h",
			ToRequired:   true,
			Queries: []GrafanaQuery{
				{
					RefID:          "A",
					DatasourceUID:  "prom-uid",
					DatasourceType: "prometheus",
					Expr:           `up{instance=~"{{host_ip}}.*"}`,
				},
				{
					RefID:          "B",
					DatasourceUID:  "vmlogs-uid",
					DatasourceType: "victoriametrics-logs-datasource",
					Expr:           `host:"{{host_ip}}" AND _time:[{{from}}, {{to}}]`,
					MaxLines:       50,
				},
			},
		},
		Parameters: []Parameter{
			{Name: "host_ip", Description: "主机 IP", In: "query", Type: "string", Required: true, NonEmpty: true},
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("合法多查询 Grafana 定义应通过校验：%v", err)
	}

	schema := valid.InputSchema()
	props := schema["properties"].(map[string]any)
	fromProp := props["from"].(map[string]any)
	if fromProp["default"] != "now-1h" {
		t.Fatalf("from 应包含 default=now-1h，实际：%#v", fromProp)
	}
	toProp := props["to"].(map[string]any)
	if toProp["pattern"] != `\S` {
		t.Fatalf("必填 to 应包含非空 pattern，实际：%#v", toProp)
	}
	required := schema["required"].([]string)
	if len(required) != 2 || required[0] != "to" || required[1] != "host_ip" {
		t.Fatalf("required 列表不符：%#v", required)
	}

	// 非法场景
	cases := []struct {
		name   string
		mutate func(*Definition)
	}{
		{"缺少默认 from", func(d *Definition) { d.Grafana.DefaultFrom = "" }},
		{"未配置占位符参数", func(d *Definition) { d.Grafana.Queries[0].Expr = `up{env="{{env}}"}` }},
		{"存在未引用死参数", func(d *Definition) {
			d.Parameters = append(d.Parameters, Parameter{Name: "unused", In: "query", Type: "string", Required: true})
		}},
		{"重复定义内置 from 参数", func(d *Definition) {
			d.Parameters = append(d.Parameters, Parameter{Name: "from", In: "query", Type: "string", Required: true})
		}},
		{"重复定义内置 maxLines 参数", func(d *Definition) {
			d.Parameters = append(d.Parameters, Parameter{Name: "MAXLINES", In: "query", Type: "integer", Required: true})
		}},
		{"内置 maxLines 大小写错误", func(d *Definition) {
			d.Grafana.Queries[1].Expr = `host:"{{host_ip}}" | limit {{maxlines}}`
		}},
		{"metrics 查询使用 maxLines", func(d *Definition) {
			d.Grafana.Queries[0].Expr = `up{instance=~"{{host_ip}}"} | limit {{maxLines}}`
		}},
		{"ClickHouse 日志末尾手写 LIMIT 时不能自动追加", func(d *Definition) {
			d.Grafana.Queries = append(d.Grafana.Queries, GrafanaQuery{
				RefID: "C", DatasourceUID: "u3", DatasourceType: "grafana-clickhouse-datasource", DataType: "logs",
				Expr: `SELECT * FROM logs WHERE ip='{{host_ip}}' LIMIT 100`,
			})
		}},
		{"SQL 日志仅在行注释含 maxLines", func(d *Definition) {
			d.Grafana.Queries = append(d.Grafana.Queries, GrafanaQuery{
				RefID: "C", DatasourceUID: "u3", DatasourceType: "mssql", DataType: "logs",
				Expr: "SELECT * FROM logs WHERE ip='{{host_ip}}' -- TOP {{maxLines}}",
			})
		}},
		{"SQL 日志仅在块注释含 maxLines", func(d *Definition) {
			d.Grafana.Queries = append(d.Grafana.Queries, GrafanaQuery{
				RefID: "C", DatasourceUID: "u3", DatasourceType: "mssql", DataType: "logs",
				Expr: "SELECT * FROM logs WHERE ip='{{host_ip}}' /* TOP {{maxLines}} */",
			})
		}},
		{"SQL 日志仅在字符串字面量含 maxLines", func(d *Definition) {
			d.Grafana.Queries = append(d.Grafana.Queries, GrafanaQuery{
				RefID: "C", DatasourceUID: "u3", DatasourceType: "oracle", DataType: "logs",
				Expr: "SELECT * FROM logs WHERE ip='{{host_ip}}' AND tag='{{maxLines}}'",
			})
		}},
		{"空占位符", func(d *Definition) { d.Grafana.Queries[0].Expr = `up{instance="{{}}"}` }},
		{"RefID 重复", func(d *Definition) { d.Grafana.Queries[1].RefID = "a" }},
		{"数组参数不能写在 VictoriaLogs 引号内", func(d *Definition) {
			d.Parameters[0].Type = "array"
			d.Grafana.Queries[1].Expr = `host:"{{host_ip}}"`
		}},
		{"说明超长", func(d *Definition) { d.Grafana.Queries[0].Description = strings.Repeat("说", 201) }},
		{"非法 dataType", func(d *Definition) { d.Grafana.Queries[0].DataType = "traces" }},
		{"不支持调用审批", func(d *Definition) { d.Approval = &ApprovalRule{Approver: "self"} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			copyDef := valid
			g := *valid.Grafana
			g.Queries = append([]GrafanaQuery{}, valid.Grafana.Queries...)
			copyDef.Grafana = &g
			copyDef.Parameters = append([]Parameter{}, valid.Parameters...)
			tc.mutate(&copyDef)
			if err := copyDef.Validate(); err == nil {
				t.Fatalf("场景 %s 应校验失败", tc.name)
			}
		})
	}
}

func TestBuildGrafanaRequestMultiDatasourceAndDefaults(t *testing.T) {
	def := Definition{
		Kind:           "grafana",
		Name:           "multi_ds_query",
		Description:    "多数据源联合查询",
		TimeoutSeconds: 15,
		Grafana: &GrafanaConfig{
			ConnectionID: 1,
			FromRequired: false,
			DefaultFrom:  "now-30m",
			ToRequired:   false,
			DefaultTo:    "now",
			Queries: []GrafanaQuery{
				{RefID: "prom", DatasourceUID: "u1", DatasourceType: "prometheus", Expr: `up{ip="{{host_ip}}"}`, QueryMode: "instant", Interval: "1m", MaxDataPoints: 500},
				{RefID: "loki", DatasourceUID: "u2", DatasourceType: "loki", Expr: `{host="{{host_ip}}"}`, MaxLines: 20},
				{RefID: "vmlogs", DatasourceUID: "u3", DatasourceType: "victoriametrics-logs-datasource", Expr: `host:"{{host_ip}}"`, QueryMode: "statsRange", Interval: "5m"},
				{RefID: "ch", DatasourceUID: "u4", DatasourceType: "grafana-clickhouse-datasource", Expr: `SELECT * FROM logs WHERE ip='{{host_ip}}' AND ts>='{{from}}'`},
				{RefID: "mysql", DatasourceUID: "u5", DatasourceType: "mysql", Expr: `SELECT * FROM hosts WHERE ip='{{host_ip}}'`},
				{RefID: "es", DatasourceUID: "u6", DatasourceType: "grafana-opensearch-datasource", Expr: `host.ip:"{{host_ip}}"`, MaxLines: 15, TimeField: "@timestamp"},
			},
		},
		Parameters: []Parameter{
			{Name: "host_ip", In: "query", Type: "string", Required: true, NonEmpty: true},
		},
	}
	conn := grafanaConnectionRecord{
		GrafanaConnection: GrafanaConnection{ID: 1, Name: "test", BaseURL: "https://grafana.example.com", AuthType: "bearer"},
		Credentials:       grafanaCredentials{Token: "tok-123"},
	}

	// 不传 from/to，自动使用默认值
	req, fromVal, toVal, err := def.buildGrafanaRequest(conn, map[string]any{"host_ip": "10.0.0.8"})
	if err != nil {
		t.Fatalf("构造 Grafana 请求失败：%v", err)
	}
	if fromVal != "now-30m" || toVal != "now" {
		t.Fatalf("默认时间未生效：from=%q to=%q", fromVal, toVal)
	}
	if req.URL.String() != "https://grafana.example.com/api/ds/query" {
		t.Fatalf("请求地址不符：%s", req.URL.String())
	}
	bodyBytes, _ := io.ReadAll(req.Body)
	var payload struct {
		From    string           `json:"from"`
		To      string           `json:"to"`
		Queries []map[string]any `json:"queries"`
	}
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.From != "now-30m" || payload.To != "now" || len(payload.Queries) != 6 {
		t.Fatalf("payload 顶层不符：%#v", payload)
	}
	if payload.Queries[0]["expr"] != `up{ip="10.0.0.8"}` || payload.Queries[0]["instant"] != true || payload.Queries[0]["range"] != false {
		t.Fatalf("Prometheus 查询体不符：%#v", payload.Queries[0])
	}
	if payload.Queries[1]["queryType"] != "range" || payload.Queries[1]["maxLines"] != float64(20) {
		t.Fatalf("Loki 查询体不符：%#v", payload.Queries[1])
	}
	if payload.Queries[2]["queryType"] != "statsRange" || payload.Queries[2]["step"] != "5m" {
		t.Fatalf("VictoriaLogs 查询体不符：%#v", payload.Queries[2])
	}
	if payload.Queries[3]["queryType"] != "sql" || payload.Queries[3]["format"] != float64(1) || !strings.Contains(payload.Queries[3]["rawSql"].(string), "now-30m") {
		t.Fatalf("ClickHouse 查询体不符：%#v", payload.Queries[3])
	}
	if payload.Queries[4]["rawQuery"] != true || payload.Queries[4]["format"] != "table" {
		t.Fatalf("MySQL 查询体不符：%#v", payload.Queries[4])
	}
	if payload.Queries[5]["query"] != `host.ip:"10.0.0.8"` || payload.Queries[5]["timeField"] != "@timestamp" {
		t.Fatalf("OpenSearch 查询体不符：%#v", payload.Queries[5])
	}

	// 传入自定义 from/to 应覆盖默认值
	_, customFrom, customTo, err := def.buildGrafanaRequest(conn, map[string]any{
		"host_ip": "10.0.0.8",
		"from":    "2026-11-28T00:00:00Z",
		"to":      "2026-11-28T01:00:00Z",
	})
	if err != nil || customFrom != "2026-11-28T00:00:00Z" || customTo != "2026-11-28T01:00:00Z" {
		t.Fatalf("自定义时间未覆盖：%v from=%q to=%q", err, customFrom, customTo)
	}

	// 同一个参数值按各查询所在数据源分别转义，不能闭合引号改写查询。
	req, _, _, err = def.buildGrafanaRequest(conn, map[string]any{"host_ip": `x' OR 1=1 --"`})
	if err != nil {
		t.Fatalf("引号内的特殊字符应被转义而不是拒绝：%v", err)
	}
	bodyBytes, _ = io.ReadAll(req.Body)
	payload.Queries = nil
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		t.Fatal(err)
	}
	for i, want := range map[int]string{
		0: `up{ip="x' OR 1=1 --\""}`,
		3: `SELECT * FROM logs WHERE ip='x'' OR 1=1 --"' AND ts>='now-30m'`,
		4: `SELECT * FROM hosts WHERE ip='x'' OR 1=1 --"'`,
	} {
		got := payload.Queries[i]["expr"]
		if got == nil {
			got = payload.Queries[i]["rawSql"]
		}
		if got != want {
			t.Fatalf("查询 %d 转义不符：%v", i, got)
		}
	}

	// 客户端传入的 from 位于引号外：相对时间可用，带空格等字符时在本地拦截。
	unquoted := def
	unquoted.Grafana = &GrafanaConfig{ConnectionID: 1, DefaultFrom: "now-1h", DefaultTo: "now", Queries: []GrafanaQuery{
		{RefID: "B", DatasourceUID: "u3", DatasourceType: "victoriametrics-logs-datasource", Expr: `host:"{{host_ip}}" AND _time:[{{from}}, {{to}}]`},
	}}
	if _, _, _, err := unquoted.buildGrafanaRequest(conn, map[string]any{"host_ip": "a", "from": "now-2h"}); err != nil {
		t.Fatalf("引号外的相对时间应可用：%v", err)
	}
	if _, _, _, err := unquoted.buildGrafanaRequest(conn, map[string]any{"host_ip": "a", "from": "now-2h] OR error"}); err == nil || !strings.Contains(err.Error(), "引号外") {
		t.Fatalf("引号外的非法字符应在本地拦截：%v", err)
	}
}

func TestFormatGrafanaResponseAndOutputMapping(t *testing.T) {
	raw := []byte(`{
		"results": {
			"A": {
				"status": 200,
				"frames": [{
					"schema": {
						"name": "up",
						"refId": "A",
						"fields": [
							{"name": "Time", "type": "time"},
							{"name": "Value", "type": "number", "labels": {"instance": "10.0.0.8:9100"}}
						],
						"meta": {"notices": [{"severity": "info", "text": "sampled"}]}
					},
					"data": {
						"values": [
							[1700000000000, 1700000060000],
							[1, 0.5]
						]
					}
				}]
			},
			"B": {
				"status": 400,
				"error": "syntax error",
				"frames": []
			}
		}
	}`)
	queries := []GrafanaQuery{
		{RefID: "A", DatasourceType: "prometheus", IncludeSeries: true},
		{RefID: "B", DatasourceType: "grafana-clickhouse-datasource", DataType: "logs"},
	}
	// 默认不返回序列，只保留全量统计与突变点
	defaultOut, err := formatGrafanaResponse("now-1h", "now", []GrafanaQuery{{RefID: "A", DatasourceType: "prometheus"}}, 0, raw)
	if err != nil {
		t.Fatal(err)
	}
	if out := string(defaultOut); strings.Contains(out, `"series"`) || strings.Contains(out, `"sampledPoints"`) || !strings.Contains(out, `"stats"`) || !strings.Contains(out, `"changePoints"`) {
		t.Fatalf("未开启 includeSeries 时应只返回 stats/changePoints：%s", defaultOut)
	}
	formatted, err := formatGrafanaResponse("now-1h", "now", queries, 0, raw)
	if err != nil {
		t.Fatalf("整理 DataFrame 失败：%v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(formatted, &parsed); err != nil {
		t.Fatal(err)
	}
	results := parsed["results"].(map[string]any)
	aRes := results["A"].(map[string]any)
	if aRes["dataType"] != "metrics" {
		t.Fatalf("A 查询应自动标记为 metrics，实际：%#v", aRes["dataType"])
	}
	frames := aRes["frames"].([]any)
	frame0 := frames[0].(map[string]any)
	if frame0["totalPoints"] != float64(2) || frame0["sampledPoints"] != float64(2) {
		t.Fatalf("时序点数统计不符：%#v", frame0)
	}
	if _, hasRows := frame0["rows"]; hasRows {
		t.Fatalf("纯数值时序帧不应输出冗余 rows：%#v", frame0)
	}
	stats := frame0["stats"].(map[string]any)
	if stats["min"] != float64(0.5) || stats["max"] != float64(1) || stats["avg"] != float64(0.75) {
		t.Fatalf("全量统计量不符：%#v", stats)
	}
	if stats["maxTime"] != "2023-11-15T06:13:20+08:00" || stats["minTime"] != "2023-11-15T06:14:20+08:00" {
		t.Fatalf("极值时间戳应为东八区格式：%#v", stats)
	}
	series := frame0["series"].([]any)
	if len(series) != 2 {
		t.Fatalf("series 应包含 2 个配对点，实际 %d", len(series))
	}
	pt0 := series[0].([]any)
	if pt0[0] != "2023-11-15T06:13:20+08:00" || pt0[1] != float64(1) {
		t.Fatalf("首点配对格式不符：%#v", pt0)
	}
	cps := frame0["changePoints"].([]any)
	if len(cps) != 1 {
		t.Fatalf("应检测到 1 个突变点，实际 %#v", cps)
	}
	bRes := results["B"].(map[string]any)
	if bRes["dataType"] != "logs" {
		t.Fatalf("B 查询手动标注 logs 应保留，实际：%#v", bRes["dataType"])
	}
	if bRes["error"] != "syntax error" {
		t.Fatalf("B 查询错误未保留：%#v", bRes)
	}

	// 验证兼容现有 OutputFields 映射
	mapped, err := mapOutput([]OutputField{
		{Name: "values", Source: "response", Value: "/results/A/frames/0/series/*/1"},
		{Name: "avg", Source: "response", Value: "/results/A/frames/0/stats/avg"},
		{Name: "instance", Source: "response", Value: "/results/A/frames/0/labels/instance"},
		{Name: "type", Source: "response", Value: "/results/A/dataType"},
	}, formatted)
	if err != nil {
		t.Fatalf("输出字段映射失败：%v", err)
	}
	if string(mapped) != `{"avg":0.75,"instance":"10.0.0.8:9100","type":"metrics","values":[1,0.5]}` {
		t.Fatalf("输出映射结果不符：%s", string(mapped))
	}
}

func TestBuildGrafanaRequestEnumAndOptionalSegments(t *testing.T) {
	def := Definition{
		Kind: "grafana", Name: "l7_stats", Description: "七层日志分组统计", TimeoutSeconds: 15,
		Grafana: &GrafanaConfig{ConnectionID: 1, DefaultFrom: "now-1h", DefaultTo: "now", Queries: []GrafanaQuery{{
			RefID: "A", DatasourceUID: "vm", DatasourceType: "victoriametrics-logs-datasource", QueryMode: "stats",
			Expr: `host:="{{domain}}" [[status:={{status}}]] [[upstream_addr:="{{upstream}}"]] | stats by ({{group_by}}) count() as cnt | sort by (cnt) desc | limit {{limit}}`,
		}}},
		Parameters: []Parameter{
			{Name: "domain", In: "query", Type: "string", Required: true, NonEmpty: true},
			{Name: "status", In: "query", Type: "integer"},
			{Name: "upstream", In: "query", Type: "string"},
			{Name: "group_by", In: "query", Type: "string", Required: true, Enum: []string{"upstream_addr", "status", "request_uri"}},
			{Name: "limit", In: "query", Type: "integer", Enum: []string{"20", "50", "100"}},
		},
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("合法的枚举与可选片段配置应通过：%v", err)
	}
	schema := def.InputSchema()["properties"].(map[string]any)
	if got := schema["group_by"].(map[string]any)["enum"]; !reflect.DeepEqual(got, []any{"upstream_addr", "status", "request_uri"}) {
		t.Fatalf("输入结构应列出字符串可选值：%#v", got)
	}
	if got := schema["limit"].(map[string]any)["enum"]; !reflect.DeepEqual(got, []any{float64(20), float64(50), float64(100)}) {
		t.Fatalf("输入结构应列出数值可选值：%#v", got)
	}
	conn := grafanaConnectionRecord{GrafanaConnection: GrafanaConnection{ID: 1, BaseURL: "https://grafana.example.com", AuthType: "bearer"}, Credentials: grafanaCredentials{Token: "t"}}
	exprOf := func(args map[string]any) (string, error) {
		req, _, _, err := def.buildGrafanaRequest(conn, args)
		if err != nil {
			return "", err
		}
		var payload struct {
			Queries []map[string]any `json:"queries"`
		}
		body, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(body, &payload)
		return payload.Queries[0]["expr"].(string), nil
	}
	got, err := exprOf(map[string]any{"domain": "www.baidu.com", "status": float64(404), "group_by": "upstream_addr", "limit": float64(20)})
	if err != nil || got != `host:="www.baidu.com" status:=404  | stats by (upstream_addr) count() as cnt | sort by (cnt) desc | limit 20` {
		t.Fatalf("填写 status 时应保留该片段、删除未填的 upstream 片段：%v %q", err, got)
	}
	got, err = exprOf(map[string]any{"domain": "www.baidu.com", "group_by": "status", "upstream": ""})
	if err != nil || got != `host:="www.baidu.com"   | stats by (status) count() as cnt | sort by (cnt) desc | limit ` {
		t.Fatalf("未填写的可选片段应整段删除：%v %q", err, got)
	}
	if _, err := exprOf(map[string]any{"domain": "a", "group_by": "foo"}); err == nil || !strings.Contains(err.Error(), "须为以下之一") {
		t.Fatalf("列表外的枚举值应在本地拦截：%v", err)
	}
	if _, err := exprOf(map[string]any{"domain": "a", "group_by": "status", "limit": float64(1000)}); err == nil || !strings.Contains(err.Error(), "须为以下之一") {
		t.Fatalf("列表外的数值应在本地拦截：%v", err)
	}

	for _, p := range []Parameter{
		{Name: "x", Type: "boolean", Enum: []string{"true"}},
		{Name: "x", Type: "string", Fixed: true, Value: "a", Enum: []string{"a"}},
		{Name: "x", Type: "integer", Enum: []string{"1.5"}},
		{Name: "x", Type: "string", Enum: []string{"a", "a"}},
	} {
		if err := p.validateEnum(); err == nil {
			t.Fatalf("应拒绝非法的可选值配置：%#v", p)
		}
	}
}

func TestBuildGrafanaRequestESAggregation(t *testing.T) {
	def := Definition{
		Kind: "grafana", Name: "es_l7", Description: "ES 七层日志分组统计", TimeoutSeconds: 15,
		Grafana: &GrafanaConfig{ConnectionID: 1, DefaultFrom: "now-1h", DefaultTo: "now", Queries: []GrafanaQuery{{
			RefID: "A", DatasourceUID: "es", DatasourceType: "elasticsearch", QueryMode: "count", DataType: "metrics",
			Expr: `domain:"{{domain}}" AND status:>=500`, GroupBy: "{{group_by}}, upstream_status", GroupSize: 10, Interval: "1m",
		}}},
		Parameters: []Parameter{
			{Name: "domain", Type: "string", Required: true},
			{Name: "group_by", Type: "string", Enum: []string{"upstream_addr", "request_uri"}},
		},
	}
	def.normalize()
	if err := def.Validate(); err != nil {
		t.Fatalf("合法的 ES 聚合配置应通过（分组字段中的占位符计为已使用）：%v", err)
	}
	conn := grafanaConnectionRecord{GrafanaConnection: GrafanaConnection{ID: 1, BaseURL: "https://grafana.example.com", AuthType: "bearer"}, Credentials: grafanaCredentials{Token: "t"}}
	queryOf := func(args map[string]any) map[string]any {
		req, _, _, err := def.buildGrafanaRequest(conn, args)
		if err != nil {
			t.Fatalf("构造请求失败：%v", err)
		}
		var payload struct {
			Queries []map[string]any `json:"queries"`
		}
		body, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(body, &payload)
		return payload.Queries[0]
	}
	q := queryOf(map[string]any{"domain": "www.baidu.com", "group_by": "upstream_addr"})
	want := map[string]any{
		"query":     `domain:"www.baidu.com" AND status:>=500`,
		"metrics":   []any{map[string]any{"id": "1", "type": "count"}},
		"timeField": "@timestamp",
		"bucketAggs": []any{
			map[string]any{"id": "2", "type": "terms", "field": "upstream_addr", "settings": map[string]any{"size": "10", "order": "desc", "orderBy": "_count", "min_doc_count": "1"}},
			map[string]any{"id": "3", "type": "terms", "field": "upstream_status", "settings": map[string]any{"size": "10", "order": "desc", "orderBy": "_count", "min_doc_count": "1"}},
			map[string]any{"id": "4", "type": "date_histogram", "field": "@timestamp", "settings": map[string]any{"interval": "1m", "min_doc_count": "0"}},
		},
	}
	for k, v := range want {
		if !reflect.DeepEqual(q[k], v) {
			t.Fatalf("ES 聚合查询体字段 %s 不符：%#v", k, q[k])
		}
	}
	// 选填的分组参数未填时跳过该字段
	if aggs := queryOf(map[string]any{"domain": "a"})["bucketAggs"].([]any); len(aggs) != 2 {
		t.Fatalf("未填写的分组参数应被跳过：%#v", aggs)
	}

	bad := def
	bad.Grafana = &GrafanaConfig{ConnectionID: 1, DefaultFrom: "now-1h", DefaultTo: "now", Queries: []GrafanaQuery{{
		RefID: "A", DatasourceUID: "es", DatasourceType: "elasticsearch", QueryMode: "count", Expr: `x:"{{domain}}"`, GroupBy: "a b",
	}}}
	bad.Parameters = def.Parameters[:1]
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "分组字段无效") {
		t.Fatalf("非法分组字段应被拒绝：%v", err)
	}
}

func TestMCPDescriptionIncludesQueryNotes(t *testing.T) {
	d := Definition{Kind: "grafana", Description: "主机 CPU 使用率", Grafana: &GrafanaConfig{Queries: []GrafanaQuery{
		{RefID: "A", Description: "按 mode 拆分的 CPU 使用率（%）"},
		{RefID: "B"},
		{RefID: "C", Description: "CPU 核数"},
	}}}
	want := "主机 CPU 使用率\n\n每次调用会执行全部查询，结果按查询标识分组：A：按 mode 拆分的 CPU 使用率（%）；C：CPU 核数"
	if got := d.mcpDescription(); got != want {
		t.Fatalf("MCP 工具描述不符：\n%s", got)
	}
	plain := Definition{Kind: "http", Description: "查询订单", Approval: &ApprovalRule{Approver: "self"}}
	if got := plain.mcpDescription(); !strings.HasPrefix(got, "查询订单\n\n调用需审批") {
		t.Fatalf("开启审批的 HTTP 接口应附加审批说明：%s", got)
	}
}

func TestFormatGrafanaResponseTruncation(t *testing.T) {
	logFrame := func(n int, line string) map[string]any {
		times, lines := make([]any, n), make([]any, n)
		for i := range n {
			times[i], lines[i] = 1700000000000+i, line
		}
		return map[string]any{
			"schema": map[string]any{"fields": []map[string]any{{"name": "Time", "type": "time"}, {"name": "Line", "type": "string"}}},
			"data":   map[string]any{"values": []any{times, lines}},
		}
	}
	type entry struct {
		Truncated bool   `json:"truncated"`
		Hint      string `json:"hint"`
		Frames    []struct {
			RowCount int              `json:"rowCount"`
			Rows     []map[string]any `json:"rows"`
		} `json:"frames"`
	}
	run := func(maxKiB int, queries []GrafanaQuery, frames map[string]map[string]any) (map[string]entry, int) {
		t.Helper()
		results := map[string]any{}
		for ref, f := range frames {
			results[ref] = map[string]any{"status": 200, "frames": []any{f}}
		}
		raw, _ := json.Marshal(map[string]any{"results": results})
		out, err := formatGrafanaResponse("now-1h", "now", queries, maxKiB, raw)
		if err != nil {
			t.Fatalf("格式化失败：%v", err)
		}
		var parsed struct {
			Results map[string]entry `json:"results"`
		}
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatal(err)
		}
		return parsed.Results, len(out)
	}

	// 条数：A、D(ClickHouse logs)、E(MySQL 默认 100) 达到各自上限被标记，B、F 未达到；ES 聚合与指标查询不参与条数判断。
	res, _ := run(0, []GrafanaQuery{
		{RefID: "A", DatasourceType: "loki", MaxLines: 3},
		{RefID: "B", DatasourceType: "loki", MaxLines: 5},
		{RefID: "C", DatasourceType: "elasticsearch", QueryMode: "count"},
		{RefID: "D", DatasourceType: "grafana-clickhouse-datasource", DataType: "logs", MaxLines: 4},
		{RefID: "E", DatasourceType: "mysql", DataType: "logs"},
		{RefID: "F", DatasourceType: "mysql", DataType: "logs", MaxLines: 10},
	}, map[string]map[string]any{
		"A": logFrame(3, "x"),
		"B": logFrame(3, "x"),
		"C": logFrame(100, "x"),
		"D": logFrame(4, "x"),
		"E": logFrame(100, "x"),
		"F": logFrame(4, "x"),
	})
	for _, ref := range []string{"A", "D", "E"} {
		if !res[ref].Truncated || res[ref].Hint != "结果条数已达上限"+grafanaTruncateAdvice {
			t.Fatalf("%s 应提示条数截断：%#v", ref, res[ref])
		}
	}
	for _, ref := range []string{"B", "C", "F"} {
		if res[ref].Truncated {
			t.Fatalf("%s 不应被标记截断：%#v", ref, res[ref])
		}
	}

	// 大小：超过 1 KiB 时按比例裁掉末尾的行，rowCount 与实际行数一致。
	long := strings.Repeat("y", 100)
	res, size := run(1, []GrafanaQuery{
		{RefID: "A", DatasourceType: "loki", MaxLines: 20},
		{RefID: "B", DatasourceType: "victoriametrics-logs-datasource", MaxLines: 50},
	}, map[string]map[string]any{"A": logFrame(20, long), "B": logFrame(20, long)})
	rowBytes := 0
	for _, e := range res {
		b, _ := json.Marshal(e.Frames[0].Rows)
		rowBytes += len(b)
	}
	if rowBytes > 1024 || size < rowBytes {
		t.Fatalf("行数据应不超过 1 KiB，实际 %d 字节", rowBytes)
	}
	for ref, want := range map[string]string{"A": "结果条数和大小均已达上限", "B": "结果大小已达上限"} {
		e := res[ref]
		f := e.Frames[0]
		if !e.Truncated || e.Hint != want+grafanaTruncateAdvice || f.RowCount != len(f.Rows) || len(f.Rows) >= 20 {
			t.Fatalf("%s 大小截断结果不符：%#v", ref, e)
		}
		if len(f.Rows) == 0 || f.Rows[0]["Time"] != "2023-11-15T06:13:20+08:00" {
			t.Fatalf("%s 应保留开头的行：%#v", ref, f.Rows)
		}
	}

	// 时序帧不计入大小上限：只有指标时即使超过上限也原样返回，不报错、不标记。
	points := make([]any, 500)
	values := make([]any, 500)
	for i := range points {
		points[i], values[i] = 1700000000000+i*60000, float64(i%7)
	}
	metric := map[string]any{
		"schema": map[string]any{"fields": []map[string]any{{"name": "Time", "type": "time"}, {"name": "Value", "type": "number"}}},
		"data":   map[string]any{"values": []any{points, values}},
	}
	res, size = run(1, []GrafanaQuery{{RefID: "M", DatasourceType: "prometheus", DataType: "metrics", IncludeSeries: true}},
		map[string]map[string]any{"M": metric})
	if size <= 1024 || res["M"].Truncated {
		t.Fatalf("指标结果应原样返回：%d 字节 %#v", size, res["M"])
	}
}

func TestGrafanaHints(t *testing.T) {
	got := grafanaHints([]byte(`{"results":{"B":{"hint":"结果大小已达上限"},"A":{"hint":"结果条数已达上限"},"C":{}}}`))
	if got != "查询 A：结果条数已达上限\n查询 B：结果大小已达上限" {
		t.Fatalf("截断提示汇总不符：%q", got)
	}
	if grafanaHints([]byte(`{"results":{"A":{}}}`)) != "" {
		t.Fatal("没有截断时不应返回提示")
	}
}

func TestGrafanaSQLLogsMaxLinesValidationAndRender(t *testing.T) {
	def := Definition{
		Kind:           "grafana",
		Name:           "sql_logs_query",
		Description:    "多 SQL 日志查询条数上限",
		TimeoutSeconds: 15,
		Grafana: &GrafanaConfig{
			ConnectionID: 1,
			DefaultFrom:  "now-1h",
			DefaultTo:    "now",
			Queries: []GrafanaQuery{
				{RefID: "A", DatasourceUID: "u1", DatasourceType: "grafana-clickhouse-datasource", DataType: "logs", MaxLines: 25, Expr: `SELECT * FROM logs WHERE ip='{{host_ip}}' LIMIT {{maxLines}}`},
				{RefID: "B", DatasourceUID: "u2", DatasourceType: "mysql", DataType: "logs", Expr: `SELECT * FROM events WHERE ip='{{host_ip}}' [[LIMIT {{maxLines}}]]`},
				{RefID: "C", DatasourceUID: "u3", DatasourceType: "mssql", DataType: "logs", MaxLines: 15, Expr: `SELECT TOP {{maxLines}} * FROM audit WHERE ip='{{host_ip}}'`},
				{RefID: "D", DatasourceUID: "u4", DatasourceType: "oracle", DataType: "logs", MaxLines: 10, Expr: `SELECT * FROM logs WHERE ip='{{host_ip}}' FETCH FIRST {{maxLines}} ROWS ONLY`},
				{RefID: "E", DatasourceUID: "u5", DatasourceType: "victoriametrics-logs-datasource", DataType: "logs", MaxLines: 40, Expr: `host:"{{host_ip}}" | limit {{maxLines}}`},
				{RefID: "F", DatasourceUID: "u6", DatasourceType: "grafana-clickhouse-datasource", DataType: "logs", MaxLines: 30, Expr: "SELECT * FROM logs WHERE ip='{{host_ip}}'\nORDER BY ts DESC -- 最新在前\n;"},
				{RefID: "G", DatasourceUID: "u7", DatasourceType: "grafana-postgresql-datasource", DataType: "logs", Expr: `SELECT * FROM logs WHERE ip='{{host_ip}}' /* LIMIT {{maxLines}} */`},
				{RefID: "H", DatasourceUID: "u8", DatasourceType: "mysql", Expr: `SELECT count(*) FROM logs WHERE ip='{{host_ip}}'`},
			},
		},
		Parameters: []Parameter{
			{Name: "host_ip", In: "query", Type: "string", Required: true, NonEmpty: true},
		},
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("合法 SQL 日志查询应通过校验：%v", err)
	}
	schema := def.InputSchema()
	props := schema["properties"].(map[string]any)
	if _, exists := props["maxLines"]; exists {
		t.Fatalf("maxLines 不应暴露给 MCP 客户端：%#v", props)
	}

	conn := grafanaConnectionRecord{
		GrafanaConnection: GrafanaConnection{ID: 1, Name: "test", BaseURL: "https://grafana.example.com", AuthType: "bearer"},
		Credentials:       grafanaCredentials{Token: "tok-123"},
	}
	req, _, _, err := def.buildGrafanaRequest(conn, map[string]any{"host_ip": "10.0.0.8"})
	if err != nil {
		t.Fatalf("构造 SQL 日志请求失败：%v", err)
	}
	bodyBytes, _ := io.ReadAll(req.Body)
	var payload struct {
		Queries []map[string]any `json:"queries"`
	}
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		t.Fatal(err)
	}
	wantStmts := map[int]string{
		0: `SELECT * FROM logs WHERE ip='10.0.0.8' LIMIT 25`,
		1: `SELECT * FROM events WHERE ip='10.0.0.8' LIMIT 100`,
		2: `SELECT TOP 15 * FROM audit WHERE ip='10.0.0.8'`,
		3: `SELECT * FROM logs WHERE ip='10.0.0.8' FETCH FIRST 10 ROWS ONLY`,
		4: `host:"10.0.0.8" | limit 40`,
		5: "SELECT * FROM logs WHERE ip='10.0.0.8'\nORDER BY ts DESC -- 最新在前\nLIMIT 30",
		6: "SELECT * FROM logs WHERE ip='10.0.0.8' /* LIMIT 100 */\nLIMIT 100",
		7: `SELECT count(*) FROM logs WHERE ip='10.0.0.8'`,
	}
	for i, want := range wantStmts {
		got := payload.Queries[i]["rawSql"]
		if got == nil {
			got = payload.Queries[i]["expr"]
		}
		if got != want {
			t.Fatalf("查询 %d 渲染不符：got=%v want=%q", i, got, want)
		}
	}
}

func TestGrafanaTruncateLongRowPreservesFloor(t *testing.T) {
	hugeStack := "NullPointerException at top\n" + strings.Repeat("at com.example.Frame(Main.java:10)\n", 150) + "Caused by: RootCause"
	raw, _ := json.Marshal(map[string]any{
		"results": map[string]any{
			"A": map[string]any{
				"status": 200,
				"frames": []map[string]any{{
					"schema": map[string]any{
						"name":   "A",
						"fields": []map[string]any{{"name": "Time", "type": "time"}, {"name": "_msg", "type": "string"}},
					},
					"data": map[string]any{
						"values": []any{
							[]any{1700000000000, 1700000001000},
							[]any{hugeStack, "second row"},
						},
					},
				}},
			},
		},
	})
	// 限制 1 KiB：旧逻辑会直接裁成 rows=[]；新逻辑至少保底保留 1 行且截断保留头尾。
	out, err := formatGrafanaResponse("now-1h", "now", []GrafanaQuery{{RefID: "A", DatasourceType: "loki", DataType: "logs"}}, 1, raw)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Results map[string]struct {
			Truncated bool   `json:"truncated"`
			Hint      string `json:"hint"`
			Frames    []struct {
				RowCount int              `json:"rowCount"`
				Rows     []map[string]any `json:"rows"`
			} `json:"frames"`
		} `json:"results"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	entry := parsed.Results["A"]
	if !entry.Truncated || !strings.Contains(entry.Hint, "结果大小已达上限") {
		t.Fatalf("应标记大小截断提示：%#v", entry)
	}
	if len(entry.Frames) != 1 || entry.Frames[0].RowCount != 1 || len(entry.Frames[0].Rows) != 1 {
		t.Fatalf("超长单行不应被裁成 0 行：%#v", entry.Frames)
	}
	msg, _ := entry.Frames[0].Rows[0]["_msg"].(string)
	if !strings.Contains(msg, "NullPointerException at top") || !strings.Contains(msg, "Caused by: RootCause") || !strings.Contains(msg, "...[已省略") {
		t.Fatalf("超长文本应保留头尾并注明省略字符数：%q", msg)
	}
}

func TestGrafanaOutputFieldsTrimmedAfterProcessing(t *testing.T) {
	// 20 行日志每行带 200 字节噪声字段（合计超 4 KiB），但配置 MaxResultKiB=1 与 keep_fields+dedupe 后不足 1 KiB：
	// 应保留全部 20 条进 dedupe（totalRows=20），不能在预处理前就被裁掉。
	const rowCount = 20
	times := make([]any, rowCount)
	msgs := make([]any, rowCount)
	noises := make([]any, rowCount)
	for i := range rowCount {
		times[i] = 1700000000000 + i*1000
		msgs[i] = fmt.Sprintf("order-%d timeout calling 10.0.0.%d", i+1, (i%2)+1)
		noises[i] = strings.Repeat("n", 220)
	}
	raw, _ := json.Marshal(map[string]any{
		"results": map[string]any{
			"A": map[string]any{
				"status": 200,
				"frames": []map[string]any{{
					"schema": map[string]any{
						"name":   "A",
						"fields": []map[string]any{{"name": "Time", "type": "time"}, {"name": "_msg", "type": "string"}, {"name": "noise", "type": "string"}},
					},
					"data": map[string]any{"values": []any{times, msgs, noises}},
				}},
			},
		},
	})
	formatted, err := formatGrafanaResponse("now-1h", "now", []GrafanaQuery{{RefID: "A", DatasourceType: "loki", DataType: "logs", MaxLines: 100}}, -1, raw)
	if err != nil {
		t.Fatal(err)
	}
	mapped, err := mapOutput([]OutputField{{
		Name:   "patterns",
		Source: "response",
		Value:  "/results/A/frames/0/rows",
		Processors: []LogProcessor{
			{Type: "keep_fields", Fields: []string{"Time", "_msg"}},
			{Type: "dedupe", Masks: []string{`(?P<order>order-\d+)`}},
		},
	}}, formatted)
	if err != nil {
		t.Fatal(err)
	}
	if _, trimmed, err := trimMappedOutput(mapped, 1<<10); err != nil || trimmed {
		t.Fatalf("精简去重后已低于 1 KiB，不应再被截断：trimmed=%v err=%v", trimmed, err)
	}
	if !strings.Contains(string(mapped), `"totalRows":20`) || !strings.Contains(string(mapped), `<order> timeout calling <IP>`) {
		t.Fatalf("应统计完整 20 条并保留自定义占位符：%s", mapped)
	}

	// 若映射后本身仍超过体积预算，trimMappedOutput 应按预算裁末尾并保留开头项。
	bigMapped, err := mapOutput([]OutputField{{
		Name:   "rows",
		Source: "response",
		Value:  "/results/A/frames/0/rows",
	}}, formatted)
	if err != nil {
		t.Fatal(err)
	}
	trimmedOut, wasTrimmed, err := trimMappedOutput(bigMapped, 1<<10)
	if err != nil || !wasTrimmed || len(trimmedOut) > 1024 {
		t.Fatalf("映射结果仍超 1 KiB 时应裁剪到预算内：trimmed=%v len=%d err=%v", wasTrimmed, len(trimmedOut), err)
	}
}
