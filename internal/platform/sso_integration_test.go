package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func testSSOCookieCalls(t *testing.T, ctx context.Context, a *App, cfg Config, server *httptest.Server, alice, bob *http.Client, user User, session *mcp.ClientSession) {
	t.Helper()
	var calls atomic.Int32
	var unauthorized atomic.Bool
	var redirectToLogin atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if redirectToLogin.Load() {
			http.Redirect(w, r, "https://s.sysop.yy.com/login.html?callback=http%3A%2F%2Fsso-upstream.yy.com%2Fcookies", http.StatusFound)
			return
		}
		if unauthorized.Load() {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "未登录"})
			return
		}
		name, _ := r.Cookie("sysop_privilege_user_name")
		id, _ := r.Cookie("sysop_privilege_user_id")
		lang, _ := r.Cookie("lang")
		provider, _ := r.Cookie("sysop_login_provider")
		token, _ := r.Cookie("baidu_sysop_access_token")
		session, _ := r.Cookie("browser_session")
		if name == nil || provider == nil || token == nil || session == nil || provider.Value != "baidu" || token.Value != "token-"+name.Value || session.Value != "session-"+name.Value {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "缺少当前工作台的完整登录 Cookie"})
			return
		}
		if name == nil || id == nil || lang == nil {
			http.Error(w, "缺少 Cookie", 400)
			return
		}
		writeJSON(w, 200, map[string]string{"name": name.Value, "id": id.Value, "lang": lang.Value, "count": fmt.Sprint(len(r.Cookies()))})
	}))
	defer upstream.Close()
	const origin = "http://sso-upstream.yy.com"
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "sso-upstream.yy.com:80" {
			return nil, fmt.Errorf("测试拒绝连接非模拟上游")
		}
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	previousClient := a.client
	a.client = &http.Client{Transport: transport, CheckRedirect: previousClient.CheckRedirect}
	a.allowed[origin] = true
	defer func() {
		a.client.CloseIdleConnections()
		a.client = previousClient
		delete(a.allowed, origin)
	}()
	check := func(c *http.Client, method, path string, body, out any, want int) {
		t.Helper()
		if code := jsonRequest(t, c, method, server.URL+path, body, out); code != want {
			t.Fatalf("%s %s 返回 %d，预期 %d", method, path, code, want)
		}
	}
	storedCookies := func() []byte {
		t.Helper()
		var sealed []byte
		if err := a.db.QueryRow(ctx, "SELECT sso_cookies FROM users WHERE id=$1", user.ID).Scan(&sealed); err != nil {
			t.Fatal(err)
		}
		return sealed
	}
	refresh := func(rawName string) {
		t.Helper()
		u, _ := url.Parse(server.URL)
		cookies := ssoCookies(user.Username, user.UserID, cfg.SSOSecretSalt)
		cookies[0].Value = rawName
		cookies = append(cookies,
			&http.Cookie{Name: "browser_session", Value: "session-" + rawName, Path: "/"},
			&http.Cookie{Name: "sysop_login_provider", Value: "baidu", Path: "/"},
			&http.Cookie{Name: "baidu_sysop_access_token", Value: "token-" + rawName, Path: "/"})
		alice.Jar.SetCookies(u, cookies)
		var me map[string]any
		check(alice, "GET", "/api/user/me", nil, &me, 200)
		data, _ := json.Marshal(me)
		if strings.Contains(string(data), "sysop_privilege") || strings.Contains(string(data), "ssoCookies") {
			t.Fatal("用户信息向浏览器泄露了保存的凭据")
		}
	}
	defer refresh(user.Username)
	refresh("%61lice")
	sealed := storedCookies()
	plain, err := a.unseal(sealed)
	if err != nil || !bytes.Contains(plain, []byte("%61lice")) || bytes.Contains(sealed, []byte("sysop_privilege")) || !bytes.Contains(plain, []byte("browser_session")) || !bytes.Contains(plain, []byte("baidu_sysop_access_token")) {
		t.Fatal("未加密保存工作台的完整 Cookie")
	}
	check(alice, "GET", "/api/me", nil, nil, 200)
	if !bytes.Equal(sealed, storedCookies()) {
		t.Fatal("相同 Cookie 被重复写入数据库")
	}
	for _, invalid := range []struct {
		id, salt string
		status   int
	}{{"9999", cfg.SSOSecretSalt, 403}, {user.UserID, "wrong-salt", 401}} {
		request := httptest.NewRequest("GET", server.URL+"/api/user/me", nil)
		for _, cookie := range ssoCookies(user.Username, invalid.id, invalid.salt) {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		a.Handler().ServeHTTP(response, request)
		if response.Code != invalid.status || !bytes.Equal(sealed, storedCookies()) {
			t.Fatal("无效签名或身份不匹配的请求覆盖了已保存凭据")
		}
	}
	restarted, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cookies, err := restarted.callerSSOCookies(ctx, user)
	restarted.Close()
	stored := &http.Request{Header: http.Header{"Cookie": []string{cookies}}}
	name, cookieErr := stored.Cookie("sysop_privilege_user_name")
	if err != nil || cookieErr != nil || name.Value != "%61lice" {
		t.Fatal("服务重启后无法读取最新登录 Cookie")
	}
	d := Definition{Name: "ssoCookieCall", Description: "测试真实登录凭据", Method: "POST", URL: origin + "/cookies", TimeoutSeconds: 2, SSOCookie: true,
		Parameters: []Parameter{{Name: "Cookie", In: "header", Type: "string", Fixed: true, Value: "lang=zh; sysop_privilege_user_name=stale; sysop_privilege_user_id=old; sysop_privilege_idcode=invalid"}}}
	var tool ToolRecord
	check(alice, "POST", "/api/tools", d, &tool, 201)
	path := fmt.Sprintf("/api/tools/%d", tool.ID)
	defer check(alice, "DELETE", path, nil, nil, 200)
	assertResponse := func(result CallResult, rawName string) {
		t.Helper()
		var got map[string]string
		if result.StatusCode != 200 || json.Unmarshal([]byte(result.Body), &got) != nil || got["name"] != rawName || got["id"] != user.UserID || got["lang"] != "zh" || got["count"] != "7" {
			t.Fatal("上游未收到申请人的最新完整 Cookie，或同名旧值未被替换")
		}
	}
	var direct CallResult
	check(alice, "POST", path+"/call", map[string]any{"arguments": map[string]any{}}, &direct, 200)
	assertResponse(direct, "%61lice")
	check(alice, "POST", path+"/publish", map[string]bool{"published": true}, nil, 200)
	callMCP := func(wantError bool) *mcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: d.Name, Arguments: map[string]any{}})
		if err != nil || result == nil || result.IsError != wantError {
			t.Fatalf("MCP 调用结果不符合预期：%v", err)
		}
		return result
	}
	mcpResponse := func(result *mcp.CallToolResult) CallResult {
		t.Helper()
		data, err := json.Marshal(result.StructuredContent)
		var response CallResult
		if err != nil || json.Unmarshal(data, &response) != nil {
			t.Fatal("MCP 未返回接口调用结果")
		}
		return response
	}
	assertResponse(mcpResponse(callMCP(false)), "%61lice")
	// tools/list 描述应附带刷新登录链接，供大模型按响应推理引导用户更新 Cookie。
	refreshURL := a.refreshLoginURL()
	listed, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	foundSSODesc := false
	for _, tool := range listed.Tools {
		if tool.Name == d.Name && strings.Contains(tool.Description, refreshURL) {
			foundSSODesc = true
		}
	}
	if !foundSSODesc {
		t.Fatalf("tools/list 中 SSO 工具描述未包含刷新登录链接：%s", refreshURL)
	}
	refresh("%61%6cice")
	assertResponse(mcpResponse(callMCP(false)), "%61%6cice")
	for _, damaged := range [][]byte{nil, []byte("corrupted-ciphertext")} {
		if _, err := a.db.Exec(ctx, "UPDATE users SET sso_cookies=$1 WHERE id=$2", damaged, user.ID); err != nil {
			t.Fatal(err)
		}
		before := calls.Load()
		result := callMCP(true)
		errText := result.Content[0].(*mcp.TextContent).Text
		if !strings.Contains(errText, "重新登录") || !strings.Contains(errText, refreshURL) || calls.Load() != before {
			t.Fatalf("缺失或损坏凭据时未提示刷新登录链接或仍访问了上游：%s", errText)
		}
		refresh("%61%6cice")
	}
	var bobCookies []byte
	if err := a.db.QueryRow(ctx, "SELECT sso_cookies FROM users WHERE username='bob'").Scan(&bobCookies); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(ctx, "UPDATE users SET sso_cookies=$1 WHERE id=$2", bobCookies, user.ID); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	callMCP(true)
	if calls.Load() != before {
		t.Fatal("保存到错误用户名下的 Cookie 被发送给了上游")
	}
	refresh("%61%6cice")
	unauthorized.Store(true)
	before = calls.Load()
	result := callMCP(true)
	rejected := mcpResponse(result)
	if rejected.StatusCode != 401 || !strings.Contains(rejected.Body, "未登录") || !strings.Contains(rejected.Hint, "重新登录") || !strings.Contains(rejected.Hint, refreshURL) || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, rejected.Hint) || calls.Load() != before+1 {
		t.Fatal("上游 401 未保留响应、未提示刷新登录链接，或发生了自动重试")
	}
	unauthorized.Store(false)
	// 上游返回 302 跳转到登录页时，保留 Location 并在 Hint 中提供刷新登录链接；用户访问 /auth/refreshed 后更新 Cookie 并恢复调用。
	redirectToLogin.Store(true)
	before = calls.Load()
	redirectResult := callMCP(true)
	redirected := mcpResponse(redirectResult)
	redirectText := redirectResult.Content[0].(*mcp.TextContent).Text
	if redirected.StatusCode != 302 || !strings.Contains(redirected.Location, "s.sysop.yy.com/login.html") || !strings.Contains(redirectText, "Location: https://s.sysop.yy.com/login.html") || !strings.Contains(redirected.Hint, refreshURL) || calls.Load() != before+1 {
		t.Fatalf("上游 302 登录重定向未透传 Location 或未返回刷新链接：%+v text=%s", redirected, redirectText)
	}
	redirectToLogin.Store(false)
	// 模拟用户完成登录后跳回 /auth/refreshed 携带新 Cookie，落地页返回成功且自动刷新数据库 Cookie。
	u, _ := url.Parse(server.URL)
	newCookies := ssoCookies(user.Username, user.UserID, cfg.SSOSecretSalt)
	newCookies[0].Value = "ali%63e"
	newCookies = append(newCookies,
		&http.Cookie{Name: "browser_session", Value: "session-ali%63e", Path: "/"},
		&http.Cookie{Name: "sysop_login_provider", Value: "baidu", Path: "/"},
		&http.Cookie{Name: "baidu_sysop_access_token", Value: "token-ali%63e", Path: "/"})
	alice.Jar.SetCookies(u, newCookies)
	resp, err := alice.Get(server.URL + "/auth/refreshed")
	if err != nil {
		t.Fatal(err)
	}
	var pageBuf bytes.Buffer
	pageBuf.ReadFrom(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(pageBuf.String(), "SSO 登录凭据已更新") || !strings.Contains(pageBuf.String(), user.Username) {
		t.Fatalf("/auth/refreshed 落地页异常：%d %s", resp.StatusCode, pageBuf.String())
	}
	assertResponse(mcpResponse(callMCP(false)), "ali%63e")
	check(alice, "POST", path+"/publish", map[string]bool{"published": false}, nil, 200)
	d.Approval = &ApprovalRule{Approver: "user", ApproverName: "bob"}
	check(alice, "PUT", path, d, nil, 200)
	check(alice, "POST", path+"/publish", map[string]bool{"published": true}, nil, 200)
	submit := func() int64 {
		t.Helper()
		before := calls.Load()
		result := callMCP(false)
		data, _ := json.Marshal(result.StructuredContent)
		var ticket struct{ ApprovalID int64 }
		if json.Unmarshal(data, &ticket) != nil || ticket.ApprovalID == 0 || calls.Load() != before {
			t.Fatal("审批提交未返回单号，或提交时已访问上游")
		}
		return ticket.ApprovalID
	}
	decide := func(id int64) Approval {
		t.Helper()
		var item Approval
		check(bob, "POST", fmt.Sprintf("/api/approvals/%d/decision", id), map[string]bool{"approve": true}, &item, 200)
		return item
	}
	id := submit()
	refresh("al%69ce")
	item := decide(id)
	if item.Status != "executed" || item.Result == nil {
		t.Fatal("凭据更新后的待审批单未执行")
	}
	assertResponse(*item.Result, "al%69ce")
	id = submit()
	if _, err := a.db.Exec(ctx, "UPDATE users SET sso_cookies=NULL WHERE id=$1", user.ID); err != nil {
		t.Fatal(err)
	}
	before = calls.Load()
	item = decide(id)
	if item.Status != "failed" || !strings.Contains(item.Error, "重新登录") || calls.Load() != before {
		t.Fatal("审批缺少申请人凭据时未阻止执行，或使用了审批人的 Cookie")
	}
	refresh("a%6cice")
	unauthorized.Store(true)
	id = submit()
	before = calls.Load()
	item = decide(id)
	if item.Status != "upstream_error" || item.Result == nil || item.Result.StatusCode != 401 || !strings.Contains(item.Result.Hint, "重新登录") || calls.Load() != before+1 {
		t.Fatal("审批上游 401 的状态或提示不正确，或发生了重试")
	}
	unauthorized.Store(false)
	id = submit()
	item = decide(id)
	if item.Status != "executed" || item.Result == nil {
		t.Fatal("更新登录凭据后重新提交的审批未恢复执行")
	}
	assertResponse(*item.Result, "a%6cice")
}
