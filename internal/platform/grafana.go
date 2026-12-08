package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const grafanaSchema = `
CREATE TABLE IF NOT EXISTS grafana_connections (
 id BIGSERIAL PRIMARY KEY,
 name TEXT UNIQUE NOT NULL,
 base_url TEXT NOT NULL,
 auth_type TEXT NOT NULL CHECK(auth_type IN ('bearer','basic','cookie')),
 credentials BYTEA NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- 已有部署的认证方式约束不含 none，启动时重建为最新取值。
ALTER TABLE grafana_connections DROP CONSTRAINT IF EXISTS grafana_connections_auth_type_check;
ALTER TABLE grafana_connections ADD CONSTRAINT grafana_connections_auth_type_check CHECK(auth_type IN ('none','bearer','basic','cookie'));
`

type GrafanaConfig struct {
	ConnectionID int64  `json:"connectionId"`
	FromRequired bool   `json:"fromRequired"`
	DefaultFrom  string `json:"defaultFrom,omitempty"`
	ToRequired   bool   `json:"toRequired"`
	DefaultTo    string `json:"defaultTo,omitempty"`
	// MaxResultKiB 为结果中行数据的大小上限，0 表示默认 128 KiB；超过时按比例裁掉各查询末尾的行。
	MaxResultKiB int `json:"maxResultKiB,omitempty"`
	// MaxRawMiB 为读取 Grafana 原始响应的上限，0 表示默认 2 MiB；超过时整次调用失败。
	MaxRawMiB int            `json:"maxRawMiB,omitempty"`
	Queries   []GrafanaQuery `json:"queries"`
}

type GrafanaQuery struct {
	RefID            string         `json:"refId"`
	Description      string         `json:"description,omitempty"`
	DatasourceUID    string         `json:"datasourceUid"`
	DatasourceType   string         `json:"datasourceType"`
	DatasourceName   string         `json:"datasourceName,omitempty"`
	DataType         string         `json:"dataType,omitempty"`
	Expr             string         `json:"expr"`
	QueryMode        string         `json:"queryMode,omitempty"`
	MaxDataPoints    int            `json:"maxDataPoints,omitempty"`
	Interval         string         `json:"interval,omitempty"`
	MaxLines         int            `json:"maxLines,omitempty"`
	TimeField        string         `json:"timeField,omitempty"`
	MaxPoints        int            `json:"maxPoints,omitempty"`
	IncludeSeries    bool           `json:"includeSeries,omitempty"`
	ChangePointRatio *float64       `json:"changePointRatio,omitempty"`
	MaxChangePoints  *int           `json:"maxChangePoints,omitempty"`
	LogProcessors    []LogProcessor `json:"logProcessors,omitempty"`
	// ES 聚合统计（queryMode = count）：按字段分组（逗号分隔，可含 {{变量}}）与每组条数，Interval 非空时再按时间分桶。
	GroupBy   string `json:"groupBy,omitempty"`
	GroupSize int    `json:"groupSize,omitempty"`
}

func (q GrafanaQuery) resolvedDataType() string {
	switch strings.ToLower(strings.TrimSpace(q.DataType)) {
	case "metrics":
		return "metrics"
	case "logs":
		return "logs"
	default:
		return defaultGrafanaDataType(q.DatasourceType)
	}
}

// effectiveMaxLines 返回该查询生效的最大返回条数：未填或 0 时使用默认值。
func (q GrafanaQuery) effectiveMaxLines() int {
	if q.MaxLines > 0 {
		return q.MaxLines
	}
	return grafanaDefaultMaxLines
}

// supportsMaxLines 表示该查询可使用「最大返回条数」和内置占位符 {{maxLines}}。
func (q GrafanaQuery) supportsMaxLines() bool {
	return !q.esAggregation() && (q.resolvedDataType() == "logs" || slices.Contains(grafanaSpecOf(q.DatasourceType).Options, "maxLines"))
}

// missingMaxLinesExpr 表示该查询是协议无独立 maxLines 字段的 SQL 日志查询，且语句中未写 {{maxLines}}。
func (q GrafanaQuery) missingMaxLinesExpr() bool {
	return grafanaSpecOf(q.DatasourceType).RequireMaxLinesExpr && q.resolvedDataType() == "logs" && !exprUsesUnquotedVar(q.Expr, q.DatasourceType, "maxLines")
}

// exprWithMaxLines 在调用时为未写 {{maxLines}} 的 SQL 日志查询末尾追加 LIMIT {{maxLines}}，保存的语句不变。
func (q GrafanaQuery) exprWithMaxLines() string {
	if !q.missingMaxLinesExpr() || !sqlAutoLimit(q.DatasourceType) {
		return q.Expr
	}
	// 另起一行追加，末尾行注释不会吞掉 LIMIT。
	return strings.TrimRight(q.Expr, "; \t\r\n") + "\nLIMIT {{maxLines}}"
}

type GrafanaConnection struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	BaseURL   string    `json:"baseUrl"`
	AuthType  string    `json:"authType"`
	Username  string    `json:"username,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type GrafanaDatasource struct {
	UID       string `json:"uid"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	IsDefault bool   `json:"isDefault,omitempty"`
}

type grafanaCredentials struct {
	Token    string `json:"token,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Cookie   string `json:"cookie,omitempty"`
}

type grafanaConnectionRecord struct {
	GrafanaConnection
	Credentials grafanaCredentials
}

type grafanaConnectionInput struct {
	Name     string `json:"name"`
	BaseURL  string `json:"baseUrl"`
	AuthType string `json:"authType"`
	Token    string `json:"token,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Cookie   string `json:"cookie,omitempty"`
}

var (
	grafanaRefIDPattern  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,31}$`)
	grafanaVarPattern    = regexp.MustCompile(`\{\{([A-Za-z_][A-Za-z0-9_.-]{0,127})\}\}`)
	grafanaEmptyVarCheck = regexp.MustCompile(`\{\{\s*\}\}`)
)

func normalizeGrafanaBaseURL(raw string) (string, string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(trimmed)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || len(trimmed) > 2048 {
		return "", "", fmt.Errorf("请输入不含账号信息、查询串或片段的完整 Grafana HTTP/HTTPS 地址")
	}
	origin := u.Scheme + "://" + strings.ToLower(u.Host)
	return trimmed, origin, nil
}

func validateGrafanaConnection(input grafanaConnectionInput, existing *grafanaCredentials) (string, string, string, grafanaCredentials, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" || len(name) > 80 {
		return "", "", "", grafanaCredentials{}, fmt.Errorf("连接名称不能为空且不超过 80 字节")
	}
	baseURL, origin, err := normalizeGrafanaBaseURL(input.BaseURL)
	if err != nil {
		return "", "", "", grafanaCredentials{}, err
	}
	var creds grafanaCredentials
	switch input.AuthType {
	case "bearer":
		token := strings.TrimSpace(input.Token)
		if token == "" && existing != nil {
			token = existing.Token
		}
		if token == "" || len(token) > 8192 || strings.ContainsAny(token, "\r\n") {
			return "", "", "", grafanaCredentials{}, fmt.Errorf("请填写有效的 Grafana Token（不能包含换行）")
		}
		creds.Token = token
	case "basic":
		username := strings.TrimSpace(input.Username)
		password := input.Password
		if username == "" && existing != nil {
			username = existing.Username
		}
		if password == "" && existing != nil {
			password = existing.Password
		}
		if username == "" || password == "" || len(username) > 256 || len(password) > 8192 || strings.ContainsAny(username+password, "\r\n") {
			return "", "", "", grafanaCredentials{}, fmt.Errorf("请填写有效的 Basic Auth 用户名与密码（不能包含换行）")
		}
		creds.Username = username
		creds.Password = password
	case "cookie":
		cookie := strings.TrimSpace(input.Cookie)
		if cookie == "" && existing != nil {
			cookie = existing.Cookie
		}
		if cookie == "" || len(cookie) > 16384 || strings.ContainsAny(cookie, "\r\n") {
			return "", "", "", grafanaCredentials{}, fmt.Errorf("请填写有效的 Grafana Cookie（不能包含换行）")
		}
		creds.Cookie = cookie
	case "none":
	default:
		return "", "", "", grafanaCredentials{}, fmt.Errorf("认证方式仅支持 none（无认证）、bearer、basic 或 cookie")
	}
	return name, baseURL, origin, creds, nil
}

func applyGrafanaAuth(req *http.Request, authType string, creds grafanaCredentials) error {
	switch authType {
	case "bearer":
		if creds.Token == "" {
			return fmt.Errorf("Grafana 连接缺少 Token 凭据")
		}
		req.Header.Set("Authorization", "Bearer "+creds.Token)
	case "basic":
		if creds.Username == "" || creds.Password == "" {
			return fmt.Errorf("Grafana 连接缺少 Basic Auth 凭据")
		}
		req.SetBasicAuth(creds.Username, creds.Password)
	case "cookie":
		if creds.Cookie == "" {
			return fmt.Errorf("Grafana 连接缺少 Cookie 凭据")
		}
		req.Header.Set("Cookie", creds.Cookie)
	case "none":
	default:
		return fmt.Errorf("不支持的 Grafana 认证方式")
	}
	return nil
}

func (a *App) getGrafanaConnection(ctx context.Context, id int64) (grafanaConnectionRecord, error) {
	var rec grafanaConnectionRecord
	var sealed []byte
	err := a.db.QueryRow(ctx, `SELECT id,name,base_url,auth_type,credentials,created_at,updated_at FROM grafana_connections WHERE id=$1`, id).
		Scan(&rec.ID, &rec.Name, &rec.BaseURL, &rec.AuthType, &sealed, &rec.CreatedAt, &rec.UpdatedAt)
	if err != nil {
		return rec, err
	}
	plain, err := a.unseal(sealed)
	if err != nil {
		return rec, fmt.Errorf("无法解密 Grafana 连接凭据，请确认密钥未变更")
	}
	if err := json.Unmarshal(plain, &rec.Credentials); err != nil {
		return rec, fmt.Errorf("Grafana 连接凭据数据损坏")
	}
	if rec.AuthType == "basic" {
		rec.Username = rec.Credentials.Username
	}
	return rec, nil
}

func (a *App) listGrafanaConnections(ctx context.Context, includeUsername bool) ([]GrafanaConnection, error) {
	rows, err := a.db.Query(ctx, `SELECT id,name,base_url,auth_type,credentials,created_at,updated_at FROM grafana_connections ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []GrafanaConnection{}
	for rows.Next() {
		var item GrafanaConnection
		var sealed []byte
		if err := rows.Scan(&item.ID, &item.Name, &item.BaseURL, &item.AuthType, &sealed, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		if includeUsername && item.AuthType == "basic" {
			if plain, err := a.unseal(sealed); err == nil {
				var creds grafanaCredentials
				if json.Unmarshal(plain, &creds) == nil {
					item.Username = creds.Username
				}
			}
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (a *App) checkGrafanaConnectionExists(ctx context.Context, d Definition) error {
	if !d.isGrafana() {
		return nil
	}
	var exists bool
	if err := a.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM grafana_connections WHERE id=$1)", d.Grafana.ConnectionID).Scan(&exists); err != nil {
		return fmt.Errorf("无法确认 Grafana 连接，请重试")
	}
	if !exists {
		return fmt.Errorf("所选 Grafana 连接不存在或已被删除")
	}
	return nil
}

func (a *App) toolsUsingGrafanaConnection(ctx context.Context, connID int64) ([]string, error) {
	rows, err := a.db.Query(ctx, "SELECT definition FROM tools ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		def, err := a.decrypt(data)
		if err != nil {
			continue
		}
		if def.isGrafana() && def.Grafana != nil && def.Grafana.ConnectionID == connID {
			names = append(names, def.Name)
		}
	}
	return names, rows.Err()
}

func (a *App) fetchGrafanaDatasources(ctx context.Context, conn grafanaConnectionRecord) ([]GrafanaDatasource, error) {
	baseURL, origin, err := normalizeGrafanaBaseURL(conn.BaseURL)
	if err != nil {
		return nil, err
	}
	if !a.originAllowed(origin) {
		return nil, fmt.Errorf("该 Grafana 地址未获准访问，请联系管理员配置 UPSTREAM_ORIGINS")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, "GET", baseURL+"/api/datasources", nil)
	if err != nil {
		return nil, fmt.Errorf("无法构造 Grafana 数据源请求")
	}
	req.Header.Set("Accept", "application/json")
	if err := applyGrafanaAuth(req, conn.AuthType, conn.Credentials); err != nil {
		return nil, err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		if reqCtx.Err() != nil {
			return nil, fmt.Errorf("连接 Grafana 超时")
		}
		return nil, fmt.Errorf("无法连接 Grafana，请检查地址与网络连通性")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取 Grafana 响应失败")
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("Grafana 数据源响应超过 2 MiB 限制")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 240 {
			msg = msg[:240] + "…"
		}
		if msg == "" {
			return nil, fmt.Errorf("Grafana 返回 HTTP %d，请检查地址和认证凭据", resp.StatusCode)
		}
		return nil, fmt.Errorf("Grafana 返回 HTTP %d：%s", resp.StatusCode, msg)
	}
	var raw []struct {
		UID       string `json:"uid"`
		Name      string `json:"name"`
		Type      string `json:"type"`
		IsDefault bool   `json:"isDefault"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("Grafana 数据源列表响应格式无效，请检查地址和认证凭据")
	}
	list := make([]GrafanaDatasource, 0, len(raw))
	for _, item := range raw {
		if item.UID == "" || item.Type == "" {
			continue
		}
		list = append(list, GrafanaDatasource{
			UID:       item.UID,
			Name:      item.Name,
			Type:      item.Type,
			IsDefault: item.IsDefault,
		})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].IsDefault != list[j].IsDefault {
			return list[i].IsDefault
		}
		return strings.ToLower(list[i].Name) < strings.ToLower(list[j].Name)
	})
	return list, nil
}

func (a *App) grafanaConnections(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	if r.Method == "GET" {
		items, err := a.listGrafanaConnections(r.Context(), u.Role == "admin")
		if err != nil {
			fail(w, 500, "读取 Grafana 连接失败")
			return
		}
		writeJSON(w, 200, items)
		return
	}
	if u.Role != "admin" {
		fail(w, 403, "仅管理员可管理 Grafana 连接")
		return
	}
	var input grafanaConnectionInput
	if !decode(w, r, &input) {
		return
	}
	name, baseURL, origin, creds, err := validateGrafanaConnection(input, nil)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if !a.originAllowed(origin) {
		fail(w, 400, "该 Grafana 地址尚未获准访问，请先配置 UPSTREAM_ORIGINS")
		return
	}
	rawCreds, err := json.Marshal(creds)
	if err != nil {
		fail(w, 500, "凭据编码失败")
		return
	}
	sealed, err := a.seal(rawCreds)
	if err != nil {
		fail(w, 500, "凭据加密失败")
		return
	}
	var item GrafanaConnection
	err = a.db.QueryRow(r.Context(),
		`INSERT INTO grafana_connections(name,base_url,auth_type,credentials) VALUES($1,$2,$3,$4)
		 RETURNING id,name,base_url,auth_type,created_at,updated_at`,
		name, baseURL, input.AuthType, sealed).
		Scan(&item.ID, &item.Name, &item.BaseURL, &item.AuthType, &item.CreatedAt, &item.UpdatedAt)
	if err != nil {
		if isDuplicate(err) {
			fail(w, 409, "已存在同名的 Grafana 连接")
		} else {
			fail(w, 500, "保存 Grafana 连接失败")
		}
		return
	}
	if item.AuthType == "basic" {
		item.Username = creds.Username
	}
	writeJSON(w, 201, item)
}

func (a *App) grafanaConnection(w http.ResponseWriter, r *http.Request) {
	if currentUser(r).Role != "admin" {
		fail(w, 403, "仅管理员可管理 Grafana 连接")
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if r.Method == "DELETE" {
		refs, err := a.toolsUsingGrafanaConnection(r.Context(), id)
		if err != nil {
			fail(w, 500, "检查连接引用失败")
			return
		}
		if len(refs) > 0 {
			preview := refs
			if len(preview) > 3 {
				preview = preview[:3]
			}
			fail(w, 409, fmt.Sprintf("该连接正在被 %d 个工具使用（如 %s），请先修改或删除相关工具", len(refs), strings.Join(preview, "、")))
			return
		}
		tag, err := a.db.Exec(r.Context(), "DELETE FROM grafana_connections WHERE id=$1", id)
		if err != nil {
			fail(w, 500, "删除连接失败")
			return
		}
		if tag.RowsAffected() == 0 {
			fail(w, 404, "Grafana 连接不存在")
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	existing, err := a.getGrafanaConnection(r.Context(), id)
	if err != nil {
		if isNotFound(err) {
			fail(w, 404, "Grafana 连接不存在")
		} else {
			fail(w, 500, "读取 Grafana 连接失败")
		}
		return
	}
	var input grafanaConnectionInput
	if !decode(w, r, &input) {
		return
	}
	var keep *grafanaCredentials
	if input.AuthType == existing.AuthType {
		keep = &existing.Credentials
	}
	name, baseURL, origin, creds, err := validateGrafanaConnection(input, keep)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	if !a.originAllowed(origin) {
		fail(w, 400, "该 Grafana 地址尚未获准访问，请先配置 UPSTREAM_ORIGINS")
		return
	}
	rawCreds, err := json.Marshal(creds)
	if err != nil {
		fail(w, 500, "凭据编码失败")
		return
	}
	sealed, err := a.seal(rawCreds)
	if err != nil {
		fail(w, 500, "凭据加密失败")
		return
	}
	var item GrafanaConnection
	err = a.db.QueryRow(r.Context(),
		`UPDATE grafana_connections SET name=$1,base_url=$2,auth_type=$3,credentials=$4,updated_at=now() WHERE id=$5
		 RETURNING id,name,base_url,auth_type,created_at,updated_at`,
		name, baseURL, input.AuthType, sealed, id).
		Scan(&item.ID, &item.Name, &item.BaseURL, &item.AuthType, &item.CreatedAt, &item.UpdatedAt)
	if err != nil {
		if isDuplicate(err) {
			fail(w, 409, "已存在同名的 Grafana 连接")
		} else {
			fail(w, 500, "更新 Grafana 连接失败")
		}
		return
	}
	if item.AuthType == "basic" {
		item.Username = creds.Username
	}
	writeJSON(w, 200, item)
}

func (a *App) testGrafanaConnection(w http.ResponseWriter, r *http.Request) {
	if currentUser(r).Role != "admin" {
		fail(w, 403, "仅管理员可测试 Grafana 连接")
		return
	}
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	conn, err := a.getGrafanaConnection(r.Context(), id)
	if err != nil {
		if isNotFound(err) {
			fail(w, 404, "Grafana 连接不存在")
		} else {
			fail(w, 500, "读取 Grafana 连接失败")
		}
		return
	}
	ds, err := a.fetchGrafanaDatasources(r.Context(), conn)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "datasourceCount": len(ds)})
}

func (a *App) grafanaDatasources(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	conn, err := a.getGrafanaConnection(r.Context(), id)
	if err != nil {
		if isNotFound(err) {
			fail(w, 404, "Grafana 连接不存在")
		} else {
			fail(w, 500, "读取 Grafana 连接失败")
		}
		return
	}
	ds, err := a.fetchGrafanaDatasources(r.Context(), conn)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, ds)
}

func (d Definition) validateGrafana() error {
	if d.Grafana == nil {
		return fmt.Errorf("请填写 Grafana 查询配置")
	}
	if d.Grafana.ConnectionID < 1 {
		return fmt.Errorf("请选择 Grafana 连接")
	}
	if !d.Grafana.FromRequired && strings.TrimSpace(d.Grafana.DefaultFrom) == "" {
		return fmt.Errorf("开始时间（from）设为选填时，请填写默认开始时间（如 now-1h）")
	}
	if !d.Grafana.ToRequired && strings.TrimSpace(d.Grafana.DefaultTo) == "" {
		return fmt.Errorf("结束时间（to）设为选填时，请填写默认结束时间（如 now）")
	}
	if len(d.Grafana.DefaultFrom) > 128 || len(d.Grafana.DefaultTo) > 128 {
		return fmt.Errorf("默认时间值长度不能超过 128 字节")
	}
	if d.Grafana.MaxResultKiB < 0 || d.Grafana.MaxResultKiB > maxResponseBytes>>10 {
		return fmt.Errorf("结果大小上限须在 0–%d KiB 之间", maxResponseBytes>>10)
	}
	if d.Grafana.MaxRawMiB < 0 || d.Grafana.MaxRawMiB > grafanaMaxRawMiB {
		return fmt.Errorf("原始响应上限须在 0–%d MiB 之间", grafanaMaxRawMiB)
	}
	if len(d.Grafana.Queries) == 0 || len(d.Grafana.Queries) > 20 {
		return fmt.Errorf("请配置 1–20 条查询语句")
	}

	seen := map[string]bool{}
	paramByName := map[string]Parameter{}
	for _, p := range d.Parameters {
		lower := strings.ToLower(p.Name)
		if !parameterName.MatchString(p.Name) || seen[lower] {
			return fmt.Errorf("参数名称无效或重复：%s", p.Name)
		}
		if lower == "from" || lower == "to" || lower == "maxlines" {
			return fmt.Errorf("from、to 和 maxLines 为内置参数，请勿重复添加到参数表")
		}
		seen[lower] = true
		if len(p.Value) > 32768 || len(p.Description) > 2000 {
			return fmt.Errorf("参数内容过长：%s", p.Name)
		}
		switch p.Type {
		case "string", "boolean", "integer", "number", "array":
		case "object":
			return fmt.Errorf("Grafana 查询语句占位符参数不支持对象类型：%s", p.Name)
		default:
			return fmt.Errorf("参数类型无效：%s", p.Name)
		}
		if p.NonEmpty && p.Fixed {
			return fmt.Errorf("仅客户端填写的参数可设置非空：%s", p.Name)
		}
		if p.QueryFilter && p.Fixed {
			return fmt.Errorf("仅客户端填写的参数可设为筛选参数：%s", p.Name)
		}
		if err := p.validateEnum(); err != nil {
			return err
		}
		if p.In != "" && p.In != "query" {
			return fmt.Errorf("Grafana 查询参数位置无效：%s", p.Name)
		}
		if p.Fixed {
			v, err := fixedValue(p)
			if err != nil {
				return err
			}
			if p.Type == "array" {
				if _, err := grafanaArrayItems(p.Name, v); err != nil {
					return err
				}
			}
		}
		paramByName[p.Name] = p
	}

	refSeen := map[string]bool{}
	usedParams := map[string]bool{}
	for i, q := range d.Grafana.Queries {
		refID := strings.TrimSpace(q.RefID)
		if !grafanaRefIDPattern.MatchString(refID) || refSeen[strings.ToLower(refID)] {
			return fmt.Errorf("第 %d 条查询的标识（RefID）无效或重复：%s", i+1, q.RefID)
		}
		refSeen[strings.ToLower(refID)] = true
		if strings.TrimSpace(q.DatasourceUID) == "" || strings.TrimSpace(q.DatasourceType) == "" {
			return fmt.Errorf("查询 %s 请选择有效的数据源", refID)
		}
		if utf8.RuneCountInString(q.Description) > 200 {
			return fmt.Errorf("查询 %s 的说明不能超过 200 个字符", refID)
		}
		if dt := strings.ToLower(strings.TrimSpace(q.DataType)); dt != "" && dt != "metrics" && dt != "logs" {
			return fmt.Errorf("查询 %s 的数据类型仅支持 metrics 或 logs", refID)
		}
		if len(q.LogProcessors) > 0 {
			if q.resolvedDataType() != "logs" {
				return fmt.Errorf("查询 %s 仅 logs 数据类型支持配置日志处理器", refID)
			}
			if err := validateLogProcessors("查询 "+refID, q.LogProcessors); err != nil {
				return err
			}
		}
		if err := validateMetricsAnalysisConfig(refID, q); err != nil {
			return err
		}
		if strings.TrimSpace(q.Expr) == "" || len(q.Expr) > 32768 {
			return fmt.Errorf("查询 %s 请输入不超过 32768 字节的查询语句", refID)
		}
		if q.MaxDataPoints < 0 || q.MaxDataPoints > 100000 {
			return fmt.Errorf("查询 %s 的最大点数须在 0–100000 之间", refID)
		}
		if q.MaxLines < 0 || q.MaxLines > 10000 {
			return fmt.Errorf("查询 %s 的最大条数须在 0–10000 之间", refID)
		}
		if len(q.Interval) > 64 || len(q.TimeField) > 128 {
			return fmt.Errorf("查询 %s 的步长或时间字段配置过长", refID)
		}
		if grafanaEmptyVarCheck.MatchString(q.Expr) {
			return fmt.Errorf("查询 %s 包含空占位符 {{}}", refID)
		}
		scanned := q.Expr
		if q.esAggregation() {
			if len(q.GroupBy) > 512 || q.GroupSize < 0 || q.GroupSize > 500 {
				return fmt.Errorf("查询 %s 的分组字段不能超过 512 字节，每组条数须在 0–500 之间", refID)
			}
			if len(strings.Split(q.GroupBy, ",")) > 5 {
				return fmt.Errorf("查询 %s 最多按 5 个字段分组", refID)
			}
			for _, part := range strings.Split(q.GroupBy, ",") {
				part = strings.TrimSpace(part)
				if part != "" && !grafanaVarPattern.MatchString(part) && !esFieldName.MatchString(part) {
					return fmt.Errorf("查询 %s 的分组字段无效：%s", refID, part)
				}
			}
			if strings.TrimSpace(q.GroupBy) == "" && q.Interval == "" {
				return fmt.Errorf("查询 %s 的聚合统计请填写分组字段或时间分桶间隔", refID)
			}
			scanned += " " + q.GroupBy
		}
		for _, m := range grafanaVarPattern.FindAllStringSubmatch(scanned, -1) {
			name := m[1]
			if name == "from" || name == "to" {
				continue
			}
			if strings.EqualFold(name, "maxLines") {
				if name != "maxLines" {
					return fmt.Errorf("查询 %s 的内置条数占位符请写作 {{maxLines}}（注意大小写）", refID)
				}
				if !q.supportsMaxLines() {
					return fmt.Errorf("查询 %s 仅日志查询支持内置占位符 {{maxLines}}", refID)
				}
				continue
			}
			if _, ok := paramByName[name]; !ok {
				return fmt.Errorf("查询 %s 引用了未配置的参数占位符：%s", refID, name)
			}
			usedParams[name] = true
		}
		if q.missingMaxLinesExpr() {
			if !sqlAutoLimit(q.DatasourceType) {
				return fmt.Errorf("查询 %s 的数据源无法自动追加 LIMIT，请在查询语句中使用 {{maxLines}} 限制返回条数（如 TOP {{maxLines}}、FETCH FIRST {{maxLines}} ROWS ONLY）", refID)
			}
			if sqlTrailingLimit.MatchString(q.Expr) {
				return fmt.Errorf("查询 %s 末尾已有 LIMIT，系统会按最大返回条数自动追加；请删除该 LIMIT 或改写为 LIMIT {{maxLines}}", refID)
			}
		}
		if err := checkGrafanaArrayPlacement(q, paramByName); err != nil {
			return err
		}
	}
	for _, p := range d.Parameters {
		if !usedParams[p.Name] {
			return fmt.Errorf("参数 %s 未在任何查询语句的 {{%s}} 占位符中使用", p.Name, p.Name)
		}
	}
	if d.Approval != nil {
		return fmt.Errorf("Grafana 查询工具不支持开启调用审批")
	}
	return validateOutputFields(d.OutputFields)
}

func (d Definition) grafanaInputSchema() map[string]any {
	properties := map[string]any{}
	required := []string{}
	fromDesc := "查询开始时间，支持相对时间（如 now-1h）、ISO8601 或 Unix 毫秒时间戳"
	if d.Grafana != nil && !d.Grafana.FromRequired && strings.TrimSpace(d.Grafana.DefaultFrom) != "" {
		fromDesc += "。不传时默认：" + strings.TrimSpace(d.Grafana.DefaultFrom)
	}
	fromSchema := map[string]any{"type": "string", "description": fromDesc}
	if d.Grafana != nil && d.Grafana.FromRequired {
		fromSchema["pattern"] = `\S`
		required = append(required, "from")
	} else if d.Grafana != nil && strings.TrimSpace(d.Grafana.DefaultFrom) != "" {
		fromSchema["default"] = strings.TrimSpace(d.Grafana.DefaultFrom)
	}
	properties["from"] = fromSchema

	toDesc := "查询结束时间，支持相对时间（如 now）、ISO8601 或 Unix 毫秒时间戳"
	if d.Grafana != nil && !d.Grafana.ToRequired && strings.TrimSpace(d.Grafana.DefaultTo) != "" {
		toDesc += "。不传时默认：" + strings.TrimSpace(d.Grafana.DefaultTo)
	}
	toSchema := map[string]any{"type": "string", "description": toDesc}
	if d.Grafana != nil && d.Grafana.ToRequired {
		toSchema["pattern"] = `\S`
		required = append(required, "to")
	} else if d.Grafana != nil && strings.TrimSpace(d.Grafana.DefaultTo) != "" {
		toSchema["default"] = strings.TrimSpace(d.Grafana.DefaultTo)
	}
	properties["to"] = toSchema

	for _, p := range d.Parameters {
		if p.Fixed {
			continue
		}
		schema := p.schema()
		if p.Type == "array" {
			// Grafana 数组参数只接受字符串元素（在正则匹配中展开），上限与调用时校验一致。
			schema["items"] = map[string]any{"type": "string"}
			schema["maxItems"] = grafanaMaxArrayItems
		}
		properties[p.Name] = schema
		if p.requiresValue() {
			required = append(required, p.Name)
		}
	}
	schema := map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	if filters := d.queryFilterNames(); len(filters) > 0 {
		schema["description"] = queryFilterMessage(filters)
	}
	return schema
}

// clientTimeArg 判断 from/to 是否由客户端传入（而非使用工具配置的默认值）。
func clientTimeArg(args map[string]any, name string) bool {
	s, ok := args[name].(string)
	return ok && strings.TrimSpace(s) != ""
}

func resolveGrafanaTimeArg(name string, required bool, defaultVal string, args map[string]any) (string, error) {
	raw, exists := args[name]
	if exists {
		s, ok := raw.(string)
		if !ok {
			return "", fmt.Errorf("参数 %s 的类型应为 string", name)
		}
		s = strings.TrimSpace(s)
		if s != "" {
			return s, nil
		}
	}
	if required {
		return "", fmt.Errorf("缺少必填时间参数：%s", name)
	}
	def := strings.TrimSpace(defaultVal)
	if def == "" {
		return "", fmt.Errorf("缺少时间参数 %s 且未配置默认值", name)
	}
	return def, nil
}

func (d Definition) buildGrafanaRequest(conn grafanaConnectionRecord, args map[string]any) (*http.Request, string, string, error) {
	if err := d.Validate(); err != nil {
		return nil, "", "", err
	}
	baseURL, _, err := normalizeGrafanaBaseURL(conn.BaseURL)
	if err != nil {
		return nil, "", "", err
	}
	dynamic := map[string]Parameter{}
	for _, p := range d.Parameters {
		if !p.Fixed {
			dynamic[p.Name] = p
		}
	}
	for name := range args {
		if name == "from" || name == "to" {
			continue
		}
		if _, ok := dynamic[name]; !ok {
			return nil, "", "", fmt.Errorf("不允许传入未知或固定参数：%s", name)
		}
	}
	resolvedFrom, err := resolveGrafanaTimeArg("from", d.Grafana.FromRequired, d.Grafana.DefaultFrom, args)
	if err != nil {
		return nil, "", "", err
	}
	resolvedTo, err := resolveGrafanaTimeArg("to", d.Grafana.ToRequired, d.Grafana.DefaultTo, args)
	if err != nil {
		return nil, "", "", err
	}

	filters := d.queryFilterNames()
	values := map[string]grafanaRenderValue{
		"from": {text: resolvedFrom, trusted: !clientTimeArg(args, "from")},
		"to":   {text: resolvedTo, trusted: !clientTimeArg(args, "to")},
	}
	filled := map[string]bool{"from": true, "to": true}
	for _, p := range d.Parameters {
		value, exists := args[p.Name]
		if p.Fixed {
			value, _ = fixedValue(p)
		} else if exists {
			if !validType(value, p.Type) {
				if p.Type == "integer" {
					return nil, "", "", fmt.Errorf("参数 %s 应为安全范围内的整数；超过 ±9007199254740991 的 ID 请使用字符串类型", p.Name)
				}
				return nil, "", "", fmt.Errorf("参数 %s 的类型应为 %s", p.Name, p.Type)
			}
			optionalFilter := p.QueryFilter && !p.requiresValue()
			if optionalFilter && !hasQueryFilterValue(value) {
				exists = false
			}
			if p.NonEmpty {
				if s, ok := value.(string); ok && strings.TrimSpace(s) == "" {
					return nil, "", "", fmt.Errorf("参数 %s 不能为空白", p.Name)
				}
			}
		}
		if p.Type == "array" && (p.Fixed || exists) {
			items, err := grafanaArrayItems(p.Name, value)
			if err != nil {
				return nil, "", "", err
			}
			if len(items) > 0 {
				values[p.Name] = grafanaRenderValue{list: items, isList: true, trusted: true}
				filled[p.Name] = true
				continue
			}
			// 空数组视为未填写：必填时报缺参，选填时按未填处理（可选片段 [[...]] 会被删除）。
			exists = false
			if p.Fixed {
				values[p.Name] = grafanaRenderValue{trusted: true}
				continue
			}
		}
		if !p.Fixed && !exists {
			if p.NonEmpty {
				return nil, "", "", fmt.Errorf("参数 %s 不能为空", p.Name)
			}
			if p.requiresValue() {
				return nil, "", "", fmt.Errorf("缺少必填参数：%s", p.Name)
			}
			values[p.Name] = grafanaRenderValue{trusted: true}
			continue
		}
		if !p.Fixed && !p.enumAllows(value) {
			return nil, "", "", p.enumError()
		}
		text := valueText(value)
		// 枚举值来自工具配置，与固定值一样可信。
		values[p.Name] = grafanaRenderValue{text: text, trusted: p.Fixed || len(p.Enum) > 0}
		filled[p.Name] = strings.TrimSpace(text) != ""
	}
	if len(filters) > 0 && !slices.ContainsFunc(filters, func(name string) bool {
		return hasQueryFilterValue(args[name])
	}) {
		return nil, "", "", fmt.Errorf("%s", queryFilterMessage(filters))
	}

	queries := make([]map[string]any, 0, len(d.Grafana.Queries))
	for _, q := range d.Grafana.Queries {
		qValues := maps.Clone(values)
		qFilled := maps.Clone(filled)
		if q.supportsMaxLines() {
			qValues["maxLines"] = grafanaRenderValue{text: strconv.Itoa(q.effectiveMaxLines()), trusted: true}
			qFilled["maxLines"] = true
		}
		rendered, err := renderGrafanaExpr(resolveOptionalSegments(q.exprWithMaxLines(), qFilled), q.DatasourceType, q.RefID, qValues)
		if err != nil {
			return nil, "", "", err
		}
		var groupBy []string
		if q.esAggregation() {
			if groupBy, err = renderESGroupBy(q, qValues); err != nil {
				return nil, "", "", err
			}
		}
		queries = append(queries, buildGrafanaQueryPayload(q, rendered, groupBy))
	}
	payload, err := json.Marshal(map[string]any{
		"from":    resolvedFrom,
		"to":      resolvedTo,
		"queries": queries,
	})
	if err != nil {
		return nil, "", "", fmt.Errorf("构造 Grafana 查询请求失败")
	}
	req, err := http.NewRequest("POST", baseURL+"/api/ds/query", bytes.NewReader(payload))
	if err != nil {
		return nil, "", "", fmt.Errorf("无法创建 Grafana 请求")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if err := applyGrafanaAuth(req, conn.AuthType, conn.Credentials); err != nil {
		return nil, "", "", err
	}
	return req, resolvedFrom, resolvedTo, nil
}

type grafanaDSResponse struct {
	Results map[string]grafanaRefResult `json:"results"`
}

type grafanaRefResult struct {
	Status int            `json:"status"`
	Error  string         `json:"error"`
	Frames []grafanaFrame `json:"frames"`
}

type grafanaFrame struct {
	Schema struct {
		Name   string `json:"name"`
		RefID  string `json:"refId"`
		Fields []struct {
			Name   string            `json:"name"`
			Type   string            `json:"type"`
			Labels map[string]string `json:"labels"`
		} `json:"fields"`
		Meta struct {
			Notices []struct {
				Severity string `json:"severity"`
				Text     string `json:"text"`
			} `json:"notices"`
		} `json:"meta"`
	} `json:"schema"`
	Data struct {
		Values [][]any `json:"values"`
	} `json:"data"`
}

type formattedGrafanaResponse struct {
	From    string                           `json:"from"`
	To      string                           `json:"to"`
	Results map[string]formattedGrafanaEntry `json:"results"`
}

type formattedGrafanaEntry struct {
	Description string                 `json:"description,omitempty"`
	DataType    string                 `json:"dataType,omitempty"`
	Status      int                    `json:"status,omitempty"`
	Error       string                 `json:"error,omitempty"`
	Truncated   bool                   `json:"truncated,omitempty"`
	Hint        string                 `json:"hint,omitempty"`
	Frames      []formattedGrafanaItem `json:"frames"`
	rowsCapped  bool
	sizeCapped  bool
}

type formattedGrafanaItem struct {
	Name          string                `json:"name,omitempty"`
	Labels        map[string]string     `json:"labels,omitempty"`
	Notices       []string              `json:"notices,omitempty"`
	RowCount      *int                  `json:"rowCount,omitempty"`
	Rows          *[]map[string]any     `json:"rows,omitempty"`
	TotalPoints   *int                  `json:"totalPoints,omitempty"`
	SampledPoints *int                  `json:"sampledPoints,omitempty"`
	Stats         *MetricsStats         `json:"stats,omitempty"`
	ChangePoints  *[]MetricsChangePoint `json:"changePoints,omitempty"`
	Series        *[][2]any             `json:"series,omitempty"`
}

func formatGrafanaValue(fieldType string, v any) any {
	if fieldType != "time" || v == nil {
		return v
	}
	switch n := v.(type) {
	case json.Number:
		if ms, err := n.Int64(); err == nil {
			return time.UnixMilli(ms).In(metricsTimeZone).Format(time.RFC3339Nano)
		}
	case float64:
		return time.UnixMilli(int64(n)).In(metricsTimeZone).Format(time.RFC3339Nano)
	}
	return v
}

const (
	grafanaDefaultMaxLines     = 100
	grafanaDefaultMaxResultKiB = 128
	grafanaMaxRawMiB           = 16
	grafanaTruncateAdvice      = "，请缩小时间范围、增加过滤条件，或改用聚合查询统计总量"
	maxFieldRunesWhenTrimming  = 2048
	minFieldRunesFloor         = 128
)

// truncateLongText 按 rune 截断超长文本，保留前 70% 与后 30%（适合异常堆栈保留开头错误与末尾根因）。
func truncateLongText(s string, maxRunes int) (string, bool) {
	if maxRunes < 32 {
		maxRunes = 32
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s, false
	}
	head := maxRunes * 7 / 10
	tail := maxRunes - head
	omitted := len(runes) - head - tail
	return fmt.Sprintf("%s\n...[已省略 %d 字符]...\n%s", string(runes[:head]), omitted, string(runes[len(runes)-tail:])), true
}

func truncateRowStrings(row map[string]any, maxRunes int) (map[string]any, bool) {
	changed := false
	out := make(map[string]any, len(row))
	for k, v := range row {
		if s, ok := v.(string); ok {
			if next, trimmed := truncateLongText(s, maxRunes); trimmed {
				out[k] = next
				changed = true
				continue
			}
		}
		out[k] = v
	}
	return out, changed
}

func truncateAnyStrings(v any, maxRunes int) (any, bool) {
	switch node := v.(type) {
	case string:
		return truncateLongText(node, maxRunes)
	case []any:
		changed := false
		out := make([]any, len(node))
		for i, item := range node {
			next, trimmed := truncateAnyStrings(item, maxRunes)
			if trimmed {
				changed = true
			}
			out[i] = next
		}
		return out, changed
	case map[string]any:
		changed := false
		out := make(map[string]any, len(node))
		for k, item := range node {
			next, trimmed := truncateAnyStrings(item, maxRunes)
			if trimmed {
				changed = true
			}
			out[k] = next
		}
		return out, changed
	default:
		return v, false
	}
}

// rowsCapped 判断日志查询的原始行数是否达到配置的条数上限（达到即视为可能被截断）。
func (q GrafanaQuery) rowsCapped(rawRows int) bool {
	if q.resolvedDataType() != "logs" || q.esAggregation() {
		return false
	}
	return rawRows >= q.effectiveMaxLines()
}

func (e *formattedGrafanaEntry) markTruncated() {
	e.Truncated = true
	switch {
	case e.rowsCapped && e.sizeCapped:
		e.Hint = "结果条数和大小均已达上限" + grafanaTruncateAdvice
	case e.sizeCapped:
		e.Hint = "结果大小已达上限" + grafanaTruncateAdvice
	default:
		e.Hint = "结果条数已达上限" + grafanaTruncateAdvice
	}
}

// trimGrafanaRows 在各帧行数据合计超过 limit 字节时优先截断超长字段并按比例裁掉末尾的行；
// 哪怕单条就超限也至少保底保留 1 行（逐级缩短字符串字段），绝不把非空日志裁成 0 行。时序帧已由 LTTB 限点，不计入也不裁剪。
func trimGrafanaRows(out *formattedGrafanaResponse, limit int) {
	calcTotal := func() int {
		total := 0
		for _, entry := range out.Results {
			for _, f := range entry.Frames {
				if f.Rows != nil {
					b, _ := json.Marshal(*f.Rows)
					total += len(b)
				}
			}
		}
		return total
	}
	shrinkFields := func(maxRunes int) bool {
		anyChanged := false
		for ref, entry := range out.Results {
			entryChanged := false
			for i := range entry.Frames {
				f := &entry.Frames[i]
				if f.Rows == nil || len(*f.Rows) == 0 {
					continue
				}
				for rIdx, row := range *f.Rows {
					if next, trimmed := truncateRowStrings(row, maxRunes); trimmed {
						(*f.Rows)[rIdx] = next
						entryChanged, anyChanged = true, true
					}
				}
			}
			if entryChanged {
				entry.sizeCapped = true
				entry.markTruncated()
				out.Results[ref] = entry
			}
		}
		return anyChanged
	}

	if calcTotal() <= limit {
		return
	}
	// 先截断超长的异常堆栈/JSON 字符串字段，避免单行过长把整份结果拖垮。
	shrinkFields(maxFieldRunesWhenTrimming)

	runeFloor := maxFieldRunesWhenTrimming
	for {
		total := calcTotal()
		if total <= limit {
			return
		}
		ratio := float64(limit) / float64(total) * 0.9
		cut := false
		for ref, entry := range out.Results {
			for i := range entry.Frames {
				f := &entry.Frames[i]
				if f.Rows == nil || len(*f.Rows) <= 1 {
					continue
				}
				n := len(*f.Rows)
				keep := max(1, min(int(float64(n)*ratio), n-1))
				*f.Rows = (*f.Rows)[:keep]
				if f.RowCount != nil {
					*f.RowCount = keep
				}
				entry.sizeCapped, cut = true, true
			}
			if entry.sizeCapped {
				entry.markTruncated()
			}
			out.Results[ref] = entry
		}
		if cut {
			continue
		}
		// 所有非空帧均已保底只剩 1 行但仍超限：逐步缩减字符串字段长度，直到下限。
		if runeFloor <= minFieldRunesFloor {
			return
		}
		runeFloor = max(minFieldRunesFloor, runeFloor/2)
		if !shrinkFields(runeFloor) && runeFloor <= minFieldRunesFloor {
			return
		}
	}
}

// grafanaHints 汇总各查询的截断提示，供调试页置顶显示，并在输出字段映射丢掉结果里的 hint 时另行带给客户端。
func grafanaHints(formatted []byte) string {
	var parsed struct {
		Results map[string]struct {
			Hint string `json:"hint"`
		} `json:"results"`
	}
	if json.Unmarshal(formatted, &parsed) != nil {
		return ""
	}
	var lines []string
	for ref, entry := range parsed.Results {
		if entry.Hint != "" {
			lines = append(lines, "查询 "+ref+"："+entry.Hint)
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func formatGrafanaResponse(from, to string, queries []GrafanaQuery, maxResultKiB int, raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed grafanaDSResponse
	if err := dec.Decode(&parsed); err != nil || parsed.Results == nil {
		return raw, nil
	}
	queryByRef := make(map[string]GrafanaQuery, len(queries))
	queryByRefLower := make(map[string]GrafanaQuery, len(queries))
	for _, q := range queries {
		ref := strings.TrimSpace(q.RefID)
		if ref == "" {
			continue
		}
		queryByRef[ref] = q
		queryByRefLower[strings.ToLower(ref)] = q
	}
	out := formattedGrafanaResponse{
		From:    from,
		To:      to,
		Results: make(map[string]formattedGrafanaEntry, len(parsed.Results)),
	}
	for refID, res := range parsed.Results {
		q, found := queryByRef[refID]
		if !found {
			q, found = queryByRefLower[strings.ToLower(refID)]
		}
		dt, desc := "", ""
		if found {
			dt, desc = q.resolvedDataType(), q.Description
		}
		entry := formattedGrafanaEntry{
			Description: desc,
			DataType:    dt,
			Status:      res.Status,
			Error:       res.Error,
			Frames:      make([]formattedGrafanaItem, 0, len(res.Frames)),
		}
		rawRows := 0
		for _, frame := range res.Frames {
			var notices []string
			for _, notice := range frame.Schema.Meta.Notices {
				if strings.TrimSpace(notice.Text) != "" {
					notices = append(notices, notice.Text)
				}
			}
			// 即时查询每条序列只有一个点，降采样与突变检测没有意义，直接按原始行返回。
			if found && dt == "metrics" && q.QueryMode != "instant" {
				if tsItems, ok := buildTimeSeriesItems(frame, notices, q); ok {
					entry.Frames = append(entry.Frames, tsItems...)
					continue
				}
			}
			fields := frame.Schema.Fields
			cols := frame.Data.Values
			rowCount := 0
			for _, col := range cols {
				if len(col) > rowCount {
					rowCount = len(col)
				}
			}
			names := make([]string, len(fields))
			used := map[string]int{}
			mergedLabels := map[string]string{}
			for i, f := range fields {
				base := f.Name
				if base == "" {
					base = fmt.Sprintf("col_%d", i+1)
				}
				used[base]++
				if used[base] > 1 {
					names[i] = fmt.Sprintf("%s_%d", base, used[base])
				} else {
					names[i] = base
				}
				for k, v := range f.Labels {
					mergedLabels[k] = v
				}
			}
			rawRows += rowCount
			rows := make([]map[string]any, 0, rowCount)
			for r := 0; r < rowCount; r++ {
				row := make(map[string]any, len(fields))
				for c, f := range fields {
					var val any
					if c < len(cols) && r < len(cols[c]) {
						val = formatGrafanaValue(f.Type, cols[c][r])
					}
					row[names[c]] = val
				}
				rows = append(rows, row)
			}
			if found && dt == "logs" && len(q.LogProcessors) > 0 {
				rows = applyLogProcessorsToRows(rows, q.LogProcessors)
			}
			finalRowCount := len(rows)
			item := formattedGrafanaItem{
				Name:     frame.Schema.Name,
				Notices:  notices,
				RowCount: &finalRowCount,
				Rows:     &rows,
			}
			if len(mergedLabels) > 0 {
				item.Labels = mergedLabels
			}
			entry.Frames = append(entry.Frames, item)
		}
		if found && q.rowsCapped(rawRows) {
			entry.rowsCapped = true
			entry.markTruncated()
		}
		out.Results[refID] = entry
	}
	if maxResultKiB == 0 {
		maxResultKiB = grafanaDefaultMaxResultKiB
	}
	if maxResultKiB > 0 {
		trimGrafanaRows(&out, maxResultKiB<<10)
	}
	return json.Marshal(out)
}

const grafanaMaxArrayItems = 50

// grafanaArrayItems 校验数组参数：元素须为非空字符串（去掉首尾空白），最多 grafanaMaxArrayItems 个。
func grafanaArrayItems(name string, value any) ([]string, error) {
	raw, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("参数 %s 的类型应为 array", name)
	}
	if len(raw) > grafanaMaxArrayItems {
		return nil, fmt.Errorf("参数 %s 最多包含 %d 个值", name, grafanaMaxArrayItems)
	}
	items := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		s = strings.TrimSpace(s)
		if !ok || s == "" || len(s) > 256 {
			return nil, fmt.Errorf("参数 %s 的每个值都须为 1–256 字节的非空字符串", name)
		}
		items = append(items, s)
	}
	return items, nil
}

// checkGrafanaArrayPlacement 在保存时用调用时的同一个渲染器空跑一遍，确认数组参数只出现在正则匹配的引号内。
func checkGrafanaArrayPlacement(q GrafanaQuery, params map[string]Parameter) error {
	values := map[string]grafanaRenderValue{"from": {text: "x", trusted: true}, "to": {text: "x", trusted: true}}
	filled := map[string]bool{"from": true, "to": true}
	if q.supportsMaxLines() {
		values["maxLines"] = grafanaRenderValue{text: "100", trusted: true}
		filled["maxLines"] = true
	}
	hasArray := false
	for name, p := range params {
		filled[name] = true
		if p.Type == "array" {
			values[name] = grafanaRenderValue{list: []string{"x"}, isList: true}
			hasArray = true
		} else {
			values[name] = grafanaRenderValue{text: "x", trusted: true}
		}
	}
	if !hasArray {
		return nil
	}
	if _, err := renderGrafanaExpr(resolveOptionalSegments(q.Expr, filled), q.DatasourceType, q.RefID, values); err != nil {
		return err
	}
	if q.esAggregation() {
		if _, err := renderESGroupBy(q, values); err != nil {
			return err
		}
	}
	return nil
}
