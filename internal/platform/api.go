package platform

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		if err := a.db.Ping(r.Context()); err != nil {
			fail(w, 503, "数据库不可用")
			return
		}
		writeJSON(w, 200, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/user/me", a.userMe)
	mux.HandleFunc("GET /api/me", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, currentUser(r)) })
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		origins := []string{}
		for origin := range a.allowed {
			origins = append(origins, origin)
		}
		sort.Strings(origins)
		writeJSON(w, 200, map[string]any{"allowedOrigins": origins, "publicUrl": a.publicURL})
	})
	mux.HandleFunc("GET /api/tools", a.tools)
	mux.HandleFunc("POST /api/tools", a.tools)
	mux.HandleFunc("PUT /api/tools/{id}", a.tool)
	mux.HandleFunc("DELETE /api/tools/{id}", a.tool)
	mux.HandleFunc("PATCH /api/tools/{id}/visibility", a.visibility)
	mux.HandleFunc("PATCH /api/tools/{id}/owner", a.owner)
	mux.HandleFunc("POST /api/tools/{id}/publish", a.publish)
	mux.HandleFunc("POST /api/tools/{id}/call", a.call)
	mux.HandleFunc("POST /api/output-preview", outputPreview)
	mux.HandleFunc("GET /api/tools/{id}/export", a.export)
	mux.HandleFunc("GET /api/approvals", a.approvals)
	mux.HandleFunc("GET /api/approvals/{id}", a.approval)
	mux.HandleFunc("POST /api/approvals/{id}/decision", a.decide)
	mux.HandleFunc("GET /api/grafana/datasource-types", a.grafanaDatasourceTypes)
	mux.HandleFunc("GET /api/grafana/connections", a.grafanaConnections)
	mux.HandleFunc("POST /api/grafana/connections", a.grafanaConnections)
	mux.HandleFunc("PUT /api/grafana/connections/{id}", a.grafanaConnection)
	mux.HandleFunc("DELETE /api/grafana/connections/{id}", a.grafanaConnection)
	mux.HandleFunc("POST /api/grafana/connections/{id}/test", a.testGrafanaConnection)
	mux.HandleFunc("GET /api/grafana/connections/{id}/datasources", a.grafanaDatasources)
	mux.HandleFunc("POST /api/grafana/log-processors/preview", a.previewLogProcessors)
	mux.HandleFunc("GET /api/tokens", a.tokens)
	mux.HandleFunc("POST /api/tokens", a.tokens)
	mux.HandleFunc("DELETE /api/tokens/{id}", a.tokens)
	mux.HandleFunc("POST /api/tokens/{id}/reveal", a.revealToken)
	mux.HandleFunc("GET /api/users", a.users)
	mux.HandleFunc("PATCH /api/users/{id}", a.users)
	mux.HandleFunc("DELETE /api/users/{id}", a.users)
	mux.HandleFunc("GET /auth/refresh", a.authRefresh)
	mux.HandleFunc("GET /auth/refreshed", a.authRefreshed)
	mux.HandleFunc("/mcp", a.serveMCP)
	mux.HandleFunc("/", a.static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/mcp" {
			w.Header().Set("Cache-Control", "no-store")
		}
		if r.Method != "GET" && r.Method != "HEAD" && !checkOrigin(r) {
			fail(w, 403, "请求来源不匹配")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 256<<10)
		path := r.URL.Path
		if path == "/mcp" || path == "/api/health" || path == authRefreshPath || path == "/favicon.ico" || path == "/error" || path == "/actuator" || strings.HasPrefix(path, "/actuator/") || strings.HasPrefix(path, "/assets/") {
			mux.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		a.requireUser(mux.ServeHTTP)(w, r)
	})
}

func (a *App) tools(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if r.Method == "GET" {
		tools, err := a.listTools(r.Context(), u, false)
		if err != nil {
			fail(w, 500, "加载接口失败")
			return
		}
		for i := range tools {
			t := &tools[i]
			if t.manageableBy(u) {
				continue
			}
			visible := Definition{Kind: t.Kind, Name: t.mcpName(u.ID), Description: t.Description, Method: t.effectiveMethod(), WholeBody: t.WholeBody, Parameters: []Parameter{}, Approval: t.Approval}
			if t.isGrafana() && t.Grafana != nil {
				seenTypes := map[string]bool{}
				var summaryQueries []GrafanaQuery
				for _, q := range t.Grafana.Queries {
					dt := q.resolvedDataType()
					if !seenTypes[dt] {
						seenTypes[dt] = true
						summaryQueries = append(summaryQueries, GrafanaQuery{DataType: dt})
					}
				}
				visible.Grafana = &GrafanaConfig{
					FromRequired: t.Grafana.FromRequired,
					DefaultFrom:  t.Grafana.DefaultFrom,
					ToRequired:   t.Grafana.ToRequired,
					DefaultTo:    t.Grafana.DefaultTo,
					Queries:      summaryQueries,
				}
			}
			for _, p := range t.Parameters {
				if !p.Fixed {
					p.Value = ""
					visible.Parameters = append(visible.Parameters, p)
				}
			}
			t.Definition = visible
		}
		writeJSON(w, 200, tools)
		return
	}
	var d Definition
	if !decode(w, r, &d) {
		return
	}
	d.normalize()
	if err := d.Validate(); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err := a.checkGrafanaConnectionExists(r.Context(), d); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err := a.checkApprover(r.Context(), d); err != nil {
		fail(w, 400, err.Error())
		return
	}
	data, err := a.encrypt(d)
	if err != nil {
		fail(w, 500, "配置加密失败")
		return
	}
	var id int64
	err = a.db.QueryRow(r.Context(), "INSERT INTO tools(owner_id,name,definition) VALUES($1,$2,$3) RETURNING id", u.ID, d.Name, data).Scan(&id)
	if err != nil {
		if isDuplicate(err) {
			fail(w, 409, "你已有同名工具，请使用其他名称")
		} else {
			fail(w, 500, "保存接口失败")
		}
		return
	}
	record, err := a.getTool(r.Context(), id, u, false)
	if err != nil {
		fail(w, 500, "读取新接口失败")
		return
	}
	writeJSON(w, 201, record)
}

func (a *App) record(w http.ResponseWriter, r *http.Request, allowPublic bool) (ToolRecord, bool) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		fail(w, 400, err.Error())
		return ToolRecord{}, false
	}
	record, err := a.getTool(r.Context(), id, currentUser(r), allowPublic)
	if err != nil {
		if isNotFound(err) {
			fail(w, 404, "接口不存在")
		} else {
			fail(w, 500, "读取接口失败")
		}
		return ToolRecord{}, false
	}
	return record, true
}

func (a *App) tool(w http.ResponseWriter, r *http.Request) {
	record, ok := a.record(w, r, false)
	if !ok {
		return
	}
	if r.Method == "DELETE" {
		if _, err := a.db.Exec(r.Context(), "DELETE FROM tools WHERE id=$1", record.ID); err != nil {
			fail(w, 500, "删除失败")
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if record.Published {
		fail(w, 409, "请先停用已发布接口，再保存修改")
		return
	}
	var d Definition
	if !decode(w, r, &d) {
		return
	}
	d.normalize()
	if err := d.Validate(); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err := a.checkGrafanaConnectionExists(r.Context(), d); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if err := a.checkApprover(r.Context(), d); err != nil {
		fail(w, 400, err.Error())
		return
	}
	data, err := a.encrypt(d)
	if err != nil {
		fail(w, 500, "配置加密失败")
		return
	}
	tag, err := a.db.Exec(r.Context(), "UPDATE tools SET name=$1,definition=$2,updated_at=now() WHERE id=$3 AND NOT published", d.Name, data, record.ID)
	if err != nil {
		if isDuplicate(err) {
			fail(w, 409, "工具名称已存在")
		} else {
			fail(w, 500, "更新接口失败")
		}
		return
	}
	if tag.RowsAffected() == 0 {
		fail(w, 409, "接口已被发布或删除，请刷新后重试")
		return
	}
	record, err = a.getTool(r.Context(), record.ID, currentUser(r), false)
	if err != nil {
		fail(w, 500, "读取接口失败")
		return
	}
	writeJSON(w, 200, record)
}

func (a *App) visibility(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if u.Role != "admin" {
		fail(w, 403, "仅管理员可设置公共接口")
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	var input struct {
		Public *bool `json:"public"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Public == nil {
		fail(w, 400, "请选择是否设为公共接口")
		return
	}
	tag, err := a.db.Exec(r.Context(), "UPDATE tools SET is_public=$1,updated_at=now() WHERE id=$2", *input.Public, id)
	if err != nil {
		fail(w, 500, "接口共享状态更新失败")
		return
	}
	if tag.RowsAffected() == 0 {
		fail(w, 404, "接口不存在")
		return
	}
	writeJSON(w, 200, map[string]bool{"public": *input.Public})
}

func (a *App) owner(w http.ResponseWriter, r *http.Request) {
	if currentUser(r).Role != "admin" {
		fail(w, 403, "仅管理员可变更创建人")
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	var input struct {
		OwnerID int64 `json:"ownerId"`
	}
	if !decode(w, r, &input) {
		return
	}
	var exists bool
	if err = a.db.QueryRow(r.Context(), "SELECT EXISTS(SELECT 1 FROM users WHERE id=$1 AND NOT disabled)", input.OwnerID).Scan(&exists); err != nil {
		fail(w, 500, "创建人变更失败")
		return
	}
	if !exists {
		fail(w, 400, "目标用户不存在或已停用")
		return
	}
	tag, err := a.db.Exec(r.Context(), "UPDATE tools SET owner_id=$1 WHERE id=$2", input.OwnerID, id)
	if err != nil {
		if isDuplicate(err) {
			fail(w, 409, "该用户已有同名工具，请先重命名其中一项")
		} else {
			fail(w, 500, "创建人变更失败")
		}
		return
	}
	if tag.RowsAffected() == 0 {
		fail(w, 404, "接口不存在")
		return
	}
	writeJSON(w, 200, map[string]int64{"ownerId": input.OwnerID})
}

func (a *App) publish(w http.ResponseWriter, r *http.Request) {
	record, ok := a.record(w, r, false)
	if !ok {
		return
	}
	var input struct {
		Published bool `json:"published"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Published {
		if err := record.Validate(); err != nil {
			fail(w, 400, err.Error())
			return
		}
		if record.isGrafana() {
			conn, err := a.getGrafanaConnection(r.Context(), record.Grafana.ConnectionID)
			if err != nil {
				fail(w, 400, "所选 Grafana 连接不存在或已失效，请重新配置")
				return
			}
			_, origin, err := normalizeGrafanaBaseURL(conn.BaseURL)
			if err != nil || !a.originAllowed(origin) {
				fail(w, 400, "Grafana 地址尚未获准访问，请联系管理员配置 UPSTREAM_ORIGINS")
				return
			}
		} else {
			if !a.originAllowed(record.URL) {
				fail(w, 400, "上游地址尚未获准访问，请联系管理员配置 UPSTREAM_ORIGINS")
				return
			}
		}
	}
	if _, err := a.db.Exec(r.Context(), "UPDATE tools SET published=$1,updated_at=now() WHERE id=$2", input.Published, record.ID); err != nil {
		fail(w, 500, "发布状态更新失败")
		return
	}
	writeJSON(w, 200, map[string]bool{"published": input.Published})
}

func (a *App) call(w http.ResponseWriter, r *http.Request) {
	record, ok := a.record(w, r, true)
	if !ok {
		return
	}
	var input struct {
		Arguments json.RawMessage `json:"arguments"`
		Raw       bool            `json:"raw"`
	}
	if !decode(w, r, &input) {
		return
	}
	args, err := record.Definition.decodeArguments(input.Arguments)
	if err != nil || args == nil {
		fail(w, 400, "arguments 必须是 JSON 对象，无参数时传入空对象")
		return
	}
	if record.Approval != nil && !record.isGrafana() && !record.manageableBy(currentUser(r)) {
		fail(w, 403, "该接口需审批后执行，请通过 MCP 调用提交审批")
		return
	}
	includeRaw := input.Raw && record.manageableBy(currentUser(r))
	if includeRaw {
		record.OutputFields = nil
	}
	result, err := a.executeWithRaw(r.Context(), record.Definition, currentUser(r), args, includeRaw)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, result)
}

func outputPreview(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Body   string        `json:"body"`
		Fields []OutputField `json:"fields"`
	}
	// JSON 字符串中一个控制字符最多占用六个字节。
	if !decodeLimited(w, r, &input, 6*maxResponseBytes+(256<<10)) {
		return
	}
	if len(input.Body) > maxResponseBytes {
		fail(w, 400, "原始响应超过 2 MiB 限制")
		return
	}
	if err := validateOutputFields(input.Fields); err != nil {
		fail(w, 400, err.Error())
		return
	}
	result, err := mapOutput(input.Fields, []byte(input.Body))
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"body": string(result)})
}

func (a *App) export(w http.ResponseWriter, r *http.Request) {
	record, ok := a.record(w, r, false)
	if !ok {
		return
	}
	if record.isGrafana() {
		fail(w, 400, "Grafana 查询工具不支持导出 OpenAPI")
		return
	}
	if r.URL.Query().Get("format") != "openapi" {
		fail(w, 400, "导出格式应为 openapi")
		return
	}
	data, err := record.OpenAPI()
	if err != nil {
		fail(w, 400, "生成配置失败："+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Write(data)
}

func (a *App) tokens(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if r.Method == "GET" {
		rows, err := a.db.Query(r.Context(), `SELECT t.id,t.name,t.prefix,t.created_at,u.username,t.token_enc IS NOT NULL FROM access_tokens t JOIN users u ON u.id=t.user_id
 WHERE t.user_id=$1 OR $2 ORDER BY t.id DESC`, u.ID, u.Role == "admin")
		if err != nil {
			fail(w, 500, "读取令牌失败")
			return
		}
		defer rows.Close()
		type token struct {
			ID        int64     `json:"id"`
			Name      string    `json:"name"`
			Prefix    string    `json:"prefix"`
			CreatedAt time.Time `json:"createdAt"`
			Owner     string    `json:"owner"`
			Copyable  bool      `json:"copyable"`
		}
		items := []token{}
		for rows.Next() {
			var item token
			if err = rows.Scan(&item.ID, &item.Name, &item.Prefix, &item.CreatedAt, &item.Owner, &item.Copyable); err != nil {
				fail(w, 500, "读取令牌失败")
				return
			}
			items = append(items, item)
		}
		if rows.Err() != nil {
			fail(w, 500, "读取令牌失败")
			return
		}
		writeJSON(w, 200, items)
		return
	}
	if r.Method == "DELETE" {
		id, err := parseID(r.PathValue("id"))
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		result, err := a.db.Exec(r.Context(), "DELETE FROM access_tokens WHERE id=$1 AND (user_id=$2 OR $3)", id, u.ID, u.Role == "admin")
		if err != nil {
			fail(w, 500, "撤销令牌失败")
			return
		}
		if result.RowsAffected() == 0 {
			fail(w, 404, "令牌不存在")
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	var input struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &input) {
		return
	}
	if strings.TrimSpace(input.Name) == "" || len(input.Name) > 80 {
		fail(w, 400, "请输入不超过 80 字节的令牌名称")
		return
	}
	token := "mcp_" + randomToken()
	sealed, err := a.seal([]byte(token))
	if err != nil {
		fail(w, 500, "创建令牌失败")
		return
	}
	var id int64
	if err := a.db.QueryRow(r.Context(), "INSERT INTO access_tokens(user_id,name,token_hash,prefix,token_enc) VALUES($1,$2,$3,$4,$5) RETURNING id", u.ID, input.Name, hashToken(token), token[:12], sealed).Scan(&id); err != nil {
		fail(w, 500, "创建令牌失败")
		return
	}
	writeJSON(w, 201, map[string]any{"id": id, "token": token})
}

// 完整令牌只允许所属者取回复制，管理员也不能复制他人令牌。
func (a *App) revealToken(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	var sealed []byte
	err = a.db.QueryRow(r.Context(), "SELECT token_enc FROM access_tokens WHERE id=$1 AND user_id=$2", id, currentUser(r).ID).Scan(&sealed)
	if err != nil {
		if isNotFound(err) {
			fail(w, 404, "令牌不存在")
		} else {
			fail(w, 500, "读取令牌失败")
		}
		return
	}
	if sealed == nil {
		fail(w, 409, "该令牌创建于支持复制之前，无法复制，请撤销后重新创建")
		return
	}
	plain, err := a.unseal(sealed)
	if err != nil {
		fail(w, 500, "读取令牌失败")
		return
	}
	writeJSON(w, 200, map[string]string{"token": string(plain)})
}

func (a *App) users(w http.ResponseWriter, r *http.Request) {
	actor := currentUser(r)
	if actor.Role != "admin" {
		fail(w, 403, "仅管理员可管理用户")
		return
	}
	if r.Method == "DELETE" {
		id, err := parseID(r.PathValue("id"))
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		if id == actor.ID {
			fail(w, 400, "不能删除当前登录的账户")
			return
		}
		tx, err := a.db.Begin(r.Context())
		if err != nil {
			fail(w, 500, "删除用户失败")
			return
		}
		defer tx.Rollback(r.Context())
		var targetUsername, targetRole string
		err = tx.QueryRow(r.Context(), "SELECT username,role FROM users WHERE id=$1 FOR UPDATE", id).Scan(&targetUsername, &targetRole)
		if err != nil {
			if isNotFound(err) {
				fail(w, 404, "用户不存在")
			} else {
				fail(w, 500, "删除用户失败")
			}
			return
		}
		if targetRole == "admin" {
			var adminCount int
			// 锁住全部管理员行，避免并发删除把最后一位管理员删空。
			if err = tx.QueryRow(r.Context(), "SELECT COUNT(*) FROM (SELECT id FROM users WHERE role='admin' FOR UPDATE) admins").Scan(&adminCount); err != nil {
				fail(w, 500, "删除用户失败")
				return
			}
			if adminCount <= 1 {
				fail(w, 400, "至少需保留一位管理员账户")
				return
			}
		}
		var toolCount int
		if err = tx.QueryRow(r.Context(), "SELECT COUNT(*) FROM tools WHERE owner_id=$1", id).Scan(&toolCount); err != nil {
			fail(w, 500, "删除用户失败")
			return
		}
		if toolCount > 0 {
			fail(w, 409, fmt.Sprintf("该用户名下仍有 %d 个接口配置，请先删除相关接口后再删除用户", toolCount))
			return
		}
		if _, err = tx.Exec(r.Context(), "DELETE FROM users WHERE id=$1", id); err != nil {
			fail(w, 500, "删除用户失败")
			return
		}
		if err = tx.Commit(r.Context()); err != nil {
			fail(w, 500, "删除用户失败")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "configuredAdmin": a.admins[targetUsername]})
		return
	}
	if r.Method == "PATCH" {
		id, err := parseID(r.PathValue("id"))
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		var input struct {
			Disabled *bool   `json:"disabled"`
			Role     *string `json:"role"`
		}
		if !decode(w, r, &input) {
			return
		}
		if input.Disabled == nil && input.Role == nil {
			fail(w, 400, "请指定要修改的状态或角色")
			return
		}
		if input.Role != nil && *input.Role != "admin" && *input.Role != "member" {
			fail(w, 400, "角色只能为管理员或成员")
			return
		}
		if input.Role != nil && id == actor.ID {
			fail(w, 400, "不能修改当前登录账户的角色")
			return
		}
		tx, err := a.db.Begin(r.Context())
		if err != nil {
			fail(w, 500, "更新用户失败")
			return
		}
		defer tx.Rollback(r.Context())
		var targetUsername, targetRole string
		err = tx.QueryRow(r.Context(), "SELECT username,role FROM users WHERE id=$1 FOR UPDATE", id).Scan(&targetUsername, &targetRole)
		if err != nil {
			if isNotFound(err) {
				fail(w, 404, "用户不存在")
			} else {
				fail(w, 500, "更新用户失败")
			}
			return
		}
		if input.Role != nil {
			nextRole := *input.Role
			if targetRole == "admin" && nextRole == "member" {
				var adminCount int
				if err = tx.QueryRow(r.Context(), "SELECT COUNT(*) FROM (SELECT id FROM users WHERE role='admin' FOR UPDATE) admins").Scan(&adminCount); err != nil {
					fail(w, 500, "更新用户失败")
					return
				}
				if adminCount <= 1 {
					fail(w, 400, "至少需保留一位管理员账户")
					return
				}
			}
			// 升级为管理员时同步解除停用，避免出现无法在界面重新启用的停用管理员。
			if nextRole == "admin" {
				if _, err = tx.Exec(r.Context(), "UPDATE users SET role='admin',disabled=false WHERE id=$1", id); err != nil {
					fail(w, 500, "更新用户失败")
					return
				}
			} else {
				if _, err = tx.Exec(r.Context(), "UPDATE users SET role='member' WHERE id=$1", id); err != nil {
					fail(w, 500, "更新用户失败")
					return
				}
			}
			targetRole = nextRole
		}
		if input.Disabled != nil {
			if targetRole != "member" {
				fail(w, 400, "用户不存在或属于受保护的管理员账户")
				return
			}
			if _, err = tx.Exec(r.Context(), "UPDATE users SET disabled=$1,sso_cookies=CASE WHEN $1 THEN NULL ELSE sso_cookies END WHERE id=$2 AND role='member'", *input.Disabled, id); err != nil {
				fail(w, 500, "更新用户失败")
				return
			}
			if *input.Disabled {
				if _, err = tx.Exec(r.Context(), "DELETE FROM access_tokens WHERE user_id=$1", id); err != nil {
					fail(w, 500, "撤销令牌失败")
					return
				}
			}
		}
		if err = tx.Commit(r.Context()); err != nil {
			fail(w, 500, "更新用户失败")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "configuredAdmin": a.admins[targetUsername]})
		return
	}
	rows, err := a.db.Query(r.Context(), "SELECT id,username,role,disabled FROM users ORDER BY id")
	if err != nil {
		fail(w, 500, "读取用户失败")
		return
	}
	defer rows.Close()
	type userItem struct {
		User
		ConfiguredAdmin bool `json:"configuredAdmin,omitempty"`
	}
	items := []userItem{}
	for rows.Next() {
		var u User
		if err = rows.Scan(&u.ID, &u.Username, &u.Role, &u.Disabled); err != nil {
			fail(w, 500, "读取用户失败")
			return
		}
		items = append(items, userItem{User: u, ConfiguredAdmin: a.admins[u.Username]})
	}
	if rows.Err() != nil {
		fail(w, 500, "读取用户失败")
		return
	}
	writeJSON(w, 200, items)
}

func (a *App) static(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		fail(w, 404, "接口不存在")
		return
	}
	if r.Method != "GET" && r.Method != "HEAD" {
		w.WriteHeader(405)
		return
	}
	path := filepath.Join(a.webDist, filepath.FromSlash(strings.TrimPrefix(filepath.Clean("/"+r.URL.Path), "/")))
	if stat, err := os.Stat(path); err != nil || stat.IsDir() {
		path = filepath.Join(a.webDist, "index.html")
	}
	if _, err := os.Stat(path); err != nil {
		fail(w, 503, "前端尚未构建，请先在 web 目录运行 npm run build")
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, path)
}
