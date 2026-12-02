package platform

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	defaultDedupeTopValues   = 5
	defaultDedupeSamples     = 1
	defaultDedupeMaxPatterns = 50
)

var autoDedupeTimeKeys = []string{"_time", "Time", "time", "timestamp", "@timestamp", "ts"}

// 内置遮蔽规则按优先级排列：同一位置先匹配到的规则生效。
var builtinDedupeMasks = []struct{ name, pattern string }{
	{"DATETIME", `\d{4}[-/]\d{2}[-/]\d{2}[T ]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?(?:Z|[+-]\d{2}:?\d{2})?`},
	{"UUID", `[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`},
	{"POD", `\b[a-z0-9]+(?:-[a-z0-9]+)*-[0-9a-f]{8,10}-[a-z0-9]{5}\b`},
	{"DATE", `\d{4}[-/]\d{2}[-/]\d{2}`},
	{"TIME", `\d{2}:\d{2}:\d{2}(?:[.,]\d+)?`},
	{"IP", `\d{1,3}(?:\.\d{1,3}){3}`},
	{"HEX", `\b(?:0[xX][0-9a-fA-F]+|[0-9a-fA-F]{8,})\b`},
	{"NUM", `\d+(?:\.\d+)?`},
}

var (
	namedMaskGroupPrefix = regexp.MustCompile(`\(\?P<([A-Za-z][A-Za-z0-9_]{0,31})>`)
	allNamedMaskGroups   = regexp.MustCompile(`\(\?P<[A-Za-z_][A-Za-z0-9_]*>`)
	dedupeErrorPattern   = regexp.MustCompile(`(?i)\b(?:fatal|panic|error|err|exception|traceback|oom|killed|timeout|refused)\b`)
)

func extractMaskPlaceholder(pattern string) (string, string) {
	placeholder := "VAR"
	if m := namedMaskGroupPrefix.FindStringSubmatch(pattern); m != nil {
		placeholder = m[1]
	}
	return placeholder, allNamedMaskGroups.ReplaceAllString(pattern, "(?:")
}

// 时间类占位符每条都不同，统计 Top N 没有意义（首末时间已单独给出）。
var dedupeSkipValues = map[string]bool{"DATETIME": true, "DATE": true, "TIME": true}

type dedupeMasker struct {
	re     *regexp.Regexp
	groups []int    // 外层分组在子匹配中的序号
	names  []string // 与 groups 对应的占位符名
}

func compileDedupeMasker(userMasks []string) (*dedupeMasker, error) {
	parts := make([]string, 0, len(userMasks)+len(builtinDedupeMasks))
	names := make([]string, 0, cap(parts))
	for i, m := range userMasks {
		placeholder, sanitized := extractMaskPlaceholder(m)
		parts = append(parts, fmt.Sprintf("(?P<zzmask%d>(?:%s))", i, sanitized))
		names = append(names, placeholder)
	}
	for i, m := range builtinDedupeMasks {
		parts = append(parts, fmt.Sprintf("(?P<zzbuiltin%d>%s)", i, m.pattern))
		names = append(names, m.name)
	}
	re, err := regexp.Compile(strings.Join(parts, "|"))
	if err != nil {
		return nil, err
	}
	masker := &dedupeMasker{re: re, names: names}
	for i := range userMasks {
		masker.groups = append(masker.groups, re.SubexpIndex(fmt.Sprintf("zzmask%d", i)))
	}
	for i := range builtinDedupeMasks {
		masker.groups = append(masker.groups, re.SubexpIndex(fmt.Sprintf("zzbuiltin%d", i)))
	}
	return masker, nil
}

func validateDedupeMasks(masks []string) error {
	if len(masks) > 10 {
		return fmt.Errorf("自定义遮蔽规则最多 10 条")
	}
	for _, m := range masks {
		if len(m) > 512 {
			return fmt.Errorf("自定义遮蔽规则不能超过 512 字节")
		}
		re, err := regexp.Compile(m)
		if err != nil {
			return fmt.Errorf("自定义遮蔽规则语法无效：%v", err)
		}
		if re.MatchString("") {
			return fmt.Errorf("自定义遮蔽规则不能匹配空字符串：%s", m)
		}
	}
	return nil
}

// mask 把变量替换为 <IP>、<NUM> 等占位符，同时按出现顺序返回变量名与原始值。
func (m *dedupeMasker) mask(text string) (string, []string, []string) {
	var b strings.Builder
	var varNames, varValues []string
	seen := map[string]int{}
	last := 0
	for _, loc := range m.re.FindAllStringSubmatchIndex(text, -1) {
		name := ""
		for i, g := range m.groups {
			if loc[2*g] >= 0 {
				name = m.names[i]
				break
			}
		}
		value := text[loc[0]:loc[1]]
		if name == "POD" {
			parts := strings.Split(value, "-")
			if len(parts) < 3 || !strings.ContainsAny(parts[len(parts)-2], "0123456789") {
				continue
			}
		}
		if name == "HEX" {
			hasDigit := strings.ContainsAny(value, "0123456789")
			hasLetter := strings.ContainsAny(strings.ToLower(value), "abcdefx")
			switch {
			case !hasDigit: // 如 deadbeef、feedback 这类纯字母单词不遮蔽
				continue
			case !hasLetter:
				name = "NUM"
			}
		}
		b.WriteString(text[last:loc[0]])
		seen[name]++
		key := "<" + name + ">"
		if seen[name] > 1 {
			key += "#" + strconv.Itoa(seen[name])
		}
		b.WriteString("<" + name + ">")
		if !dedupeSkipValues[name] {
			varNames = append(varNames, key)
			varValues = append(varValues, value)
		}
		last = loc[1]
	}
	b.WriteString(text[last:])
	return b.String(), varNames, varValues
}

type dedupeGroup struct {
	pattern     string
	count       int
	order       int
	firstMs     int64
	lastMs      int64
	first, last any
	hasTime     bool
	samples     []map[string]any
	varNames    []string
	varCounts   []map[string]int
}

func resolveDedupeTime(row map[string]any, configured string) (any, int64, bool) {
	keys := autoDedupeTimeKeys
	if configured != "" {
		keys = []string{configured}
	}
	for _, k := range keys {
		if v, ok := row[k]; ok && v != nil {
			ms, ok := parseTimeMillis(v)
			return v, ms, ok
		}
	}
	return nil, 0, false
}

// dedupeRows 按遮蔽后的模板分组计数；只统计本次返回的行，结果中用 totalRows 注明统计基数。
func (c compiledLogProcessor) dedupeRows(rows []map[string]any) []map[string]any {
	p := c.spec
	topN := p.TopValues
	if topN <= 0 {
		topN = defaultDedupeTopValues
	}
	sampleN := p.Samples
	if sampleN <= 0 {
		sampleN = defaultDedupeSamples
	}
	maxPatterns := p.MaxPatterns
	if maxPatterns <= 0 {
		maxPatterns = defaultDedupeMaxPatterns
	}
	groups := map[string]*dedupeGroup{}
	for _, row := range rows {
		_, raw, exists := resolveLogSourceKey(row, p.SourceKey)
		var pattern string
		var names, values []string
		if !exists || raw == nil {
			pattern = "(缺少去重字段 " + p.SourceKey + ")"
			if p.SourceKey == "" {
				pattern = "(未找到日志正文字段 _msg / Line / content / message 等)"
			}
		} else {
			pattern, names, values = c.masker.mask(valueText(raw))
		}
		g := groups[pattern]
		if g == nil {
			g = &dedupeGroup{pattern: pattern, order: len(groups), varNames: names}
			for range names {
				g.varCounts = append(g.varCounts, map[string]int{})
			}
			groups[pattern] = g
		}
		g.count++
		for i, v := range values {
			if i < len(g.varCounts) {
				g.varCounts[i][v]++
			}
		}
		if len(g.samples) < sampleN {
			sampleRow, _ := truncateRowStrings(row, maxFieldRunesWhenTrimming)
			g.samples = append(g.samples, sampleRow)
		}
		if v, ms, ok := resolveDedupeTime(row, p.TimeKey); ok {
			if !g.hasTime || ms < g.firstMs {
				g.firstMs, g.first = ms, v
			}
			if !g.hasTime || ms > g.lastMs {
				g.lastMs, g.last = ms, v
			}
			g.hasTime = true
		}
	}

	list := make([]*dedupeGroup, 0, len(groups))
	for _, g := range groups {
		list = append(list, g)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].count != list[j].count {
			return list[i].count > list[j].count
		}
		return list[i].order < list[j].order
	})

	total := len(rows)
	kept := list
	var omitted []*dedupeGroup
	if len(list) > maxPatterns {
		kept = list[:maxPatterns]
		omitted = list[maxPatterns:]
		if maxPatterns >= 2 {
			var tailErrors, restOmitted []*dedupeGroup
			for _, g := range omitted {
				if dedupeErrorPattern.MatchString(g.pattern) {
					tailErrors = append(tailErrors, g)
				} else {
					restOmitted = append(restOmitted, g)
				}
			}
			if len(tailErrors) > 0 {
				reserve := min(len(tailErrors), max(1, maxPatterns/5))
				if reserve >= maxPatterns {
					reserve = maxPatterns - 1
				}
				kept = append(append([]*dedupeGroup{}, list[:maxPatterns-reserve]...), tailErrors[:reserve]...)
				omitted = append(append([]*dedupeGroup{}, list[maxPatterns-reserve:maxPatterns]...), tailErrors[reserve:]...)
				omitted = append(omitted, restOmitted...)
			}
		}
	}
	out := make([]map[string]any, 0, len(kept)+1)
	for _, g := range kept {
		item := map[string]any{
			"pattern":   g.pattern,
			"count":     g.count,
			"totalRows": total,
			"samples":   g.samples,
		}
		if g.hasTime {
			item["firstSeen"] = g.first
			item["lastSeen"] = g.last
		}
		if vars := topDedupeValues(g, topN); len(vars) > 0 {
			item["values"] = vars
		}
		out = append(out, item)
	}
	if len(omitted) > 0 {
		rest := 0
		for _, other := range omitted {
			rest += other.count
		}
		out = append(out, map[string]any{
			"pattern":   fmt.Sprintf("(其余 %d 种模板，已省略)", len(omitted)),
			"count":     rest,
			"totalRows": total,
		})
	}
	return out
}

func topDedupeValues(g *dedupeGroup, topN int) []map[string]any {
	vars := make([]map[string]any, 0, len(g.varNames))
	for i, name := range g.varNames {
		counts := g.varCounts[i]
		values := make([]string, 0, len(counts))
		for v := range counts {
			values = append(values, v)
		}
		sort.Slice(values, func(a, b int) bool {
			if counts[values[a]] != counts[values[b]] {
				return counts[values[a]] > counts[values[b]]
			}
			return values[a] < values[b]
		})
		top := make([]map[string]any, 0, min(topN, len(values)))
		for _, v := range values[:min(topN, len(values))] {
			top = append(top, map[string]any{"value": v, "count": counts[v]})
		}
		vars = append(vars, map[string]any{"name": name, "distinct": len(values), "top": top})
	}
	return vars
}
