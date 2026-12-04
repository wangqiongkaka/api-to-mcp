package platform

import (
	"context"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
)

type userKey struct{}

const ssoLoginURL = "https://s.sysop.yy.com/login.html"

var ssoCookieNames = []string{"sysop_privilege_user_name", "sysop_privilege_user_id", "sysop_privilege_idcode"}

func validSSOIdentity(value string) bool {
	return value != "" && len(value) <= 512 && utf8.ValidString(value) &&
		strings.TrimSpace(value) == value && !strings.Contains(value, "|") &&
		!strings.ContainsFunc(value, unicode.IsControl)
}

func (a *App) ssoIdentity(r *http.Request) (string, string, bool) {
	values := make([]string, 3)
	for i, name := range ssoCookieNames {
		cookie, err := r.Cookie(name)
		if err != nil || len(cookie.Value) > 2048 {
			return "", "", false
		}
		values[i], err = url.QueryUnescape(cookie.Value)
		if err != nil {
			return "", "", false
		}
	}
	if a.ssoSecretSalt == "" || !validSSOIdentity(values[0]) || !validSSOIdentity(values[1]) {
		return "", "", false
	}
	expected := ssoSignature(values[0], values[1], a.ssoSecretSalt)
	return values[0], values[1], subtle.ConstantTimeCompare([]byte(expected), []byte(values[2])) == 1
}

// ssoSignature 计算 sysop_privilege_idcode；YY SSO 协议要求 SHA-1 大写十六进制，不能替换为其他摘要算法。
func ssoSignature(username, userID, salt string) string {
	sum := sha1.Sum([]byte(username + "|" + userID + salt))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

func (a *App) loginURL(r *http.Request) string {
	callback := a.publicURL + "/"
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		// 只保留请求的相对路径，回调的源始终来自受信配置。
		callback = a.publicURL + r.URL.RequestURI()
	}
	return ssoLoginURL + "?" + url.Values{"callback": {callback}}.Encode()
}

func (a *App) unauthorized(w http.ResponseWriter, r *http.Request) {
	loginURL := a.loginURL(r)
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.EqualFold(r.Header.Get("X-Requested-With"), "XMLHttpRequest") || strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"authenticated": false, "error": "unauthorized", "loginUrl": loginURL})
		return
	}
	http.Redirect(w, r, loginURL, http.StatusFound)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]string{"error": message})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeLimited(w, r, v, 256<<10)
}

func decodeLimited(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		fail(w, 400, "请求 JSON 格式无效或包含未支持的字段")
		return false
	}
	if err := d.Decode(new(any)); err != io.EOF {
		fail(w, 400, "请求只能包含一个 JSON 对象")
		return false
	}
	return true
}

func currentUser(r *http.Request) User { return r.Context().Value(userKey{}).(User) }

func (a *App) requireUser(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		username, userID, valid := a.ssoIdentity(r)
		if !valid {
			a.unauthorized(w, r)
			return
		}
		var u User
		var sealed []byte
		err := a.db.QueryRow(r.Context(), `SELECT id,username,role,disabled,COALESCE(sso_user_id,''),sso_cookies FROM users WHERE username=$1`, username).
			Scan(&u.ID, &u.Username, &u.Role, &u.Disabled, &u.UserID, &sealed)
		if isNotFound(err) || (err == nil && u.UserID == "") {
			// 首次按同名关联；绑定后不允许其他 SSO 用户 ID 接管原账号。
			err = a.db.QueryRow(r.Context(), `INSERT INTO users(username,sso_user_id,role) VALUES($1,$2,'member')
    ON CONFLICT(username) DO UPDATE SET sso_user_id=EXCLUDED.sso_user_id
    WHERE users.sso_user_id IS NULL OR users.sso_user_id=EXCLUDED.sso_user_id
    RETURNING id,username,role,disabled,sso_user_id,sso_cookies`, username, userID).
				Scan(&u.ID, &u.Username, &u.Role, &u.Disabled, &u.UserID, &sealed)
		}
		if isNotFound(err) || isDuplicate(err) || (err == nil && u.UserID != userID) {
			fail(w, 403, "SSO 身份与已关联账号不一致，请联系管理员")
			return
		}
		if err != nil {
			fail(w, 503, "身份验证暂时不可用")
			return
		}
		if u.Disabled {
			fail(w, 403, "账号已被停用，请联系管理员")
			return
		}
		var cookies []string
		for _, name := range ssoCookieNames {
			cookie, _ := r.Cookie(name) // ssoIdentity 已校验三个 Cookie。
			cookies = append(cookies, cookie.String())
		}
		u.ssoCookies = strings.Join(cookies, "; ")
		stored, decryptErr := a.unseal(sealed)
		if decryptErr != nil || string(stored) != u.ssoCookies {
			sealed, err = a.seal([]byte(u.ssoCookies))
			if err != nil {
				fail(w, 503, "保存 SSO 登录凭据失败")
				return
			}
			tag, err := a.db.Exec(r.Context(), "UPDATE users SET sso_cookies=$1 WHERE id=$2 AND sso_user_id=$3 AND NOT disabled", sealed, u.ID, u.UserID)
			if err != nil {
				fail(w, 503, "保存 SSO 登录凭据失败")
				return
			}
			if tag.RowsAffected() == 0 {
				fail(w, 403, "账户状态已变更，请重新登录")
				return
			}
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
	}
}

// callerSSOCookies 为网页请求使用本次凭据；MCP 和审批按调用者读取最新的加密凭据。
func (a *App) callerSSOCookies(ctx context.Context, caller User) ([]*http.Cookie, error) {
	missing := errors.New("缺少有效的 SSO 登录凭据，请重新登录并访问工作台更新 Cookie")
	header := caller.ssoCookies
	if header == "" {
		if caller.ID <= 0 || caller.UserID == "" {
			return nil, missing
		}
		var sealed []byte
		err := a.db.QueryRow(ctx, "SELECT sso_cookies FROM users WHERE id=$1 AND username=$2 AND sso_user_id=$3 AND NOT disabled", caller.ID, caller.Username, caller.UserID).Scan(&sealed)
		if isNotFound(err) || (err == nil && len(sealed) == 0) {
			return nil, missing
		}
		if err != nil {
			return nil, errors.New("读取 SSO 登录凭据失败，请稍后重试")
		}
		plain, err := a.unseal(sealed)
		if err != nil {
			return nil, missing
		}
		header = string(plain)
	}
	r := &http.Request{Header: http.Header{"Cookie": []string{header}}}
	username, userID, valid := a.ssoIdentity(r)
	if !valid || username != caller.Username || userID != caller.UserID {
		return nil, missing
	}
	var cookies []*http.Cookie
	for _, name := range ssoCookieNames {
		cookie, _ := r.Cookie(name)
		cookies = append(cookies, cookie)
	}
	return cookies, nil
}

func (a *App) userMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, struct {
		User
		Authenticated bool `json:"authenticated"`
	}{currentUser(r), true})
}

func isDuplicate(err error) bool {
	var p *pgconn.PgError
	return errors.As(err, &p) && p.Code == "23505"
}

func checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && strings.EqualFold(u.Host, r.Host)
}
