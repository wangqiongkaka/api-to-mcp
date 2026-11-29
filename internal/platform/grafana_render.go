package platform

import (
	"fmt"
	"regexp"
	"strings"
)

// grafanaRenderValue 是一次调用中某个占位符要写入查询语句的值。
// trusted 表示值来自工具配置（固定参数、默认时间、枚举选项），引号外不受安全字符限制。
type grafanaRenderValue struct {
	text    string
	trusted bool
}

type quoteEscape int

const (
	escapeBackslash       quoteEscape = iota // \ 和引号前加反斜杠
	escapeBackslashDouble                    // 反斜杠和引号都写两遍：无论反斜杠是否为转义符（如 MySQL NO_BACKSLASH_ESCAPES）都不会闭合引号
	escapeDouble                             // 引号写两遍，反斜杠不是转义符
	escapeRaw                                // 原样字符串，值里不能出现该引号
	escapeStrict                             // 未知方言：值里不能出现任何引号、反斜杠或换行
)

type grafanaDialect struct {
	quotes        map[byte]quoteEscape
	lineComments  []string
	blockComments bool
	postgresE     bool // E'...' 字符串支持反斜杠转义
	luceneEscape  bool // 引号外再转义 Lucene 保留字符
	numericOnly   bool // SQL 中引号外的单词会被当作列名，客户端值只允许数字
}

// grafanaDialectOf 按数据源类型选择字面量与注释规则；MySQL 与 PostgreSQL 的反斜杠规则相反，需按具体类型区分。
func grafanaDialectOf(dsType string) grafanaDialect {
	t := strings.ToLower(dsType)
	switch grafanaDatasourceFamily(dsType) {
	case "victorialogs":
		return grafanaDialect{quotes: map[byte]quoteEscape{'"': escapeBackslash, '\'': escapeBackslash, '`': escapeRaw}, lineComments: []string{"#"}}
	case "loki":
		return grafanaDialect{quotes: map[byte]quoteEscape{'"': escapeBackslash, '`': escapeRaw}, lineComments: []string{"#"}}
	case "prometheus":
		return grafanaDialect{quotes: map[byte]quoteEscape{'"': escapeBackslash, '\'': escapeBackslash, '`': escapeRaw}, lineComments: []string{"#"}}
	case "clickhouse":
		return grafanaDialect{quotes: map[byte]quoteEscape{'\'': escapeBackslashDouble, '"': escapeBackslashDouble, '`': escapeBackslashDouble}, lineComments: []string{"--", "#"}, blockComments: true, numericOnly: true}
	case "sql":
		switch {
		case strings.Contains(t, "mysql"):
			return grafanaDialect{quotes: map[byte]quoteEscape{'\'': escapeBackslashDouble, '"': escapeBackslashDouble, '`': escapeDouble}, lineComments: []string{"--", "#"}, blockComments: true, numericOnly: true}
		case strings.Contains(t, "snowflake"):
			return grafanaDialect{quotes: map[byte]quoteEscape{'\'': escapeBackslashDouble, '"': escapeDouble}, lineComments: []string{"--", "//"}, blockComments: true, numericOnly: true}
		}
		return grafanaDialect{quotes: map[byte]quoteEscape{'\'': escapeDouble, '"': escapeDouble}, lineComments: []string{"--"}, blockComments: true, postgresE: strings.Contains(t, "postgres"), numericOnly: true}
	case "elasticsearch":
		return grafanaDialect{quotes: map[byte]quoteEscape{'"': escapeBackslash}, luceneEscape: true}
	default:
		return grafanaDialect{quotes: map[byte]quoteEscape{'"': escapeStrict, '\'': escapeStrict, '`': escapeStrict}}
	}
}

var (
	grafanaVarAt        = regexp.MustCompile(`^\{\{([A-Za-z_][A-Za-z0-9_.-]{0,127})\}\}`)
	unquotedSafeValue   = regexp.MustCompile(`^[A-Za-z0-9_.:+-]*$`)
	unquotedNumber      = regexp.MustCompile(`^(?:-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?)?$`)
	luceneReservedChars = strings.NewReplacer("+", `\+`, "-", `\-`, ":", `\:`)
)

// resolveOptionalSegments 处理可选片段 [[...]]：片段内引用的参数全部未填时整段删除，否则只去掉方括号。
// 不含 {{占位符}} 的 [[ ]]（如 ClickHouse 嵌套数组字面量）原样保留。
func resolveOptionalSegments(expr string, filled map[string]bool) string {
	var out strings.Builder
	for {
		start := strings.Index(expr, "[[")
		if start < 0 {
			break
		}
		end := strings.Index(expr[start+2:], "]]")
		if end < 0 {
			break
		}
		inner := expr[start+2 : start+2+end]
		names := grafanaVarPattern.FindAllStringSubmatch(inner, -1)
		if len(names) == 0 || strings.Contains(inner, "[[") {
			out.WriteString(expr[:start+2])
			expr = expr[start+2:]
			continue
		}
		out.WriteString(expr[:start])
		for _, m := range names {
			if filled[m[1]] {
				out.WriteString(inner)
				break
			}
		}
		expr = expr[start+2+end+2:]
	}
	out.WriteString(expr)
	return out.String()
}

func isIdentByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z'
}

// renderGrafanaExpr 逐字符扫描查询语句，按占位符所在的字面量上下文转义参数值；无法安全写入时报错，不发出请求。
func renderGrafanaExpr(expr, dsType, refID string, values map[string]grafanaRenderValue) (string, error) {
	d := grafanaDialectOf(dsType)
	var out strings.Builder
	var quote byte
	kind := escapeBackslash
	inLine, inBlock := false, false
	for i := 0; i < len(expr); {
		if expr[i] == '{' && strings.HasPrefix(expr[i:], "{{") {
			if m := grafanaVarAt.FindStringSubmatch(expr[i:]); m != nil {
				v := values[m[1]]
				var text string
				var err error
				if quote != 0 && !inLine && !inBlock {
					text, err = escapeQuoted(v.text, quote, kind)
				} else {
					text, err = escapeUnquoted(v, d)
				}
				if err != nil {
					return "", fmt.Errorf("查询 %s 的参数 %s %v", refID, m[1], err)
				}
				out.WriteString(text)
				i += len(m[0])
				continue
			}
		}
		c := expr[i]
		switch {
		case inLine:
			if c == '\n' {
				inLine = false
			}
		case inBlock:
			if c == '*' && i+1 < len(expr) && expr[i+1] == '/' {
				out.WriteString("*/")
				inBlock = false
				i += 2
				continue
			}
		case quote != 0:
			if (kind == escapeBackslash || kind == escapeBackslashDouble) && c == '\\' && i+1 < len(expr) {
				out.WriteString(expr[i : i+2])
				i += 2
				continue
			}
			if c == quote {
				if i+1 < len(expr) && expr[i+1] == quote { // 连写两个引号视为转义的引号
					out.WriteString(expr[i : i+2])
					i += 2
					continue
				}
				quote = 0
			}
		default:
			if d.blockComments && c == '/' && i+1 < len(expr) && expr[i+1] == '*' {
				inBlock = true
				out.WriteString("/*")
				i += 2
				continue
			}
			for _, lc := range d.lineComments {
				if strings.HasPrefix(expr[i:], lc) {
					inLine = true
					break
				}
			}
			if !inLine {
				if k, ok := d.quotes[c]; ok {
					quote, kind = c, k
					if d.postgresE && c == '\'' && i > 0 && (expr[i-1] == 'E' || expr[i-1] == 'e') && (i == 1 || !isIdentByte(expr[i-2])) {
						kind = escapeBackslashDouble
					}
				}
			}
		}
		out.WriteByte(c)
		i++
	}
	return out.String(), nil
}

func escapeQuoted(text string, quote byte, kind quoteEscape) (string, error) {
	q := string(quote)
	switch kind {
	case escapeBackslash:
		return strings.NewReplacer(`\`, `\\`, q, `\`+q).Replace(text), nil
	case escapeBackslashDouble:
		return strings.NewReplacer(`\`, `\\`, q, q+q).Replace(text), nil
	case escapeDouble:
		return strings.ReplaceAll(text, q, q+q), nil
	case escapeRaw:
		if strings.Contains(text, q) {
			return "", fmt.Errorf("位于 %s 包裹的原样字符串中，值不能包含 %s", q, q)
		}
		return text, nil
	default:
		if strings.ContainsAny(text, "\"'`\\\r\n") {
			return "", fmt.Errorf("所在数据源无法确认转义规则，值不能包含引号、反斜杠或换行")
		}
		return text, nil
	}
}

func escapeUnquoted(v grafanaRenderValue, d grafanaDialect) (string, error) {
	if !v.trusted && d.numericOnly && (!unquotedNumber.MatchString(v.text) || strings.Contains(v.text, "--")) {
		return "", fmt.Errorf("位于 SQL 引号外，只能是数字（引号外的单词会被当作列名）；传入字符串请在查询语句中给占位符加上单引号")
	}
	if !v.trusted && (!unquotedSafeValue.MatchString(v.text) || strings.Contains(v.text, "--")) {
		return "", fmt.Errorf("位于引号外，只能包含字母、数字和 _ . : + -（不能包含 --）；如需传入其他字符，请在查询语句中给占位符加上引号")
	}
	if d.luceneEscape && !v.trusted {
		return luceneReservedChars.Replace(v.text), nil
	}
	return v.text, nil
}
