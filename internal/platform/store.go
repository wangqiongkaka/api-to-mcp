package platform

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Config struct {
	DatabaseURL    string
	EncryptionKey  string
	AdminUsername  string
	SSOSecretSalt  string
	AllowedOrigins []string
	WebDist        string
	// 审批通知：飞书群自定义机器人 Webhook、可选签名密钥，以及消息中链接使用的工作台地址。
	FeishuWebhookURL    string
	FeishuWebhookSecret string
	PublicURL           string
}

type User struct {
	ID         int64  `json:"id"`
	UserID     string `json:"userId,omitempty"`
	Username   string `json:"username"`
	Role       string `json:"role"`
	Disabled   bool   `json:"disabled"`
	ssoCookies string
}

type ToolRecord struct {
	ID        int64     `json:"id"`
	OwnerID   int64     `json:"ownerId"`
	OwnerName string    `json:"ownerName"`
	Published bool      `json:"published"`
	Public    bool      `json:"public"`
	UpdatedAt time.Time `json:"updatedAt"`
	Definition
}

func (t ToolRecord) manageableBy(user User) bool {
	return t.OwnerID == user.ID || user.Role == "admin"
}

func (t ToolRecord) mcpName(userID int64) string {
	if t.OwnerID == userID {
		return t.Name
	}
	// 接口配置名称不能包含点号，公共名称不会覆盖用户自有工具。
	return fmt.Sprintf("%s.public.%d", t.Name, t.ID)
}

type App struct {
	db            *pgxpool.Pool
	cipher        cipher.AEAD
	allowed       map[string]bool
	admins        map[string]bool
	ssoSecretSalt string
	webDist       string
	client        *http.Client
	notifyClient  *http.Client
	feishuWebhook string
	feishuSecret  string
	publicURL     string
}

const schema = `
CREATE TABLE IF NOT EXISTS users (
 id BIGSERIAL PRIMARY KEY, username TEXT UNIQUE NOT NULL,
 password_hash TEXT NOT NULL, role TEXT NOT NULL CHECK(role IN ('admin','member')),
 disabled BOOLEAN NOT NULL DEFAULT false, created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE users ALTER COLUMN password_hash SET DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS sso_user_id TEXT;
ALTER TABLE users ADD COLUMN IF NOT EXISTS sso_cookies BYTEA;
CREATE UNIQUE INDEX IF NOT EXISTS users_sso_user_id_idx ON users(sso_user_id);
CREATE TABLE IF NOT EXISTS tools (
 id BIGSERIAL PRIMARY KEY, owner_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 name TEXT NOT NULL, definition BYTEA NOT NULL,
 published BOOLEAN NOT NULL DEFAULT false, updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
 UNIQUE(owner_id,name)
);
ALTER TABLE tools ADD COLUMN IF NOT EXISTS is_public BOOLEAN NOT NULL DEFAULT false;
CREATE TABLE IF NOT EXISTS access_tokens (
 id BIGSERIAL PRIMARY KEY, user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 name TEXT NOT NULL, token_hash BYTEA UNIQUE NOT NULL, prefix TEXT NOT NULL,
 created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE access_tokens ADD COLUMN IF NOT EXISTS token_enc BYTEA;
CREATE INDEX IF NOT EXISTS tools_owner_idx ON tools(owner_id);
CREATE INDEX IF NOT EXISTS access_tokens_user_idx ON access_tokens(user_id);
`

func New(ctx context.Context, cfg Config) (*App, error) {
	key, err := base64.StdEncoding.DecodeString(cfg.EncryptionKey)
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("ENCRYPTION_KEY 必须是 32 字节密钥的 Base64 编码")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, value := range cfg.AllowedOrigins {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		key, err := parseAllowedOrigin(value)
		if err != nil {
			return nil, err
		}
		allowed[key] = true
	}
	if cfg.FeishuWebhookURL != "" {
		if u, err := url.Parse(cfg.FeishuWebhookURL); err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("FEISHU_WEBHOOK_URL 必须是完整的 HTTP/HTTPS 地址")
		}
	}
	// 多个管理员用英文逗号分隔；SSO 用户名精确匹配，故逐项去除首尾空白后不再做其他归一化。
	var admins []string
	adminSet := map[string]bool{}
	for _, name := range strings.Split(cfg.AdminUsername, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if !validSSOIdentity(name) {
			return nil, fmt.Errorf("ADMIN_USERNAME 含无效项，必须填写管理员的准确 SSO 用户名")
		}
		admins = append(admins, name)
		adminSet[name] = true
	}
	if len(admins) == 0 {
		return nil, fmt.Errorf("ADMIN_USERNAME 必须填写至少一位管理员的准确 SSO 用户名")
	}
	if strings.TrimSpace(cfg.SSOSecretSalt) == "" {
		return nil, fmt.Errorf("SSO_SECRET_SALT 必须配置为 YY SSO 的真实签名盐值")
	}
	publicURL, err := url.Parse(cfg.PublicURL)
	if err != nil || publicURL.Hostname() == "" || (publicURL.Scheme != "https" && publicURL.Scheme != "http") || publicURL.User != nil || publicURL.RawQuery != "" || publicURL.Fragment != "" || strings.ContainsAny(cfg.PublicURL, "?#") || (publicURL.Path != "" && publicURL.Path != "/") {
		return nil, fmt.Errorf("PUBLIC_URL 必须是工作台的完整 HTTP/HTTPS 源地址（不能包含路径、查询或片段）")
	}
	db, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("数据库配置无效")
	}
	ok := false
	defer func() {
		if !ok {
			db.Close()
		}
	}()
	if err := db.Ping(ctx); err != nil {
		return nil, fmt.Errorf("连接 PostgreSQL 失败：%w", err)
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, schema+approvalSchema+grafanaSchema); err != nil {
		return nil, err
	}
	for _, name := range admins {
		var exists bool
		if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM users WHERE username=$1)", name).Scan(&exists); err != nil {
			return nil, err
		}
		// 已存在的同名账户提升为管理员；管理员无法在界面重新启用，故同时解除停用。
		if !exists {
			if _, err = tx.Exec(ctx, "INSERT INTO users(username,role) VALUES($1,'admin')", name); err != nil {
				return nil, err
			}
		} else if _, err = tx.Exec(ctx, "UPDATE users SET role='admin',disabled=false WHERE username=$1", name); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	a := &App{db: db, cipher: aead, allowed: allowed, admins: adminSet, ssoSecretSalt: cfg.SSOSecretSalt, webDist: cfg.WebDist,
		client: &http.Client{Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		notifyClient: &http.Client{Timeout: 10 * time.Second}, feishuWebhook: cfg.FeishuWebhookURL,
		feishuSecret: cfg.FeishuWebhookSecret, publicURL: publicURL.Scheme + "://" + publicURL.Host}
	ok = true
	return a, nil
}

func (a *App) Close() { a.client.CloseIdleConnections(); a.db.Close() }

func randomToken() string {
	return base64.RawURLEncoding.EncodeToString(randomBytes(32))
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("安全随机数生成失败")
	}
	return b
}

func hashToken(token string) []byte { sum := sha256.Sum256([]byte(token)); return sum[:] }

func (a *App) encrypt(d Definition) ([]byte, error) {
	data, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	return a.seal(data)
}

func (a *App) seal(data []byte) ([]byte, error) {
	nonce := randomBytes(a.cipher.NonceSize())
	return a.cipher.Seal(nonce, nonce, data, nil), nil
}

func (a *App) unseal(data []byte) ([]byte, error) {
	n := a.cipher.NonceSize()
	if len(data) < n {
		return nil, errors.New("加密数据损坏")
	}
	plain, err := a.cipher.Open(nil, data[:n], data[n:], nil)
	if err != nil {
		return nil, errors.New("无法解密数据，请确认密钥未变更")
	}
	return plain, nil
}

func (a *App) decrypt(data []byte) (Definition, error) {
	var d Definition
	plain, err := a.unseal(data)
	if err != nil {
		return d, errors.New("无法解密接口配置，请确认密钥未变更")
	}
	err = json.Unmarshal(plain, &d)
	return d, err
}

func (a *App) listTools(ctx context.Context, user User, publishedOnly bool) ([]ToolRecord, error) {
	rows, err := a.db.Query(ctx, `SELECT t.id,t.owner_id,u.username,t.published,t.is_public,t.updated_at,t.definition
 FROM tools t JOIN users u ON u.id=t.owner_id
 WHERE (NOT $2 OR t.published) AND ($1 OR t.owner_id=$3 OR (t.is_public AND t.published))
 ORDER BY t.published DESC,t.id DESC`, user.Role == "admin", publishedOnly, user.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tools := []ToolRecord{}
	for rows.Next() {
		var record ToolRecord
		var data []byte
		if err := rows.Scan(&record.ID, &record.OwnerID, &record.OwnerName, &record.Published, &record.Public, &record.UpdatedAt, &data); err != nil {
			return nil, err
		}
		record.Definition, err = a.decrypt(data)
		if err != nil {
			return nil, err
		}
		tools = append(tools, record)
	}
	return tools, rows.Err()
}

func (a *App) getTool(ctx context.Context, id int64, user User, allowPublic bool) (ToolRecord, error) {
	var record ToolRecord
	var data []byte
	err := a.db.QueryRow(ctx, `SELECT t.id,t.owner_id,u.username,t.published,t.is_public,t.updated_at,t.definition
 FROM tools t JOIN users u ON u.id=t.owner_id WHERE t.id=$1 AND (t.owner_id=$2 OR $3 OR ($4 AND t.is_public AND t.published))`,
		id, user.ID, user.Role == "admin", allowPublic).Scan(&record.ID, &record.OwnerID, &record.OwnerName, &record.Published, &record.Public, &record.UpdatedAt, &data)
	if err != nil {
		return record, err
	}
	record.Definition, err = a.decrypt(data)
	return record, err
}

func isNotFound(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// originKey 把源地址规范成白名单键：主机小写、去掉末尾的点、省略协议默认端口。
func originKey(scheme, host, port string) string {
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" && !(scheme == "https" && port == "443") && !(scheme == "http" && port == "80") {
		host += ":" + port
	}
	return scheme + "://" + host
}

// parseAllowedOrigin 校验 UPSTREAM_ORIGINS 的一项；* 只能作为主机最左侧整段，表示任意多级子域（不含根域本身）。
func parseAllowedOrigin(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("UPSTREAM_ORIGINS 只能包含完整的 HTTP/HTTPS 源地址：%s", value)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if strings.Contains(host, "*") {
		suffix, ok := strings.CutPrefix(host, "*.")
		// shortcut: 只要求通配后至少两级（拒绝 *.com），不识别 *.com.cn 这类公共后缀；需要时接入 publicsuffix 列表。
		if !ok || strings.Contains(suffix, "*") || !strings.Contains(suffix, ".") || slices.Contains(strings.Split(suffix, "."), "") || net.ParseIP(suffix) != nil {
			return "", fmt.Errorf("UPSTREAM_ORIGINS 的通配符只能写成 https://*.example.com 形式：%s", value)
		}
	}
	return originKey(u.Scheme, host, u.Port()), nil
}

// originAllowed 判断地址的源是否获准：精确匹配，或命中某一级父域的 *. 通配；协议与端口须一致。
func (a *App) originAllowed(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if strings.Contains(host, "*") {
		return false
	}
	if a.allowed[originKey(u.Scheme, host, u.Port())] {
		return true
	}
	if net.ParseIP(host) != nil {
		return false
	}
	for rest := host; strings.Contains(rest, "."); {
		rest = rest[strings.IndexByte(rest, '.')+1:]
		if a.allowed[originKey(u.Scheme, "*."+rest, u.Port())] {
			return true
		}
	}
	return false
}
