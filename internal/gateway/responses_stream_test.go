package gateway

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/wire"
)

type parsedSSEEvent struct {
	Event string
	Data  map[string]any
}

func parseResponsesSSE(t *testing.T, body string) []parsedSSEEvent {
	t.Helper()
	var events []parsedSSEEvent
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var curEvent string
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: ") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
		} else if strings.HasPrefix(line, "data: ") && curEvent != "" {
			raw := strings.TrimPrefix(line, "data: ")
			var obj map[string]any
			if err := json.Unmarshal([]byte(raw), &obj); err != nil {
				t.Fatalf("invalid SSE JSON for %s: %v (%s)", curEvent, err, raw)
			}
			events = append(events, parsedSSEEvent{Event: curEvent, Data: obj})
			curEvent = ""
		}
	}
	return events
}

func mustMapField(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	raw, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q in %+v", key, m)
	}
	out, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("key %q expected map[string]any, got %T (%v)", key, raw, raw)
	}
	return out
}

func mustStringField(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	raw, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q in %+v", key, m)
	}
	out, ok := raw.(string)
	if !ok {
		t.Fatalf("key %q expected string, got %T (%v)", key, raw, raw)
	}
	return out
}

func mustSeqField(t *testing.T, m map[string]any, eventName string) int {
	t.Helper()
	raw, ok := m["sequence_number"]
	if !ok {
		t.Fatalf("event %q missing sequence_number in %+v", eventName, m)
	}
	f, ok := raw.(float64)
	if !ok {
		t.Fatalf("event %q sequence_number expected float64, got %T (%v)", eventName, raw, raw)
	}
	return int(f)
}

func mustSliceField(t *testing.T, m map[string]any, key string) []any {
	t.Helper()
	raw, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q in %+v", key, m)
	}
	out, ok := raw.([]any)
	if !ok {
		t.Fatalf("key %q expected []any, got %T (%v)", key, raw, raw)
	}
	return out
}

func newResponsesStreamTestServerWithHandler(t *testing.T, processHandler http.HandlerFunc) (*httptest.Server, string) {
	t.Helper()
	t.Setenv("ROBIN_OAUTH_CLIENT_ID", "test-resp-client.apps.googleusercontent.com")
	t.Setenv("ROBIN_UPDATE_REPO", "")
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wire.RPCProcessQuery:
			processHandler(w, r)
		case wire.RPCDeleteConversation:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			w.WriteHeader(http.StatusOK)
		case wire.RPCGetUserStatus:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(wire.FieldVarint(21, 2))
			_, _ = w.Write(f)
		case wire.RPCGetUsageInfo:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(nil)
			_, _ = w.Write(f)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(mockUpstream.Close)

	st, err := store.Open(t.TempDir(), "test-pass")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_resp_1",
		Email:        "resp@example.test",
		Enabled:      true,
		RefreshToken: "mock-rt",
		AccessToken:  "mock-at",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Status: "ok", Tier: "pro"},
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	_, keyPlain, err := st.CreateAPIKey("test-key")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	eng.RPC.Origin = mockUpstream.URL
	eng.TokenURL = mockUpstream.URL + "/token"

	srv := NewServer(eng)
	t.Cleanup(srv.CloseFlows)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, keyPlain
}

func newResponsesStreamTestServer(t *testing.T, replyText string) (*httptest.Server, string) {
	t.Helper()
	return newResponsesStreamTestServerWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		_, _ = w.Write(buildTestRobinFrame("conv-resp-sse", replyText))
	})
}

func TestResponsesStreamTextLifecycle(t *testing.T) {
	ts, apiKey := newResponsesStreamTestServer(t, "hello stream")
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/responses", strings.NewReader(`{"model":"gemini-neon","input":"hi","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			sb.Write(buf[:n])
		}
		if rErr != nil {
			break
		}
	}
	events := parseResponsesSSE(t, sb.String())
	wantOrder := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	}
	if len(events) != len(wantOrder) {
		gotNames := make([]string, len(events))
		for i, e := range events {
			gotNames[i] = e.Event
		}
		t.Fatalf("event count mismatch: got %v, want %v", gotNames, wantOrder)
	}
	for i, want := range wantOrder {
		if events[i].Event != want {
			t.Fatalf("event[%d]=%s, want %s", i, events[i].Event, want)
		}
		if seq := mustSeqField(t, events[i].Data, events[i].Event); seq != i {
			t.Fatalf("event[%d] sequence_number=%d, want %d", i, seq, i)
		}
	}
	createdResp := mustMapField(t, events[0].Data, "response")
	inProgResp := mustMapField(t, events[1].Data, "response")
	if mustStringField(t, inProgResp, "status") != "in_progress" {
		t.Fatalf("expected response.in_progress status=in_progress, got %+v", inProgResp)
	}
	if mustStringField(t, inProgResp, "id") != mustStringField(t, createdResp, "id") {
		t.Fatalf("response ID mismatch between created and in_progress")
	}

	addedItem := mustMapField(t, events[2].Data, "item")
	msgID := mustStringField(t, addedItem, "id")
	doneItem := mustMapField(t, events[7].Data, "item")
	if mustStringField(t, doneItem, "id") != msgID {
		t.Fatalf("msgID mismatch: added=%s done=%s", msgID, doneItem["id"])
	}
	if mustStringField(t, events[4].Data, "item_id") != msgID {
		t.Fatalf("delta item_id mismatch: %v vs %s", events[4].Data["item_id"], msgID)
	}
	if mustStringField(t, events[5].Data, "text") != "hello stream" {
		t.Fatalf("unexpected text done: %+v", events[5].Data)
	}
}

func TestResponsesStreamToolCallLifecycle(t *testing.T) {
	toolReply := "```tool_call\n{\"name\":\"read_path\",\"arguments\":{\"path\":\"C:\\\\Users\\\\demo\\\\v1\"}}\n```\n"
	ts, apiKey := newResponsesStreamTestServer(t, toolReply)
	body := `{"model":"gemini-neon","input":"read file","stream":true,"tool_choice":"required","tools":[{"type":"function","name":"read_path","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}]}`
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			sb.Write(buf[:n])
		}
		if rErr != nil {
			break
		}
	}
	events := parseResponsesSSE(t, sb.String())
	names := make([]string, len(events))
	for i, e := range events {
		names[i] = e.Event
		if seq := mustSeqField(t, e.Data, e.Event); seq != i {
			t.Fatalf("event[%d] sequence_number=%d, want %d", i, seq, i)
		}
	}
	want := []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.output_item.done",
		"response.completed",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected tool SSE sequence: got %v, want %v", names, want)
	}
	addedFC := mustMapField(t, events[2].Data, "item")
	fcID := mustStringField(t, addedFC, "id")
	doneFC := mustMapField(t, events[5].Data, "item")
	if mustStringField(t, doneFC, "id") != fcID {
		t.Fatalf("fcID mismatch: added=%s done=%s", fcID, doneFC["id"])
	}
	completedResp := mustMapField(t, events[6].Data, "response")
	output := mustSliceField(t, completedResp, "output")
	if len(output) != 1 {
		t.Fatalf("expected 1 output item in completed response, got %d", len(output))
	}
	outItem, ok := output[0].(map[string]any)
	if !ok {
		t.Fatalf("expected map output item, got %T", output[0])
	}
	if mustStringField(t, outItem, "id") != fcID || mustStringField(t, outItem, "type") != "function_call" {
		t.Fatalf("completed output item mismatch: got %+v, want id=%s", outItem, fcID)
	}
}

func TestResponsesStreamFailedLifecycle(t *testing.T) {
	// Emit one valid text chunk (triggering response.created + response.in_progress + delta),
	// then fail mid-stream via non-zero Grpc-Status trailer so response.failed is emitted.
	ts, apiKey := newResponsesStreamTestServerWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write(buildTestRobinFrame("conv-resp-fail", "partial text"))
		if flusher != nil {
			flusher.Flush()
		}
		w.Header().Set("Grpc-Status", "13")
	})

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/responses", strings.NewReader(`{"model":"gemini-neon","input":"hi","stream":true}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected SSE 200 after headers flushed, got %d", resp.StatusCode)
	}
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, rErr := resp.Body.Read(buf)
		if n > 0 {
			sb.Write(buf[:n])
		}
		if rErr != nil {
			break
		}
	}
	events := parseResponsesSSE(t, sb.String())
	if len(events) < 4 {
		t.Fatalf("expected at least 4 events ending with response.failed, got %d: %s", len(events), sb.String())
	}
	for i, e := range events {
		if seq := mustSeqField(t, e.Data, e.Event); seq != i {
			t.Fatalf("event[%d] (%s) sequence_number=%d, want %d", i, e.Event, seq, i)
		}
	}
	if events[0].Event != "response.created" || events[1].Event != "response.in_progress" {
		t.Fatalf("expected response.created then response.in_progress, got %s, %s", events[0].Event, events[1].Event)
	}
	last := events[len(events)-1]
	if last.Event != "response.failed" {
		t.Fatalf("expected final event response.failed, got %s", last.Event)
	}
	createdID := mustStringField(t, mustMapField(t, events[0].Data, "response"), "id")
	failedResp := mustMapField(t, last.Data, "response")
	if mustStringField(t, failedResp, "id") != createdID {
		t.Fatalf("failed response id mismatch: got %q want %q", failedResp["id"], createdID)
	}
	if mustStringField(t, failedResp, "object") != "response" {
		t.Fatalf("failed response object=%q, want response", failedResp["object"])
	}
	if mustStringField(t, failedResp, "status") != "failed" {
		t.Fatalf("failed response status=%q, want failed", failedResp["status"])
	}
	errObj := mustMapField(t, failedResp, "error")
	if mustStringField(t, errObj, "code") == "" || mustStringField(t, errObj, "message") == "" {
		t.Fatalf("failed response error missing code/message: %+v", errObj)
	}
}
