package platform

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDedupeMaskerPlaceholders(t *testing.T) {
	m, err := compileDedupeMasker(nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"2026-11-29T07:02:01.123+08:00 user 1023 login failed from 10.0.3.7:8080": "<DATETIME> user <NUM> login failed from <IP>:<NUM>",
		"trace=9f2c4e1a0b7d req 2edfed59-3e98-4073-bbb2-28d321ca71a7 done":        "trace=<HEX> req <UUID> done",
		"feedback deadbeef cache 0x1F at 2026/11/29 07:02:01":                     "feedback deadbeef cache <HEX> at <DATETIME>",
		"took 12.5ms on 12345678 items":                                           "took <NUM>ms on <NUM> items",
	}
	for in, want := range cases {
		got, _, _ := m.mask(in)
		if got != want {
			t.Errorf("遮蔽结果不符\n输入：%s\n期望：%s\n实际：%s", in, want, got)
		}
	}
}

func TestDedupeRowsGroupsAndTopValues(t *testing.T) {
	rows := []map[string]any{
		{"_time": "2026-11-29T07:02:00+08:00", "_msg": "user 1023 login failed from 10.0.3.7", "trace_id": "t1"},
		{"_time": "2026-11-29T07:01:00+08:00", "_msg": "user 88 login failed from 10.0.3.7", "trace_id": "t2"},
		{"_time": "2026-11-29T07:03:00+08:00", "_msg": "user 1023 login failed from 10.0.9.1", "trace_id": "t3"},
		{"_time": "2026-11-29T07:00:00+08:00", "_msg": "timeout calling order-svc after 3000ms"},
		{"_time": "2026-11-29T07:04:00+08:00", "level": "error"},
	}
	got := applyLogProcessorsToRows(rows, []LogProcessor{{Type: "dedupe", TopValues: 1}})
	if len(got) != 3 {
		t.Fatalf("应得到 3 个模板：%#v", got)
	}
	first := got[0]
	if first["pattern"] != "user <NUM> login failed from <IP>" || first["count"] != 3 || first["totalRows"] != 5 {
		t.Fatalf("首个模板不符：%#v", first)
	}
	if first["firstSeen"] != "2026-11-29T07:01:00+08:00" || first["lastSeen"] != "2026-11-29T07:03:00+08:00" {
		t.Fatalf("首末时间不符：%v %v", first["firstSeen"], first["lastSeen"])
	}
	samples := first["samples"].([]map[string]any)
	if len(samples) != 1 || samples[0]["trace_id"] != "t1" {
		t.Fatalf("样例应保留第一条原始行：%#v", samples)
	}
	vars := first["values"].([]map[string]any)
	if len(vars) != 2 || vars[1]["name"] != "<IP>" || vars[1]["distinct"] != 2 {
		t.Fatalf("变量统计不符：%#v", vars)
	}
	top := vars[1]["top"].([]map[string]any)
	if len(top) != 1 || top[0]["value"] != "10.0.3.7" || top[0]["count"] != 2 {
		t.Fatalf("IP Top 值不符：%#v", top)
	}
	if !strings.HasPrefix(got[2]["pattern"].(string), "(未找到日志正文字段") || got[2]["count"] != 1 {
		t.Fatalf("缺少去重字段的行应单独计数：%#v", got)
	}
}

func TestDedupeRowsMaxPatternsAndUserMasks(t *testing.T) {
	rows := []map[string]any{
		{"msg": "user alice login failed"},
		{"msg": "user bob login failed"},
		{"msg": "disk full"},
		{"msg": "cache miss"},
	}
	got := applyLogProcessorsToRows(rows, []LogProcessor{{Type: "dedupe", SourceKey: "msg", Masks: []string{`user \w+`}, MaxPatterns: 2}})
	if len(got) != 3 || got[0]["pattern"] != "<VAR> login failed" || got[0]["count"] != 2 {
		t.Fatalf("自定义遮蔽应合并用户名：%#v", got)
	}
	if got[2]["pattern"] != "(其余 1 种模板，已省略)" || got[2]["count"] != 1 {
		t.Fatalf("超出上限的模板应汇总为一行：%#v", got[2])
	}
}

func TestDedupeValidation(t *testing.T) {
	bad := [][]LogProcessor{
		{{Type: "dedupe", TopValues: 21}},
		{{Type: "dedupe", Samples: 6}},
		{{Type: "dedupe", MaxPatterns: 501}},
		{{Type: "dedupe", Masks: []string{"("}}},
		{{Type: "dedupe", Masks: []string{"a*"}}},
	}
	for _, list := range bad {
		if err := validateLogProcessors("测试", normalizeLogProcessors(list)); err == nil {
			t.Fatalf("应拒绝非法去重配置：%#v", list)
		}
	}
	if err := validateLogProcessors("测试", normalizeLogProcessors([]LogProcessor{{Type: "dedupe", Masks: []string{" ", `order-\d+`}}})); err != nil {
		t.Fatalf("合法去重配置应通过：%v", err)
	}
}

func TestMapOutputDedupeOnResponseArray(t *testing.T) {
	body := `{"results":{"A":{"frames":[{"rows":[
		{"Time":"2026-11-29T07:00:00+08:00","Line":"GET /api/1 502 upstream 10.0.3.7"},
		{"Time":"2026-11-29T07:00:01+08:00","Line":"GET /api/2 502 upstream 10.0.3.7"},
		{"Time":"2026-11-29T07:00:02+08:00","Line":"GET /api/3 504 upstream 10.0.3.8"}
	]}]}}}`
	out, err := mapOutput([]OutputField{{
		Name:       "patterns",
		Source:     "response",
		Value:      "/results/A/frames/0/rows",
		Processors: []LogProcessor{{Type: "dedupe"}},
	}}, []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "upstream <IP>") {
		t.Fatalf("占位符应保持 <IP> 原样，不能被转义成 \\u003c：%s", out)
	}
	var mapped struct {
		Patterns []struct {
			Pattern   string `json:"pattern"`
			Count     int    `json:"count"`
			TotalRows int    `json:"totalRows"`
			Values    []struct {
				Name string `json:"name"`
				Top  []struct {
					Value string `json:"value"`
					Count int    `json:"count"`
				} `json:"top"`
			} `json:"values"`
		} `json:"patterns"`
	}
	if err := json.Unmarshal(out, &mapped); err != nil {
		t.Fatal(err)
	}
	if len(mapped.Patterns) != 1 || mapped.Patterns[0].Count != 3 || mapped.Patterns[0].TotalRows != 3 ||
		!strings.Contains(mapped.Patterns[0].Pattern, "upstream <IP>") {
		t.Fatalf("多行响应去重结果不符：%s", out)
	}
	last := mapped.Patterns[0].Values[len(mapped.Patterns[0].Values)-1]
	if last.Name != "<IP>" || last.Top[0].Value != "10.0.3.7" || last.Top[0].Count != 2 {
		t.Fatalf("上游 IP 分布不符：%s", out)
	}
}

func TestDedupePodNamedMasksTailErrorsAndSampleTruncate(t *testing.T) {
	// 1. K8s Pod 随机后缀遮蔽（纯字母假 Pod 不误伤） + 多个带相同组名的自定义遮蔽规则
	m, err := compileDedupeMasker([]string{`(?P<order>order-\d+)`, `(?P<order>ord-[a-z]+)`})
	if err != nil {
		t.Fatalf("同名自定义捕获组不应引起合并正则冲突：%v", err)
	}
	got, names, _ := m.mask("pod order-svc-7d9f8c6b5-xkqpr failed on order-42 and my-svc-abcdefgh-abcde")
	want := "pod <POD> failed on <order> and my-svc-abcdefgh-abcde"
	if got != want {
		t.Fatalf("Pod 与命名遮蔽不符：got=%q want=%q", got, want)
	}
	if len(names) != 2 || names[0] != "<POD>" || names[1] != "<order>" {
		t.Fatalf("变量名统计应使用自定义命名：%#v", names)
	}

	// 2. 超过 maxPatterns 时保底保留尾部 ERROR/panic 模板，且 samples 超长字段被截断
	longDetail := "start-marker " + strings.Repeat("x", 3000) + " end-marker"
	rows := []map[string]any{
		{"_msg": "info ping"}, {"_msg": "info ping"}, {"_msg": "info ping"},
		{"_msg": "info healthz"}, {"_msg": "info healthz"}, {"_msg": "info healthz"},
		{"_msg": "info metrics"}, {"_msg": "info metrics"}, {"_msg": "info metrics"},
		{"_msg": "info sync"}, {"_msg": "info sync"}, {"_msg": "info sync"},
		{"_msg": "info cleanup"}, {"_msg": "info cleanup"}, {"_msg": "info cleanup"},
		{"_msg": "fatal panic oom on order-svc-7d9f8c6b5-xkqpr", "detail": longDetail},
	}
	res := applyLogProcessorsToRows(rows, []LogProcessor{{Type: "dedupe", MaxPatterns: 5}})
	var patterns []string
	var errSample map[string]any
	for _, item := range res {
		p := item["pattern"].(string)
		patterns = append(patterns, p)
		if strings.Contains(p, "fatal panic") {
			errSample = item["samples"].([]map[string]any)[0]
		}
	}
	joined := strings.Join(patterns, "\n")
	if !strings.Contains(joined, "fatal panic oom on <POD>") || !strings.Contains(joined, "其余 1 种模板，已省略") {
		t.Fatalf("罕见 ERROR 模板应保底保留：%s", joined)
	}
	detail, _ := errSample["detail"].(string)
	if !strings.Contains(detail, "start-marker") || !strings.Contains(detail, "end-marker") || !strings.Contains(detail, "...[已省略") {
		t.Fatalf("sample 超长字段应被截断保留头尾：%q", detail)
	}
}
