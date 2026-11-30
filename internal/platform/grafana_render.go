package platform

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// grafanaRenderValue 是一次调用中某个占位符要写入查询语句的值。
// trusted 表示值来自工具配置（固定参数、默认时间、枚举选项），引号外不受安全字符限制。
type grafanaRenderValue struct {
	text    string
	trusted bool
	// list 为数组参数的元素；isList 为 true 时只能写在正则匹配（如 =~ "..."）的引号内。
	list   []string
	isList bool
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
	postgresE     bool     // E'...' 字符串支持反斜杠转义
	luceneEscape  bool     // 引号外再转义 Lucene 保留字符
	numericOnly   bool     // SQL 中引号外的单词会被当作列名，客户端值只允许数字
	regexOps      []string // 紧挨在引号前、表示正则匹配的运算符（如 =~）；数组参数只能写在这类引号内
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
	quoteRegex := false // 当前引号紧跟在正则匹配运算符之后
	inLine, inBlock := false, false
	for i := 0; i < len(expr); {
		if expr[i] == '{' && strings.HasPrefix(expr[i:], "{{") {
			if m := grafanaVarAt.FindStringSubmatch(expr[i:]); m != nil {
				v := values[m[1]]
				var text string
				var err error
				switch {
				case v.isList:
					if quote == 0 || inLine || inBlock || !quoteRegex {
						err = arrayPlacementError(d)
					} else {
						text, err = escapeQuoted(regexAlternation(v.list), quote, kind)
					}
				case quote != 0 && !inLine && !inBlock:
					text, err = escapeQuoted(v.text, quote, kind)
				default:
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
					before := strings.TrimRight(out.String(), " \t")
					quoteRegex = slices.ContainsFunc(d.regexOps, func(op string) bool { return strings.HasSuffix(before, op) })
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

// regexAlternation 把数组元素转成按字面量精确匹配的正则：逐个转义元字符后用分组包住，
// 占位符前后还写了其他内容（如 {{host_ip}}:9100）时也只对整组生效。
func regexAlternation(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		quoted[i] = regexp.QuoteMeta(item)
	}
	return "(?:" + strings.Join(quoted, "|") + ")"
}

func arrayPlacementError(d grafanaDialect) error {
	if len(d.regexOps) == 0 {
		return fmt.Errorf("是数组，所在数据源暂不支持数组参数")
	}
	return fmt.Errorf("是数组，只能写在 %s 正则匹配的引号内，如 label%s\"{{参数}}\"", strings.Join(d.regexOps, "、"), d.regexOps[0])
}
