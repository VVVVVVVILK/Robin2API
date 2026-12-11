package browserid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/camoufoxnative"
)

// TestEnsureFingerprintGeneratesThenReuses 断言账号目录没有指纹文件时生成并保存一份结构完整的指纹，再次读取时复用同一份文件且不改写它
func TestEnsureFingerprintGeneratesThenReuses(t *testing.T) {
	dir := t.TempDir()
	path := FingerprintPath(dir)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("账号目录初始不应有指纹文件: err=%v", err)
	}
	first, err := EnsureFingerprint(dir, "", "")
	if err != nil {
		t.Fatalf("生成指纹: %v", err)
	}
	generated, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("指纹文件没有保存: %v", err)
	}
	var saved struct {
		FirefoxVersion int            `json:"firefox_version"`
		Locale         string         `json:"locale"`
		Timezone       string         `json:"timezone"`
		Config         map[string]any `json:"config"`
		Rhythm         map[string]any `json:"rhythm"`
		Profile        map[string]any `json:"profile"`
	}
	if err := json.Unmarshal(generated, &saved); err != nil {
		t.Fatalf("解析指纹文件: %v", err)
	}
	if saved.FirefoxVersion != 159 || saved.Locale != "en-US" || saved.Timezone != "UTC" {
		t.Fatalf("指纹文件头 = %d %q %q，期望 159 en-US UTC", saved.FirefoxVersion, saved.Locale, saved.Timezone)
	}
	if len(saved.Config) == 0 || len(saved.Rhythm) == 0 || len(saved.Profile) == 0 {
		t.Fatalf("指纹文件缺少 config、rhythm 或 profile: config=%d rhythm=%d profile=%d", len(saved.Config), len(saved.Rhythm), len(saved.Profile))
	}
	if agent, _ := saved.Config["navigator.userAgent"].(string); !strings.Contains(agent, "Firefox/159.0") {
		t.Fatalf("指纹的 User-Agent = %q，应含 Firefox/159.0", agent)
	}
	// 顶层只有这六个字段
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(generated, &fields); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"firefox_version", "locale", "timezone", "config", "rhythm", "profile"} {
		if _, ok := fields[name]; !ok {
			t.Fatalf("指纹文件缺少顶层字段 %s", name)
		}
		delete(fields, name)
	}
	if len(fields) != 0 {
		t.Fatalf("指纹文件出现未预期的顶层字段: %v", fields)
	}

	second, err := EnsureFingerprint(dir, "", "")
	if err != nil {
		t.Fatalf("再次读取指纹: %v", err)
	}
	// 首次返回的是内存中刚生成的配置，整数与字符串列表在重新读取后是 float64 与 []any，所以按 JSON 内容比较
	firstJSON, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	secondJSON, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatalf("再次读取的指纹与首次生成的不一致:\n%s\n%s", firstJSON, secondJSON)
	}
	reused, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(generated, reused) {
		t.Fatalf("再次读取时改写了已有的指纹文件")
	}
}

// TestEnsureFingerprintKeepsSavedValues 断言已有指纹文件中的取值被原样沿用：语言与时区留空时沿用文件中的，手动改动过的字段也保留，只有显式给出不同语言时才按来源逻辑改写
func TestEnsureFingerprintKeepsSavedValues(t *testing.T) {
	dir := t.TempDir()
	path := FingerprintPath(dir)
	if _, err := EnsureFingerprint(dir, "ja-JP", "Asia/Tokyo"); err != nil {
		t.Fatal(err)
	}
	// 模拟 AIStudio2API 为该账号保存的指纹：改写硬件并发数
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	saved["config"].(map[string]any)["navigator.hardwareConcurrency"] = 3
	rewritten, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, rewritten, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	config, err := EnsureFingerprint(dir, "", "")
	if err != nil {
		t.Fatalf("读取已有指纹: %v", err)
	}
	if cores, _ := config["navigator.hardwareConcurrency"].(float64); cores != 3 {
		t.Fatalf("navigator.hardwareConcurrency = %v，期望沿用文件中的 3", config["navigator.hardwareConcurrency"])
	}
	if config["timezone"] != "Asia/Tokyo" || config["navigator.language"] != "ja-JP" {
		t.Fatalf("语言与时区 = %v %v，期望沿用文件中的 ja-JP 与 Asia/Tokyo", config["navigator.language"], config["timezone"])
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("沿用已有指纹时改写了指纹文件")
	}

	config, err = EnsureFingerprint(dir, "fr-FR", "")
	if err != nil {
		t.Fatalf("按新语言读取指纹: %v", err)
	}
	if config["navigator.language"] != "fr-FR" || config["timezone"] != "Asia/Tokyo" {
		t.Fatalf("显式给出语言后 指纹 = %v %v，期望 fr-FR 与沿用文件中的 Asia/Tokyo", config["navigator.language"], config["timezone"])
	}
	latest, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var savedLocale struct {
		Locale   string `json:"locale"`
		Timezone string `json:"timezone"`
	}
	if err := json.Unmarshal(latest, &savedLocale); err != nil {
		t.Fatal(err)
	}
	if savedLocale.Locale != "fr-FR" || savedLocale.Timezone != "Asia/Tokyo" {
		t.Fatalf("指纹文件头 = %q %q，期望 fr-FR Asia/Tokyo", savedLocale.Locale, savedLocale.Timezone)
	}
}

// TestResolveLocale 断言语言与时区的取值选择：调用方给出的优先，留空的沿用指纹文件中的，没有指纹文件时为空串交由来源包取默认值
func TestResolveLocale(t *testing.T) {
	dir := t.TempDir()
	if locale, timezone := resolveLocale(dir, "", ""); locale != "" || timezone != "" {
		t.Fatalf("没有指纹文件时 = %q %q，期望均为空串", locale, timezone)
	}
	if locale, timezone := resolveLocale(dir, "de-DE", ""); locale != "de-DE" || timezone != "" {
		t.Fatalf("没有指纹文件时 = %q %q，期望 de-DE 与空串", locale, timezone)
	}
	if err := os.WriteFile(FingerprintPath(dir), []byte(`{"locale":"pt-BR","timezone":"America/Sao_Paulo","config":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		locale, timezone, wantLocale, wantTimezone string
	}{
		{"", "", "pt-BR", "America/Sao_Paulo"},
		{"ko-KR", "", "ko-KR", "America/Sao_Paulo"},
		{"", "Asia/Seoul", "pt-BR", "Asia/Seoul"},
		{"ko-KR", "Asia/Seoul", "ko-KR", "Asia/Seoul"},
		{"  ", "", "pt-BR", "America/Sao_Paulo"},
	}
	for _, tc := range cases {
		locale, timezone := resolveLocale(dir, tc.locale, tc.timezone)
		if locale != tc.wantLocale || timezone != tc.wantTimezone {
			t.Fatalf("resolveLocale(%q, %q) = %q %q，期望 %q %q", tc.locale, tc.timezone, locale, timezone, tc.wantLocale, tc.wantTimezone)
		}
	}
}

// TestOpenValidatesOptions 断言缺少可执行文件路径或账号目录不可用时在启动浏览器之前返回 ErrInvalidOptions
func TestOpenValidatesOptions(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]Options{
		"missing executable": {AccountDir: dir},
		"missing directory":  {ExecutablePath: "camoufox.exe"},
		"absent directory":   {ExecutablePath: "camoufox.exe", AccountDir: filepath.Join(dir, "missing")},
		"directory is file":  {ExecutablePath: "camoufox.exe", AccountDir: file},
	}
	for name, options := range cases {
		_, err := Open(context.Background(), options)
		if !errors.Is(err, ErrInvalidOptions) {
			t.Fatalf("%s: err = %v，期望 ErrInvalidOptions", name, err)
		}
	}
	if _, err := os.Stat(FingerprintPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("参数无效时不应生成指纹文件: err=%v", err)
	}
}

// TestOpenReportsUnavailableExecutable 断言可执行文件不存在时 Open 返回来源包的检查错误，不会启动浏览器
func TestOpenReportsUnavailableExecutable(t *testing.T) {
	dir := t.TempDir()
	_, err := Open(context.Background(), Options{
		ExecutablePath: filepath.Join(t.TempDir(), "missing-camoufox.exe"),
		AccountDir:     dir,
		View:           camoufoxnative.NewLiveView(),
	})
	if err == nil || !strings.Contains(err.Error(), "Camoufox 不可用") {
		t.Fatalf("err = %v，期望 Camoufox 不可用", err)
	}
	// 来源包先读取指纹再检查可执行文件，所以此时账号目录里已经保存了生成的指纹
	if _, statErr := os.Stat(FingerprintPath(dir)); statErr != nil {
		t.Fatalf("账号目录应已保存生成的指纹: %v", statErr)
	}
}

// TestClosedSessionRejectsOperations 断言关闭后的会话与未启动的会话对各项操作都返回 ErrClosed，等待地址也不会被当成超时
func TestClosedSessionRejectsOperations(t *testing.T) {
	session := &Session{}
	if err := session.Close(); err != nil {
		t.Fatalf("关闭空会话: %v", err)
	}
	if err := session.Navigate(context.Background(), "https://example.com/"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Navigate err = %v，期望 ErrClosed", err)
	}
	if _, err := session.CurrentURL(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("CurrentURL err = %v，期望 ErrClosed", err)
	}
	_, err := session.WaitForURL(context.Background(), "https://example.com/", time.Second)
	if !errors.Is(err, ErrClosed) || errors.Is(err, ErrTimeout) {
		t.Fatalf("WaitForURL err = %v，期望 ErrClosed 且不是 ErrTimeout", err)
	}
	if _, err := session.Evaluate(context.Background(), "1"); !errors.Is(err, ErrClosed) {
		t.Fatalf("Evaluate err = %v，期望 ErrClosed", err)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("重复关闭: %v", err)
	}
}

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// TestIsCallback 断言回调地址的判断：同协议、主机与路径且带 code 或 error 才算回调，末尾斜杠不影响路径比较
func TestIsCallback(t *testing.T) {
	match := IsCallback("http://127.0.0.1:18765")
	accepted := []string{
		"http://127.0.0.1:18765/?state=s&code=abc",
		"http://127.0.0.1:18765?code=abc",
		"http://127.0.0.1:18765/?error=access_denied&state=s",
	}
	for _, raw := range accepted {
		if !match(mustParse(t, raw)) {
			t.Fatalf("%s 应判为回调地址", raw)
		}
	}
	rejected := []string{
		"http://127.0.0.1:18765/",
		"http://127.0.0.1:18765/?state=s",
		"http://127.0.0.1:18766/?code=abc",
		"http://127.0.0.1:18765/other?code=abc",
		"https://127.0.0.1:18765/?code=abc",
		"https://accounts.google.com/o/oauth2/auth?client_id=x",
	}
	for _, raw := range rejected {
		if match(mustParse(t, raw)) {
			t.Fatalf("%s 不应判为回调地址", raw)
		}
	}
	nested := IsCallback("http://127.0.0.1:18765/oauth/callback")
	if !nested(mustParse(t, "http://127.0.0.1:18765/oauth/callback/?code=abc")) {
		t.Fatalf("带路径的回调地址应判为回调")
	}
	if nested(mustParse(t, "http://127.0.0.1:18765/oauth/?code=abc")) {
		t.Fatalf("路径不同的地址不应判为回调")
	}
	if IsCallback("://invalid")(mustParse(t, "http://127.0.0.1:18765/?code=abc")) {
		t.Fatalf("redirectURI 无效时不应匹配任何地址")
	}
}

// TestHasPrefix 断言前缀判断按地址原文比较，空前缀匹配任何地址
func TestHasPrefix(t *testing.T) {
	match := HasPrefix("http://127.0.0.1:18765/?")
	if !match(mustParse(t, "http://127.0.0.1:18765/?state=s&code=abc")) {
		t.Fatalf("回调地址应匹配前缀")
	}
	if match(mustParse(t, "http://127.0.0.1:18765/")) {
		t.Fatalf("不带查询串的地址不应匹配前缀")
	}
	if !HasPrefix("")(mustParse(t, "about:blank")) {
		t.Fatalf("空前缀应匹配任何地址")
	}
}
