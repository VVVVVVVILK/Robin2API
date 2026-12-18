package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/wire"
)

func buildMockUpstreamFrameWithRefusal(convID, text string, refusalMarker bool) []byte {
	modelParts := [][]byte{
		wire.FieldString(1, "resp-err-1"),
	}
	if text != "" {
		modelParts = append(modelParts, wire.FieldBytes(2, wire.FieldString(1, text)))
	}
	clientParts := [][]byte{
		wire.FieldBytes(1, wire.Concat(modelParts...)),
		wire.FieldBytes(2, wire.Concat(wire.FieldString(1, convID), wire.FieldString(2, "req-err-1"))),
		wire.FieldVarint(9, 1),
		wire.FieldString(30, "Gemini Neon"),
		wire.FieldVarint(41, 3),
		wire.FieldVarint(42, 2),
	}
	if refusalMarker {
		clientParts = append(clientParts, wire.FieldBytes(13, []byte{1}))
	}
	outer := wire.FieldBytes(1003, wire.FieldBytes(1, wire.Concat(clientParts...)))
	framed, _ := wire.FrameGRPC(outer)
	return framed
}

func TestUnifiedRefusalAndErrorReportingAcrossOpenAIResponsesAndAnthropic(t *testing.T) {
	var upstreamCalls atomic.Int32
	var mode atomic.Int32 // 0 = English refusal text, 1 = protobuf refusal marker empty reply

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		w.WriteHeader(http.StatusOK)
		if mode.Load() == 0 {
			_, _ = w.Write(buildMockUpstreamFrameWithRefusal("conv-ref", "I cannot fulfill this request due to safety policies.", false))
		} else {
			_, _ = w.Write(buildMockUpstreamFrameWithRefusal("conv-ref-empty", "", true))
		}
	}))
	defer mockUpstream.Close()

	st, err := store.Open(t.TempDir(), "pass123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_pro_err",
		Email:        "pro@example.test",
		Enabled:      true,
		AccessToken:  "valid-token",
		RefreshToken: "valid-refresh",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Status: "ok", Tier: "pro"},
	})
	_, apiKey, err := st.CreateAPIKey("err-test-key")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	srv := NewServer(eng)
	defer srv.CloseFlows()
	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	// 1. OpenAI Chat Completions (structured output refusal -> HTTP 400 + readable refusal preview)
	{
		body := `{"model":"gemini-neon","stream":true,"response_format":{"type":"json_object"},"messages":[{"role":"user","content":"hi"}]}`
		req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("openai POST: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("openai expected 400 on refusal, got %d: %s", resp.StatusCode, string(raw))
		}
		var out struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("openai invalid error json: %v (%s)", err, string(raw))
		}
		if out.Error.Code != "ROBIN_UPSTREAM_REFUSAL" || !strings.Contains(out.Error.Message, "I cannot fulfill this request") || !strings.Contains(out.Error.Message, "上游拒绝回答") {
			t.Fatalf("unexpected openai refusal error: %+v", out.Error)
		}
	}

	// 2. OpenAI Responses API (structured output refusal -> same readable message)
	{
		body := `{"model":"gemini-neon","stream":true,"text":{"format":{"type":"json_object"}},"input":"hi"}`
		req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/responses", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("responses POST: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "I cannot fulfill this request") || !strings.Contains(string(raw), "ROBIN_UPSTREAM_REFUSAL") {
			t.Fatalf("unexpected responses refusal error (%d): %s", resp.StatusCode, string(raw))
		}
	}

	// 3. Anthropic Messages API (output_config.format JSON schema refusal -> HTTP 400 + Anthropic error envelope with readable preview)
	{
		beforeCalls := upstreamCalls.Load()
		body := `{
			"model": "gemini-neon",
			"max_tokens": 256,
			"stream": true,
			"output_config": {
				"format": {
					"type": "json_schema",
					"schema": {"type": "object", "properties": {"a": {"type": "string"}}, "required": ["a"]}
				}
			},
			"messages": [{"role": "user", "content": "hi"}]
		}`
		req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("anthropic POST: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("anthropic expected 400 on refusal, got %d: %s", resp.StatusCode, string(raw))
		}
		if upstreamCalls.Load()-beforeCalls != 1 {
			t.Fatalf("refusal should not trigger extra retry, calls=%d", upstreamCalls.Load()-beforeCalls)
		}
		var out struct {
			Type  string `json:"type"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("anthropic invalid error json: %v (%s)", err, string(raw))
		}
		if out.Type != "error" || out.Error.Type != "invalid_request_error" || !strings.Contains(out.Error.Message, "I cannot fulfill this request") || !strings.Contains(out.Error.Message, "ROBIN_UPSTREAM_REFUSAL") {
			t.Fatalf("unexpected anthropic refusal error: %+v", out)
		}
	}

	// 4. Anthropic Messages API (forced tool_choice: any + refusal -> no wasted retry, clear refusal preview)
	{
		beforeCalls := upstreamCalls.Load()
		body := `{
			"model": "gemini-neon",
			"max_tokens": 256,
			"stream": false,
			"tools": [{"name": "roll_dice", "input_schema": {"type": "object", "properties": {"sides": {"type": "integer"}}}}],
			"tool_choice": {"type": "any"},
			"messages": [{"role": "user", "content": "hi"}]
		}`
		req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("anthropic tool POST: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || upstreamCalls.Load()-beforeCalls != 1 {
			t.Fatalf("anthropic tool refusal expected 400 with 1 call, got status=%d calls=%d body=%s", resp.StatusCode, upstreamCalls.Load()-beforeCalls, string(raw))
		}
		if !strings.Contains(string(raw), "上游拒绝回答（未调用工具）") || !strings.Contains(string(raw), "I cannot fulfill this request") {
			t.Fatalf("unexpected anthropic tool refusal message: %s", string(raw))
		}
	}

	// 5. Anthropic Messages API (normal chat + protobuf field 13 RefusalPresent empty reply -> clear safety refusal, not opaque ROBIN_EMPTY_REPLY)
	{
		mode.Store(1)
		body := `{"model":"gemini-neon","max_tokens":256,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
		req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("anthropic empty refusal POST: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "上游安全拦截拒绝回答") || !strings.Contains(string(raw), "ROBIN_UPSTREAM_REFUSAL") {
			t.Fatalf("unexpected anthropic empty refusal response (%d): %s", resp.StatusCode, string(raw))
		}
	}
}
