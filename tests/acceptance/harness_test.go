package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/gateway"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/wire"
)

const (
	testAdminPassword = "acceptance-synthetic-admin-password"
	requireWiredEnv   = "ROBIN_ACCEPTANCE_REQUIRE_WIRED"
)

type conversationFixture struct {
	Synthetic bool `json:"synthetic"`
	Preview   struct {
		Mode       string   `json:"mode"`
		AccountIDs []string `json:"account_ids"`
		From       string   `json:"from"`
		To         string   `json:"to"`
	} `json:"preview"`
	AllMode struct {
		ReasonCode   string `json:"reason_code"`
		ServerStatus int    `json:"server_status"`
	} `json:"all_mode"`
}

func loadConversationFixture(t *testing.T) conversationFixture {
	t.Helper()
	var fixture conversationFixture
	readJSONFile(t, filepath.Join("..", "..", "docs", "contracts", "fixtures", "conversations-mixed-active-cache.json"), &fixture)
	if !fixture.Synthetic {
		t.Fatal("对话 fixture 必须显式标记 synthetic")
	}
	return fixture
}

func readJSONFile(t *testing.T, path string, target any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("读取合成 fixture %s：%v", path, err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatalf("解析合成 fixture %s：%v", path, err)
	}
}

func blocked(t *testing.T, format string, args ...any) {
	t.Helper()
	message := "BLOCKED: " + fmt.Sprintf(format, args...)
	if os.Getenv(requireWiredEnv) == "1" {
		t.Fatal(message)
	}
	t.Skip(message)
}

type mockUpstream struct {
	server *httptest.Server
	mu     sync.Mutex
	calls  map[string]int
	serial int
}

func newMockUpstream() *mockUpstream {
	m := &mockUpstream{calls: make(map[string]int)}
	m.server = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	return m
}

func (m *mockUpstream) serveHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.calls[r.URL.Path]++
	m.serial++
	serial := m.serial
	m.mu.Unlock()

	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Grpc-Status", "0")
	switch r.URL.Path {
	case wire.RPCProcessQuery:
		_, _ = w.Write(mockRobinFrame(fmt.Sprintf("conv_accept_%03d", serial), "synthetic acceptance response"))
	case wire.RPCDeleteConversation, wire.RPCGetUsageInfo:
		frame, _ := wire.FrameGRPC(nil)
		_, _ = w.Write(frame)
	case wire.RPCGetUserStatus:
		frame, _ := wire.FrameGRPC(wire.FieldVarint(21, 2))
		_, _ = w.Write(frame)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (m *mockUpstream) count(path string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[path]
}

func mockRobinFrame(conversationID, text string) []byte {
	modelResponse := wire.Concat(
		wire.FieldString(1, "resp-acceptance"),
		wire.FieldBytes(2, wire.FieldString(1, text)),
	)
	clientResponse := wire.Concat(
		wire.FieldBytes(1, modelResponse),
		wire.FieldBytes(2, wire.Concat(wire.FieldString(1, conversationID), wire.FieldString(2, "req-acceptance"))),
		wire.FieldVarint(9, 1),
		wire.FieldString(30, "Gemini Neon"),
		wire.FieldVarint(41, 3),
		wire.FieldVarint(42, 2),
	)
	outer := wire.FieldBytes(1003, wire.FieldBytes(1, clientResponse))
	frame, _ := wire.FrameGRPC(outer)
	return frame
}

type requestOptions struct {
	key          string
	admin        bool
	headers      map[string]string
	rawBody      []byte
	recordMetric bool
}

type testResponse struct {
	Status int
	Header http.Header
	Body   []byte
}

type acceptanceHarness struct {
	baseURL  string
	client   *http.Client
	upstream *mockUpstream
	cookies  []*http.Cookie
	csrf     string
	keys     map[string]string
	keyIDs   map[string]string
	metricMu sync.Mutex
	// seedSyntheticLedger 由进程内 harness 提供：用真实 chat 写入可信会话台账，供预览/任务验收使用；外部模式为 nil。
	seedSyntheticLedger func(t *testing.T)
}

func newHarness(t *testing.T) *acceptanceHarness {
	t.Helper()
	if base := strings.TrimSpace(os.Getenv("ROBIN_ACCEPTANCE_BASE_URL")); base != "" {
		return newExternalHarness(t, base)
	}
	return newInProcessHarness(t)
}

func newInProcessHarness(t *testing.T) *acceptanceHarness {
	t.Helper()
	upstream := newMockUpstream()
	dataDir := t.TempDir()
	if err := seedSyntheticConversationLedger(dataDir, time.Now().UTC()); err != nil {
		t.Fatalf("写入合成对话台账：%v", err)
	}
	st, err := store.Open(dataDir, testAdminPassword)
	if err != nil {
		t.Fatalf("打开隔离 store：%v", err)
	}
	for _, account := range []struct {
		id      string
		subject string
	}{
		{id: "acc_demo_a", subject: "sub_demo_a"},
		{id: "acc_demo_b", subject: "sub_demo_b"},
	} {
		_, err := st.UpsertAccount(&store.AccountRecord{
			ID: account.id, Email: account.id + "@synthetic.invalid", Subject: account.subject,
			Enabled: true, AccessToken: "synthetic-token-" + account.id,
			ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
			Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
		})
		if err != nil {
			t.Fatalf("写入合成账号 %s：%v", account.id, err)
		}
	}

	h := &acceptanceHarness{
		upstream: upstream,
		keys:     make(map[string]string),
		keyIDs:   make(map[string]string),
		client:   &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: nil}},
	}
	for _, name := range []string{"alpha", "beta"} {
		record, plaintext, err := st.CreateAPIKey("acceptance-" + name)
		if err != nil {
			t.Fatalf("创建合成 Key %s：%v", name, err)
		}
		h.keys[name] = plaintext
		h.keyIDs[name] = record.ID
	}

	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = upstream.server.Client()
	eng.RobinOrigin = upstream.server.URL
	eng.RPC.Origin = upstream.server.URL
	server := gateway.NewServer(eng)
	api := httptest.NewServer(server.Handler())
	h.baseURL = api.URL
	t.Cleanup(func() {
		api.Close()
		server.CloseFlows()
		upstream.server.Close()
	})
	h.login(t)
	return h
}

// seedSyntheticConversationLedger 写入与 docs/contracts/fixtures/conversations-mixed-active-cache.json 同形的
// 合成台账（仅 gateway_created 记录，无真实内容），让验收从确定性的已追踪记录开始，而不依赖运行时 chat 产生的随机 ID。
func seedSyntheticConversationLedger(dataDir string, now time.Time) error {
	ts := now.UTC().Format(time.RFC3339)
	state := map[string]any{
		"schema_version":    1,
		"tracking_since":    ts,
		"tracking_complete": true,
		"tracking_health":   "ok",
		"accounts": map[string]any{
			"acc_demo_a": map[string]any{"account_id": "acc_demo_a", "subject": "sub_demo_a", "identity_verified": true, "tracking_since": ts, "tracking_complete": true},
			"acc_demo_b": map[string]any{"account_id": "acc_demo_b", "subject": "sub_demo_b", "identity_verified": true, "tracking_since": ts, "tracking_complete": true},
		},
		"records": map[string]any{
			"acc_demo_a\x00conv_accept_a1": map[string]any{"account_id": "acc_demo_a", "conversation_id": "conv_accept_a1", "expected_subject": "sub_demo_a", "origin": "gateway", "evidence": "gateway_created", "first_observed_at": ts, "last_activity_at": ts, "cleanup_state": "", "attempts": 0, "last_error_class": "", "tracking_complete": true},
			"acc_demo_a\x00conv_accept_a2": map[string]any{"account_id": "acc_demo_a", "conversation_id": "conv_accept_a2", "expected_subject": "sub_demo_a", "origin": "gateway", "evidence": "gateway_created", "first_observed_at": ts, "last_activity_at": ts, "cleanup_state": "", "attempts": 0, "last_error_class": "", "tracking_complete": true},
			"acc_demo_b\x00conv_accept_b1": map[string]any{"account_id": "acc_demo_b", "conversation_id": "conv_accept_b1", "expected_subject": "sub_demo_b", "origin": "gateway", "evidence": "gateway_created", "first_observed_at": ts, "last_activity_at": ts, "cleanup_state": "", "attempts": 0, "last_error_class": "", "tracking_complete": true},
		},
		"previews":    map[string]any{},
		"jobs":        map[string]any{},
		"audits":      []any{},
		"idempotency": map[string]any{},
	}
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dataDir, "conversations.json"), raw, 0o600)
}

func newExternalHarness(t *testing.T, base string) *acceptanceHarness {
	t.Helper()
	if os.Getenv("ROBIN_ACCEPTANCE_EXTERNAL_ISOLATED") != "1" {
		blocked(t, "外部候选模式必须设置 ROBIN_ACCEPTANCE_EXTERNAL_ISOLATED=1，拒绝改写非隔离实例")
		return nil
	}
	parsed, err := url.Parse(base)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		t.Fatalf("ROBIN_ACCEPTANCE_BASE_URL 无效：%q", base)
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		blocked(t, "外部候选只允许 loopback，拒绝目标 %s", parsed.Hostname())
		return nil
	}
	password := os.Getenv("ROBIN_ACCEPTANCE_ADMIN_PASSWORD")
	if password == "" {
		blocked(t, "外部候选缺少 ROBIN_ACCEPTANCE_ADMIN_PASSWORD")
		return nil
	}
	h := &acceptanceHarness{
		baseURL: strings.TrimRight(base, "/"), keys: make(map[string]string), keyIDs: make(map[string]string),
		client: &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: nil}},
	}
	h.loginWithPassword(t, password)
	h.mintExternalKeys(t)
	return h
}

func (h *acceptanceHarness) login(t *testing.T) {
	t.Helper()
	h.loginWithPassword(t, testAdminPassword)
}

func (h *acceptanceHarness) loginWithPassword(t *testing.T, password string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"password": password})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, h.baseURL+"/api/console/auth/login", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("构造管理员登录：%v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatalf("管理员登录请求：%v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("管理员登录状态=%d body=%s", resp.StatusCode, raw)
	}
	var decoded struct {
		CSRFToken string `json:"csrf_token"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.CSRFToken == "" {
		t.Fatalf("管理员登录未返回 CSRF：%s", raw)
	}
	h.csrf = decoded.CSRFToken
	h.cookies = resp.Cookies()
}

func (h *acceptanceHarness) mintExternalKeys(t *testing.T) {
	t.Helper()
	for _, name := range []string{"alpha", "beta"} {
		resp := h.do(t, http.MethodPost, "/api/console/keys", map[string]string{"name": "acceptance-" + name}, requestOptions{admin: true})
		if resp.Status != http.StatusCreated {
			t.Fatalf("外部隔离实例创建 Key 状态=%d body=%s", resp.Status, resp.Body)
		}
		var decoded struct {
			Key struct {
				ID string `json:"id"`
			} `json:"key"`
			Plaintext string `json:"plaintext"`
		}
		decodeResponseJSON(t, resp, &decoded)
		if decoded.Key.ID == "" || decoded.Plaintext == "" {
			t.Fatal("外部隔离实例未返回完整合成 Key")
		}
		h.keys[name] = decoded.Plaintext
		h.keyIDs[name] = decoded.Key.ID
	}
}

func (h *acceptanceHarness) do(t *testing.T, method, path string, body any, options requestOptions) testResponse {
	t.Helper()
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		t.Errorf("验收请求路径必须是站内相对路径：%q", path)
		return testResponse{}
	}
	var reader io.Reader
	if options.rawBody != nil {
		reader = bytes.NewReader(options.rawBody)
	} else if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Errorf("编码请求：%v", err)
			return testResponse{}
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, h.baseURL+path, reader)
	if err != nil {
		t.Errorf("构造请求 %s %s：%v", method, path, err)
		return testResponse{}
	}
	if body != nil || options.rawBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if options.key != "" {
		token := options.key
		if known, ok := h.keys[options.key]; ok {
			token = known
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if options.admin {
		for _, cookie := range h.cookies {
			req.AddCookie(cookie)
		}
		if method != http.MethodGet && method != http.MethodHead {
			req.Header.Set("X-CSRF-Token", h.csrf)
		}
	}
	for key, value := range options.headers {
		req.Header.Set(key, value)
	}
	started := time.Now()
	resp, err := h.client.Do(req)
	latency := time.Since(started)
	if err != nil {
		t.Errorf("请求 %s %s：%v", method, path, err)
		return testResponse{}
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if readErr != nil {
		t.Errorf("读取响应 %s %s：%v", method, path, readErr)
	}
	if options.recordMetric {
		h.recordMetric(t, method, path, resp.StatusCode, latency)
	}
	return testResponse{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: raw}
}

func (h *acceptanceHarness) recordMetric(t *testing.T, method, path string, status int, latency time.Duration) {
	t.Helper()
	pathEnv := strings.TrimSpace(os.Getenv("ROBIN_ACCEPTANCE_METRICS_FILE"))
	if pathEnv == "" {
		return
	}
	entry := map[string]any{
		"method": method, "path": path, "status": status,
		"latency_ms": float64(latency.Microseconds()) / 1000,
	}
	data, _ := json.Marshal(entry)
	h.metricMu.Lock()
	defer h.metricMu.Unlock()
	file, err := os.OpenFile(filepath.Clean(pathEnv), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Errorf("打开隔离延迟采样文件：%v", err)
		return
	}
	_, writeErr := file.Write(append(data, '\n'))
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		t.Errorf("写入隔离延迟采样：write=%v close=%v", writeErr, closeErr)
	}
}

func decodeResponseJSON(t *testing.T, resp testResponse, target any) {
	t.Helper()
	if err := json.Unmarshal(resp.Body, target); err != nil {
		t.Fatalf("响应不是有效 JSON，status=%d body=%s：%v", resp.Status, resp.Body, err)
	}
}

func responseErrorCode(resp testResponse) string {
	var decoded struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(resp.Body, &decoded)
	return decoded.Error.Code
}

func gateWired(t *testing.T, resp testResponse) {
	t.Helper()
	if resp.Status == http.StatusNotFound && responseErrorCode(resp) == "ROBIN_ROUTE_MISSING" {
		blocked(t, "接口尚未接线：ROBIN_ROUTE_MISSING")
	}
	if resp.Status == http.StatusServiceUnavailable && responseErrorCode(resp) == "ROBIN_FEATURE_DISABLED" {
		blocked(t, "功能开关尚未接线：ROBIN_FEATURE_DISABLED")
	}
}

func requireNoStore(t *testing.T, resp testResponse) {
	t.Helper()
	if !strings.Contains(strings.ToLower(resp.Header.Get("Cache-Control")), "no-store") {
		t.Errorf("响应缺少 Cache-Control: no-store，status=%d headers=%v", resp.Status, resp.Header)
	}
}

func (h *acceptanceHarness) patchSettings(t *testing.T, patch map[string]any) testResponse {
	t.Helper()
	return h.do(t, http.MethodPatch, "/api/console/settings", patch, requestOptions{admin: true})
}

func (h *acceptanceHarness) enableFeatures(t *testing.T) {
	t.Helper()
	resp := h.do(t, http.MethodPatch, "/api/console/settings", map[string]any{
		"dc_enabled": true, "usage_query_enabled": true,
		"usage_read_only_credentials_enabled": true,
		"quota_background_refresh_enabled":    false,
		"business_shared_pool_visible":        true,
		"conversation_cleanup_enabled":        true,
		"conversation_schedule_enabled":       false,
		"conversation_all_enabled":            false,
	}, requestOptions{admin: true})
	if resp.Status != http.StatusOK {
		blocked(t, "启用隔离验收设置失败，status=%d code=%s", resp.Status, responseErrorCode(resp))
		return
	}
	settings := h.do(t, http.MethodGet, "/api/console/settings", nil, requestOptions{admin: true})
	var decoded map[string]any
	decodeResponseJSON(t, settings, &decoded)
	if enabled, ok := decoded["dc_enabled"].(bool); !ok || !enabled {
		blocked(t, "设置响应缺少已生效的 dc_enabled=true，A 尚未接线")
	}
}

func (h *acceptanceHarness) chat(t *testing.T, key string) {
	t.Helper()
	resp := h.do(t, http.MethodPost, "/v1/chat/completions", map[string]any{
		"model": "gemini-neon", "messages": []map[string]string{{"role": "user", "content": "synthetic acceptance prompt"}},
	}, requestOptions{key: key})
	if resp.Status != http.StatusOK || !bytes.Contains(resp.Body, []byte("synthetic acceptance response")) {
		t.Fatalf("合成推理失败，status=%d body=%s", resp.Status, resp.Body)
	}
}

func (h *acceptanceHarness) adminUsageRequests(t *testing.T) int64 {
	t.Helper()
	resp := h.do(t, http.MethodGet, "/api/admin/usage?days=7", nil, requestOptions{admin: true})
	if resp.Status != http.StatusOK {
		t.Fatalf("读取旧管理用量失败，status=%d body=%s", resp.Status, resp.Body)
	}
	var decoded struct {
		Totals struct {
			Requests int64 `json:"requests"`
		} `json:"totals"`
	}
	decodeResponseJSON(t, resp, &decoded)
	return decoded.Totals.Requests
}

func (h *acceptanceHarness) deleteCalls() int {
	if h.upstream == nil {
		return -1
	}
	return h.upstream.count(wire.RPCDeleteConversation)
}

func (h *acceptanceHarness) processQueryCalls() int {
	if h.upstream == nil {
		return -1
	}
	return h.upstream.count(wire.RPCProcessQuery)
}

func (h *acceptanceHarness) createPreview(t *testing.T) map[string]any {
	t.Helper()
	fixture := loadConversationFixture(t)
	resp := h.do(t, http.MethodPost, "/api/admin/conversations/preview", map[string]any{
		"mode": fixture.Preview.Mode, "account_ids": fixture.Preview.AccountIDs,
	}, requestOptions{admin: true})
	gateWired(t, resp)
	if resp.Status != http.StatusOK {
		t.Fatalf("创建预览失败，status=%d body=%s", resp.Status, resp.Body)
	}
	requireNoStore(t, resp)
	var preview map[string]any
	decodeResponseJSON(t, resp, &preview)
	return preview
}

func mapField(t *testing.T, value map[string]any, key string) map[string]any {
	t.Helper()
	child, ok := value[key].(map[string]any)
	if !ok {
		t.Fatalf("响应字段 %s 不是对象：%+v", key, value)
	}
	return child
}

func numericField(value map[string]any, key string) (float64, bool) {
	number, ok := value[key].(float64)
	return number, ok
}

func jobID(t *testing.T, body map[string]any) string {
	t.Helper()
	if nested, ok := body["job"].(map[string]any); ok {
		body = nested
	}
	for _, key := range []string{"id", "job_id"} {
		if id, ok := body[key].(string); ok && id != "" {
			return id
		}
	}
	t.Fatalf("任务响应缺少 id/job_id：%+v", body)
	return ""
}

func sortedStrings(values []string) []string {
	copyOfValues := append([]string(nil), values...)
	sort.Strings(copyOfValues)
	return copyOfValues
}

func envPositiveInt(t *testing.T, name string, fallback, maximum int) int {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 || value > maximum {
		t.Fatalf("%s 必须是 1..%d 的整数，实际=%q", name, maximum, raw)
	}
	return value
}
