package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func unsetTestEnv(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		t.Setenv(k, "")
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInitEnvPreservesSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := initEnv(path); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = initEnv(path); err == nil {
		t.Fatal("不应覆盖已有配置")
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("原有配置被修改")
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0600 {
		t.Fatal("配置文件权限不安全")
	}
	if !strings.Contains(string(before), "ENCRYPTION_KEY=") || !strings.Contains(string(before), "SSO_SECRET_SALT=\nPUBLIC_URL=\n") || !strings.Contains(string(before), "ADMIN_USERNAME=\n") || strings.Contains(string(before), "ADMIN_PASSWORD=") {
		t.Fatal("初始化配置不完整")
	}
}

func TestLoadConfigFileDefaultMode(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	unsetTestEnv(t, "TEST_CFG_DEFAULT")

	if err := loadConfigFile("", false); err != nil {
		t.Fatalf("默认未配置 .env 时应忽略缺失: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("TEST_CFG_DEFAULT=loaded\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadConfigFile("", false); err != nil {
		t.Fatalf("加载当前目录 .env 失败: %v", err)
	}
	if got := os.Getenv("TEST_CFG_DEFAULT"); got != "loaded" {
		t.Fatalf("期望 TEST_CFG_DEFAULT=loaded，实际=%q", got)
	}
}

func TestLoadConfigFileExplicitAndPrecedence(t *testing.T) {
	unsetTestEnv(t, "TEST_CFG_BOM", "TEST_CFG_DOUBLE", "TEST_CFG_SINGLE", "TEST_CFG_EQUALS", "TEST_CFG_PRESET")
	t.Setenv("TEST_CFG_PRESET", "from_env")

	path := filepath.Join(t.TempDir(), "prod.env")
	content := "\uFEFFTEST_CFG_BOM=ok\n\n# 注释行\nTEST_CFG_DOUBLE=\"quoted=val\"\nTEST_CFG_SINGLE='single_val'\nTEST_CFG_EQUALS=postgres://u:p@h/db?sslmode=disable\nTEST_CFG_PRESET=from_file\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadConfigFile(path, true); err != nil {
		t.Fatalf("加载指定配置文件失败: %v", err)
	}

	cases := map[string]string{
		"TEST_CFG_BOM":    "ok",
		"TEST_CFG_DOUBLE": "quoted=val",
		"TEST_CFG_SINGLE": "single_val",
		"TEST_CFG_EQUALS": "postgres://u:p@h/db?sslmode=disable",
		"TEST_CFG_PRESET": "from_env",
	}
	for k, want := range cases {
		if got := os.Getenv(k); got != want {
			t.Fatalf("%s 期望 %q，实际 %q", k, want, got)
		}
	}
}

func TestLoadConfigFileErrors(t *testing.T) {
	if err := loadConfigFile("", true); err == nil || !strings.Contains(err.Error(), "不能为空") {
		t.Fatalf("空路径应报错，实际=%v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing.env")
	if err := loadConfigFile(missing, true); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("缺失文件应返回 os.ErrNotExist，实际=%v", err)
	}

	noEq := filepath.Join(t.TempDir(), "bad1.env")
	if err := os.WriteFile(noEq, []byte("# ok\nINVALID_LINE\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadConfigFile(noEq, true); err == nil || !strings.Contains(err.Error(), "第 2 行") {
		t.Fatalf("缺少等号行应报错并含行号，实际=%v", err)
	}

	emptyKey := filepath.Join(t.TempDir(), "bad2.env")
	if err := os.WriteFile(emptyKey, []byte("OK=1\n\n=onlyvalue\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := loadConfigFile(emptyKey, true); err == nil || !strings.Contains(err.Error(), "第 3 行") {
		t.Fatalf("空键名行应报错并含行号，实际=%v", err)
	}
}
