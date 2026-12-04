package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxResponseBytes = 2 << 20

type CallResult struct {
	StatusCode   int    `json:"statusCode"`
	Location     string `json:"location,omitempty"`
	Body         string `json:"body"`
	RawBody      string `json:"rawBody,omitempty"`
	ContentType  string `json:"contentType"`
	DurationMS   int64  `json:"durationMs"`
	OutputMapped bool   `json:"outputMapped,omitempty"`
	// Hint 汇总登录凭据或 Grafana 截断提示；输出字段映射后 MCP 另附文本。
	Hint string `json:"hint,omitempty"`
}

func looksLikeLoginRedirect(status int, location string) bool {
	if status < 300 || status >= 400 || location == "" {
		return false
	}
	u, err := url.Parse(location)
	if err != nil {
		return false
	}
	if strings.EqualFold(u.Hostname(), "s.sysop.yy.com") {
		return true
	}
	path := strings.ToLower(u.Path)
	return strings.Contains(path, "login") || strings.Contains(path, "signin") || strings.Contains(path, "sso")
}

// prepare 构造上游请求并确认目标源地址已获准访问；开启 SSOCookie 时附带 caller 的 YY SSO Cookie。
func (a *App) prepare(ctx context.Context, d Definition, caller User, args map[string]any) (*http.Request, string, string, error) {
	var (
		request      *http.Request
		resolvedFrom string
		resolvedTo   string
		err          error
	)
	if d.isGrafana() {
		if d.Grafana == nil || d.Grafana.ConnectionID < 1 {
			return nil, "", "", fmt.Errorf("请选择 Grafana 连接")
		}
		conn, err := a.getGrafanaConnection(ctx, d.Grafana.ConnectionID)
		if err != nil {
			if isNotFound(err) {
				return nil, "", "", fmt.Errorf("关联的 Grafana 连接不存在或已被删除")
			}
			return nil, "", "", fmt.Errorf("读取 Grafana 连接失败")
		}
		request, resolvedFrom, resolvedTo, err = d.buildGrafanaRequest(conn, args)
		if err != nil {
			return nil, "", "", err
		}
	} else {
		request, err = d.BuildRequest(args)
		if err != nil {
			return nil, "", "", err
		}
	}
	if !a.originAllowed(request.URL.Scheme + "://" + request.URL.Host) {
		return nil, "", "", fmt.Errorf("该上游地址未获准访问，请联系管理员配置 UPSTREAM_ORIGINS")
	}
	if d.SSOCookie && !d.isGrafana() {
		cookies, err := a.callerSSOCookies(ctx, caller)
		if err != nil {
			return nil, "", "", err
		}
		fixed := request.Cookies()
		request.Header.Set("Cookie", cookies)
		for _, cookie := range fixed {
			if _, err := request.Cookie(cookie.Name); err == http.ErrNoCookie {
				request.AddCookie(cookie)
			}
		}
	}
	return request, resolvedFrom, resolvedTo, nil
}

func (a *App) execute(ctx context.Context, d Definition, caller User, args map[string]any) (CallResult, error) {
	return a.executeWithRaw(ctx, d, caller, args, false)
}

func (a *App) executeWithRaw(ctx context.Context, d Definition, caller User, args map[string]any, includeRaw bool) (CallResult, error) {
	var result CallResult
	request, resolvedFrom, resolvedTo, err := a.prepare(ctx, d, caller, args)
	if err != nil {
		return result, err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(d.TimeoutSeconds)*time.Second)
	defer cancel()
	start := time.Now()
	response, err := a.client.Do(request.WithContext(ctx))
	if err != nil {
		if ctx.Err() != nil {
			return result, fmt.Errorf("上游请求超时或已取消")
		}
		return result, fmt.Errorf("上游请求失败，请检查服务地址及网络连通性")
	}
	defer response.Body.Close()
	limit := maxResponseBytes
	if d.isGrafana() && d.Grafana != nil && d.Grafana.MaxRawMiB > 0 {
		limit = d.Grafana.MaxRawMiB << 20
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	if err != nil {
		return result, fmt.Errorf("读取上游响应失败")
	}
	if len(data) > limit {
		if d.isGrafana() {
			return result, fmt.Errorf("Grafana 响应超过 %d MiB 上限，请缩小时间范围、增加过滤条件、调小最大返回条数，或改用聚合查询统计总量", limit>>20)
		}
		return result, fmt.Errorf("上游响应超过 2 MiB 限制")
	}
	result = CallResult{StatusCode: response.StatusCode, ContentType: response.Header.Get("Content-Type"), DurationMS: time.Since(start).Milliseconds()}
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		result.Location = response.Header.Get("Location")
	}
	if d.SSOCookie && !d.isGrafana() {
		if response.StatusCode == http.StatusUnauthorized {
			result.Hint = fmt.Sprintf("上游返回 401，SSO 登录状态可能已失效，请引导用户打开以下链接重新登录以更新 Cookie：%s ；待用户完成登录并回复后再重试（平台未自动重试，写操作请先向用户确认上游状态）。", a.refreshLoginURL())
		} else if looksLikeLoginRedirect(response.StatusCode, result.Location) {
			result.Hint = fmt.Sprintf("上游返回 %d 并重定向到登录页，SSO 登录状态可能已失效，请引导用户打开以下链接重新登录以更新 Cookie：%s ；待用户完成登录并回复后再重试（平台未自动重试，写操作请先向用户确认上游状态）。", response.StatusCode, a.refreshLoginURL())
		}
	}
	maxResultKiB := 0
	if d.isGrafana() && d.Grafana != nil {
		maxResultKiB = d.Grafana.MaxResultKiB
	}
	if maxResultKiB <= 0 {
		maxResultKiB = grafanaDefaultMaxResultKiB
	}
	if d.isGrafana() && response.StatusCode >= 200 && response.StatusCode < 300 {
		if includeRaw {
			result.RawBody = string(data)
		}
		var queries []GrafanaQuery
		rawKiB := maxResultKiB
		if d.Grafana != nil {
			queries = d.Grafana.Queries
		}
		// 配置了 OutputField 时先保留全量行给处理器和 dedupe，再按体积预算裁剪映射结果。
		if len(d.OutputFields) > 0 {
			rawKiB = -1
		}
		formatted, err := formatGrafanaResponse(resolvedFrom, resolvedTo, queries, rawKiB, data)
		if err != nil {
			return result, fmt.Errorf("解析 Grafana 响应失败")
		}
		result.Hint = grafanaHints(formatted)
		data = formatted
		result.ContentType = "application/json"
	}
	if len(d.OutputFields) > 0 && response.StatusCode >= 200 && response.StatusCode < 300 {
		data, err = mapOutput(d.OutputFields, data)
		if err != nil {
			return result, err
		}
		if d.isGrafana() {
			if trimmed, wasTrimmed, trimErr := trimMappedOutput(data, maxResultKiB<<10); trimErr == nil && wasTrimmed {
				data = trimmed
				advice := "输出大小已达上限，已裁剪部分内容" + grafanaTruncateAdvice
				if result.Hint != "" {
					result.Hint += "\n" + advice
				} else {
					result.Hint = advice
				}
			}
		}
		result.ContentType = "application/json"
		result.OutputMapped = true
	}
	result.Body = string(data)
	return result, nil
}

func (a *App) serveMCP(w http.ResponseWriter, r *http.Request) {
	authorization := r.Header.Get("Authorization")
	if !strings.HasPrefix(authorization, "Bearer ") || len(authorization) > 256 {
		w.Header().Set("WWW-Authenticate", "Bearer")
		fail(w, 401, "请提供 MCP 访问令牌")
		return
	}
	var user User
	err := a.db.QueryRow(r.Context(), `SELECT u.id,u.username,u.role,u.disabled,COALESCE(u.sso_user_id,'') FROM access_tokens t JOIN users u ON u.id=t.user_id WHERE t.token_hash=$1 AND NOT u.disabled`, hashToken(strings.TrimPrefix(authorization, "Bearer "))).Scan(&user.ID, &user.Username, &user.Role, &user.Disabled, &user.UserID)
	if err != nil {
		if isNotFound(err) {
			fail(w, 401, "MCP 令牌无效或已撤销")
		} else {
			fail(w, 503, "MCP 身份验证暂时不可用")
		}
		return
	}
	tools, err := a.listTools(r.Context(), user, true)
	if err != nil {
		fail(w, 503, "无法加载工具")
		return
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "api-to-mcp", Version: "0.1.0"}, nil)
	refreshURL := a.refreshLoginURL()
	for _, record := range tools {
		id, name, description := record.ID, record.mcpName(user.ID), record.mcpDescriptionWithAuth(refreshURL)
		server.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: record.InputSchema()}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			tool, err := a.getTool(ctx, id, user, true)
			if err != nil || !tool.Published || tool.mcpName(user.ID) != name {
				return toolError("工具不存在或已停用"), nil
			}
			args := map[string]any{}
			if len(request.Params.Arguments) > 0 {
				if args, err = tool.Definition.decodeArguments(request.Params.Arguments); err != nil || args == nil {
					return toolError("工具参数必须是 JSON 对象"), nil
				}
			}
			if tool.Approval != nil && !tool.isGrafana() {
				return a.submitApproval(ctx, user, tool, args), nil
			}
			result, err := a.execute(ctx, tool.Definition, user, args)
			if err != nil {
				return toolError(err.Error()), nil
			}
			if result.OutputMapped {
				content := []mcp.Content{&mcp.TextContent{Text: result.Body}}
				if result.Hint != "" {
					content = append(content, &mcp.TextContent{Text: result.Hint})
				}
				return &mcp.CallToolResult{Content: content, StructuredContent: json.RawMessage(result.Body)}, nil
			}
			header := fmt.Sprintf("HTTP %d", result.StatusCode)
			if result.Location != "" {
				header += "\nLocation: " + result.Location
			}
			text := fmt.Sprintf("%s\n%s", header, result.Body)
			if result.Hint != "" {
				text += "\n" + result.Hint
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, StructuredContent: result, IsError: result.StatusCode < 200 || result.StatusCode >= 300}, nil
		})
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	handler.ServeHTTP(w, r)
}

func toolError(message string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: message}}, IsError: true}
}
