package platform

import "testing"

func TestOriginAllowlist(t *testing.T) {
	allowed := map[string]bool{}
	for _, value := range []string{"https://*.baidu.com", "http://*.inner.example.com:9007", "https://API.Example.com:443/", "http://10.0.0.5:9007"} {
		key, err := parseAllowedOrigin(value)
		if err != nil {
			t.Fatalf("%s: %v", value, err)
		}
		allowed[key] = true
	}
	a := &App{allowed: allowed}
	cases := map[string]bool{
		"https://api.baidu.com/v1/x":        true,
		"https://a.b.baidu.com":             true,
		"https://API.BAIDU.COM.":            true,
		"https://api.baidu.com:443":         true,
		"https://baidu.com":                 false, // 不含根域
		"https://evilbaidu.com":             false, // 标签边界
		"https://baidu.com.evil.com":        false,
		"http://api.baidu.com":              false, // 协议须一致
		"https://api.baidu.com:8443":        false, // 端口须一致
		"https://*.baidu.com":               false, // 请求地址不能自带通配
		"http://x.inner.example.com:9007/a": true,
		"http://x.inner.example.com":        false,
		"https://api.example.com/x":         true, // 默认端口归一
		"https://www.example.com":           false,
		"http://10.0.0.5:9007/a":            true,
		"http://10.0.0.6:9007":              false,
		"not a url":                         false,
	}
	for raw, want := range cases {
		if got := a.originAllowed(raw); got != want {
			t.Errorf("originAllowed(%q) = %v, want %v", raw, got, want)
		}
	}
	for _, bad := range []string{"https://*", "https://*.com", "https://a*.baidu.com", "https://*.*.baidu.com", "https://api.*.baidu.com", "https://*..baidu.com", "https://*.10.0.0.5", "*.baidu.com", "https://*.baidu.com/path"} {
		if _, err := parseAllowedOrigin(bad); err == nil {
			t.Errorf("parseAllowedOrigin(%q) 应报错", bad)
		}
	}
}
