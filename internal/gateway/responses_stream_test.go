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

func newResponsesStreamTestServer(t *testing.T, replyText string) (*httptest.Server, string) {
	t.Helper()
	t.Setenv("ROBIN_OAUTH_CLIENT_ID", "test-resp-client.apps.googleusercontent.com")
	t.Setenv("ROBIN_UPDATE_REPO", "")
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wire.RPCProcessQuery:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			_, _ = w.Write(buildTestRobinFrame("conv-resp-sse", replyText))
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
		seq := int(events[i].Data["sequence_number"].(float64))
		if seq != i {
			t.Fatalf("event[%d] sequence_number=%d, want %d", i, seq, i)
		}
	}
	addedItem := events[1].Data["item"].(map[string]any)
	msgID := addedItem["id"].(string)
	doneItem := events[6].Data["item"].(map[string]any)
	if doneItem["id"].(string) != msgID {
		t.Fatalf("msgID mismatch: added=%s done=%s", msgID, doneItem["id"])
	}
	if events[3].Data["item_id"].(string) != msgID {
		t.Fatalf("delta item_id mismatch: %s vs %s", events[3].Data["item_id"], msgID)
	}
	if events[4].Data["text"].(string) != "hello stream" {
		t.Fatalf("unexpected text done: %+v", events[4].Data)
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
		if seq := int(e.Data["sequence_number"].(float64)); seq != i {
			t.Fatalf("event[%d] sequence_number=%d, want %d", i, seq, i)
		}
	}
	want := []string{
		"response.created",
		"response.output_item.added",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.output_item.done",
		"response.completed",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected tool SSE sequence: got %v, want %v", names, want)
	}
	addedFC := events[1].Data["item"].(map[string]any)
	fcID := addedFC["id"].(string)
	doneFC := events[4].Data["item"].(map[string]any)
	if doneFC["id"].(string) != fcID {
		t.Fatalf("fcID mismatch: added=%s done=%s", fcID, doneFC["id"])
	}
	completedResp := events[5].Data["response"].(map[string]any)
	output := completedResp["output"].([]any)
	if len(output) != 1 {
		t.Fatalf("expected 1 output item in completed response, got %d", len(output))
	}
	outItem := output[0].(map[string]any)
	if outItem["id"].(string) != fcID || outItem["type"].(string) != "function_call" {
		t.Fatalf("completed output item mismatch: got %+v, want id=%s", outItem, fcID)
	}
}
