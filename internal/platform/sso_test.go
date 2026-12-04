package platform

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ssoCookies(username, userID, salt string) []*http.Cookie {
	sum := sha1.Sum([]byte(username + "|" + userID + salt))
	return []*http.Cookie{
		{Name: "sysop_privilege_user_name", Value: url.QueryEscape(username), Path: "/"},
		{Name: "sysop_privilege_user_id", Value: url.QueryEscape(userID), Path: "/"},
		{Name: "sysop_privilege_idcode", Value: strings.ToUpper(hex.EncodeToString(sum[:])), Path: "/"},
	}
}

func setSSOCookies(t *testing.T, client *http.Client, address, username, userID, salt string) {
	t.Helper()
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	client.Jar.SetCookies(u, ssoCookies(username, userID, salt))
}

func loginSSO(t *testing.T, client *http.Client, address, username, userID, salt string, out *User) {
	t.Helper()
	setSSOCookies(t, client, address, username, userID, salt)
	var identity struct {
		User
		Authenticated bool `json:"authenticated"`
	}
	if code := jsonRequest(t, client, "GET", address+"/api/user/me", nil, &identity); code != 200 || !identity.Authenticated {
		t.Fatalf("SSO 登录失败：%d", code)
	}
	if out != nil {
		*out = identity.User
	}
}

func TestSSOIdentity(t *testing.T) {
	a := &App{ssoSecretSalt: "test-salt"}
	tests := []struct {
		name   string
		mutate func([]*http.Cookie) []*http.Cookie
		valid  bool
	}{
		{"正常签名", func(c []*http.Cookie) []*http.Cookie { return c }, true},
		{"缺少用户名", func(c []*http.Cookie) []*http.Cookie { return c[1:] }, false},
		{"缺少用户ID", func(c []*http.Cookie) []*http.Cookie { return []*http.Cookie{c[0], c[2]} }, false},
		{"缺少签名", func(c []*http.Cookie) []*http.Cookie { return c[:2] }, false},
		{"用户名被篡改", func(c []*http.Cookie) []*http.Cookie { c[0].Value = "bob"; return c }, false},
		{"用户ID被篡改", func(c []*http.Cookie) []*http.Cookie { c[1].Value = "999"; return c }, false},
		{"空签名", func(c []*http.Cookie) []*http.Cookie { c[2].Value = ""; return c }, false},
		{"小写签名", func(c []*http.Cookie) []*http.Cookie { c[2].Value = strings.ToLower(c[2].Value); return c }, false},
		{"错误盐值", func(c []*http.Cookie) []*http.Cookie { return ssoCookies("alice", "12345", "wrong-salt") }, false},
		{"中文用户名", func(c []*http.Cookie) []*http.Cookie { return ssoCookies("张三", "12345", "test-salt") }, true},
		{"特殊字符用户名", func(c []*http.Cookie) []*http.Cookie {
			return ssoCookies("alice+ops@example.com", "12345", "test-salt")
		}, true},
		{"空用户名", func(c []*http.Cookie) []*http.Cookie { return ssoCookies("", "12345", "test-salt") }, false},
		{"分隔符歧义", func(c []*http.Cookie) []*http.Cookie { return ssoCookies("alice|ops", "12345", "test-salt") }, false},
		{"控制字符", func(c []*http.Cookie) []*http.Cookie { return ssoCookies("alice\n", "12345", "test-salt") }, false},
		{"空用户ID", func(c []*http.Cookie) []*http.Cookie { return ssoCookies("alice", "", "test-salt") }, false},
		{"编码无效", func(c []*http.Cookie) []*http.Cookie { c[0].Value = "%GG"; return c }, false},
		{"过长Cookie", func(c []*http.Cookie) []*http.Cookie { c[0].Value = strings.Repeat("a", 2049); return c }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/", nil)
			for _, c := range tt.mutate(ssoCookies("alice", "12345", "test-salt")) {
				r.AddCookie(c)
			}
			_, _, valid := a.ssoIdentity(r)
			if valid != tt.valid {
				t.Fatalf("签名判定=%v，期望=%v", valid, tt.valid)
			}
		})
	}
	r := httptest.NewRequest("GET", "/", nil)
	for _, c := range ssoCookies("alice", "12345", "") {
		r.AddCookie(c)
	}
	if _, _, valid := (&App{}).ssoIdentity(r); valid {
		t.Fatal("未配置盐值仍可通过认证")
	}
}

func TestSSORequestProtection(t *testing.T) {
	dist := t.TempDir()
	if err := os.Mkdir(filepath.Join(dist, "assets"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"index.html", "favicon.ico", "assets/app.js"} {
		if err := os.WriteFile(filepath.Join(dist, path), []byte("static"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a := &App{ssoSecretSalt: "test-salt", publicURL: "https://workbench.yy.com", webDist: dist}
	handler := a.Handler()
	for _, tc := range []struct {
		path, header, value string
		code                int
	}{
		{"/editor?x=a%26b", "", "", 302},
		{"//evil.example/path", "", "", 302},
		{"/api/user/me", "", "", 401},
		{"/api/tools", "", "", 401},
		{"/editor", "Accept", "application/json", 401},
		{"/editor", "X-Requested-With", "XMLHttpRequest", 401},
		{"/mcp", "", "", 401},
		{"/assets/app.js", "", "", 200},
		{"/favicon.ico", "", "", 200},
		{"/actuator/health", "", "", 200},
		{"/error", "", "", 200},
	} {
		t.Run(tc.path+tc.header, func(t *testing.T) {
			r := httptest.NewRequest("GET", "https://evil.example"+tc.path, nil)
			r.Header.Set(tc.header, tc.value)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.code {
				t.Fatalf("状态=%d，期望=%d，正文=%s", w.Code, tc.code, w.Body.String())
			}
			if tc.code == 302 {
				location, err := url.Parse(w.Header().Get("Location"))
				if err != nil {
					t.Fatal(err)
				}
				callback, err := url.Parse(location.Query().Get("callback"))
				if err != nil {
					t.Fatal(err)
				}
				if location.Host != "s.sysop.yy.com" || callback.Host != "workbench.yy.com" {
					t.Fatal("回调源受请求Host影响")
				}
				if tc.path == "/editor?x=a%26b" && callback.RequestURI() != tc.path {
					t.Fatal("回调丢失路径或查询参数")
				}
			}
			if tc.code == 401 && tc.path != "/mcp" {
				var body struct {
					Authenticated bool   `json:"authenticated"`
					Error         string `json:"error"`
					LoginURL      string `json:"loginUrl"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body.Authenticated || body.Error != "unauthorized" || !strings.HasPrefix(body.LoginURL, ssoLoginURL+"?") {
					t.Fatal("未返回SSO认证信息")
				}
			}
			if tc.path == "/mcp" && w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Fatal("MCP认证被SSO替换")
			}
		})
	}
}

func TestSSOConfigRequired(t *testing.T) {
	cfg := Config{EncryptionKey: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)), AdminUsername: "admin", SSOSecretSalt: "test-salt", PublicURL: "https://workbench.yy.com"}
	for _, tc := range []struct {
		name    string
		mutate  func(*Config)
		message string
	}{
		{"盐值缺失", func(c *Config) { c.SSOSecretSalt = "" }, "SSO_SECRET_SALT"},
		{"管理员缺失", func(c *Config) { c.AdminUsername = "" }, "ADMIN_USERNAME"},
		// 仅含分隔符或空白时不能启动，否则不会产生任何可登录的管理员。
		{"管理员仅分隔符", func(c *Config) { c.AdminUsername = " , ," }, "ADMIN_USERNAME"},
		// 多个管理员中只要有一项无效就整体拒绝，避免悄悄创建无法通过 SSO 登录的管理员账户。
		{"管理员含非法项", func(c *Config) { c.AdminUsername = "admin,bad|name" }, "ADMIN_USERNAME"},
		{"地址缺失", func(c *Config) { c.PublicURL = "" }, "PUBLIC_URL"},
		{"地址带路径", func(c *Config) { c.PublicURL = "https://workbench.yy.com/path" }, "PUBLIC_URL"},
		{"地址带凭据", func(c *Config) { c.PublicURL = "https://user:pass@workbench.yy.com" }, "PUBLIC_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := cfg
			tc.mutate(&c)
			_, err := New(context.Background(), c)
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("配置未被拒绝：%v", err)
			}
		})
	}
}

func TestSSOCookieForwarding(t *testing.T) {
	d := Definition{Name: "test", Description: "测试", URL: "https://api.yy.com/x", Method: "GET", TimeoutSeconds: 1, SSOCookie: true,
		Parameters: []Parameter{{Name: "Cookie", In: "header", Type: "string", Fixed: true, Value: "lang=zh; sysop_privilege_user_name=stale; sysop_privilege_user_id=old; sysop_privilege_idcode=invalid; browser_session=stale"}}}
	for host, ok := range map[string]bool{"yy.com": true, "a.b.YY.com": true, "evilyy.com": false, "yy.com.evil.com": false} {
		d.URL = "https://" + host + "/x"
		if err := d.Validate(); (err == nil) != ok {
			t.Fatalf("%s 域名校验错误：%v", host, err)
		}
	}
	d.URL = "https://api.yy.com/x"
	a := &App{allowed: map[string]bool{"https://api.yy.com": true}, ssoSecretSalt: "test-salt"}
	caller := User{Username: "张三 a+b", UserID: "10086"}
	source := httptest.NewRequest("GET", "/", nil)
	for _, cookie := range ssoCookies(caller.Username, caller.UserID, a.ssoSecretSalt) {
		cookie.Value = strings.ReplaceAll(cookie.Value, "+", "%20")
		source.AddCookie(cookie)
	}
	source.AddCookie(&http.Cookie{Name: "browser_session", Value: "current-session"})
	source.AddCookie(&http.Cookie{Name: "sysop_login_provider", Value: "baidu"})
	source.AddCookie(&http.Cookie{Name: "baidu_sysop_access_token", Value: "current-access-token"})
	caller.ssoCookies = source.Header.Get("Cookie")
	r, _, _, err := a.prepare(context.Background(), d, caller, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 保留浏览器原始编码；重新生成会将 %20 改为 +，无法通过下面的比较。
	if name, id, valid := a.ssoIdentity(r); !valid || name != caller.Username || id != caller.UserID {
		t.Fatalf("SSO Cookie 无法通过校验：%q %q %v", name, id, valid)
	}
	if c, err := r.Cookie("lang"); err != nil || c.Value != "zh" {
		t.Fatal("固定 Cookie 被覆盖")
	}
	for _, want := range source.Cookies() {
		got, err := r.Cookie(want.Name)
		if err != nil || got.Value != want.Value {
			t.Fatalf("%s 未保留工作台当前请求的值", want.Name)
		}
	}
	if len(r.Cookies()) != 7 || !strings.HasPrefix(r.Header.Get("Cookie"), source.Header.Get("Cookie")) {
		t.Fatal("未完整保留当前 Cookie 请求头，或未替换同名旧值")
	}
	wrongUser := caller
	wrongUser.UserID = "9999"
	if _, _, _, err := a.prepare(context.Background(), d, wrongUser, nil); err == nil {
		t.Fatal("其他用户的 Cookie 被用于调用")
	}
	if _, _, _, err := a.prepare(context.Background(), d, User{Username: "old"}, nil); err == nil {
		t.Fatal("未绑定 SSO 的调用者被附带 Cookie")
	}
	d.SSOCookie = false
	d.Parameters = nil
	if r, _, _, err = a.prepare(context.Background(), d, caller, nil); err != nil || strings.Contains(r.Header.Get("Cookie"), "sysop_privilege") {
		t.Fatal("未开启时不应附带 SSO Cookie")
	}
}

func TestSSOCookieRequiresLoginCookie(t *testing.T) {
	a := &App{allowed: map[string]bool{"https://api.yy.com": true}, ssoSecretSalt: "test-salt"}
	d := Definition{Name: "test", Description: "测试", TimeoutSeconds: 1, URL: "https://api.yy.com/x", Method: "GET", SSOCookie: true}
	if _, _, _, err := a.prepare(context.Background(), d, User{Username: "alice", UserID: "1001"}, nil); err == nil {
		t.Fatal("只有账号身份、没有真实登录 Cookie 时仍生成了替代凭据")
	}
}
