package contracts

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type counts struct {
	Requests     int64 `json:"requests"`
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	CachedTokens int64 `json:"cached_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
}

func (c *counts) add(ev usageEvent) {
	c.Requests++
	c.InputTokens += ev.InputTokens
	c.OutputTokens += ev.OutputTokens
	c.CachedTokens += ev.CachedTokens
	c.TotalTokens += ev.TotalTokens
}

type usageEvent struct {
	EventID      string `json:"event_id"`
	KeyID        string `json:"key_id"`
	AccountID    string `json:"account_id"`
	StartedAt    string `json:"started_at"`
	CompletedAt  string `json:"completed_at"`
	LocalDate    string `json:"local_date"`
	Outcome      string `json:"outcome"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CachedTokens int64  `json:"cached_tokens"`
	TotalTokens  int64  `json:"total_tokens"`
	Estimated    bool   `json:"estimated"`
}

func readJSON(t *testing.T, path string, target any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

func TestSyntheticFixtures(t *testing.T) {
	paths := []string{
		"fixtures/usage-dual-key-timezone.json",
		"fixtures/quota-partial-unavailable.json",
		"fixtures/conversations-mixed-active-cache.json",
		"../cc-switch/fixtures/cc-switch-cases.json",
	}
	forbiddenKeys := map[string]bool{
		"cookie": true, "access_token": true, "refresh_token": true,
		"api_key": true, "secret": true, "prompt": true, "title": true,
		"raw_upstream_response": true, "response_text": true,
	}
	for _, path := range paths {
		var root map[string]any
		readJSON(t, path, &root)
		if root["synthetic"] != true {
			t.Errorf("%s: synthetic must be true", path)
		}
		var walk func(string, any) error
		walk = func(key string, value any) error {
			if forbiddenKeys[strings.ToLower(key)] {
				return fmt.Errorf("forbidden key %q", key)
			}
			switch typed := value.(type) {
			case map[string]any:
				for childKey, child := range typed {
					if err := walk(childKey, child); err != nil {
						return err
					}
				}
			case []any:
				for _, child := range typed {
					if err := walk(key, child); err != nil {
						return err
					}
				}
			case string:
				lower := strings.ToLower(typed)
				if strings.Contains(lower, "bearer ") && typed != "Bearer {{apiKey}}" {
					return fmt.Errorf("non-placeholder bearer credential")
				}
				if strings.Contains(lower, "ya29.") || strings.Contains(lower, "vk-") {
					return fmt.Errorf("possible real credential")
				}
			}
			return nil
		}
		if err := walk("", root); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestUsageEventDedupAndTimezone(t *testing.T) {
	var fixture struct {
		Timezone      string       `json:"timezone"`
		DeliveryBatch []usageEvent `json:"delivery_batch"`
		Expected      struct {
			UniqueEvents int               `json:"unique_events"`
			Totals       counts            `json:"totals"`
			ByKey        map[string]counts `json:"by_key"`
			Today        struct {
				Date   string `json:"date"`
				Counts counts `json:"counts"`
			} `json:"today"`
			Daily []struct {
				Date   string `json:"date"`
				Counts counts `json:"counts"`
			} `json:"daily"`
			AfterRestart bool `json:"after_restart_same_totals"`
		} `json:"expected"`
	}
	readJSON(t, "fixtures/usage-dual-key-timezone.json", &fixture)
	location, err := time.LoadLocation(fixture.Timezone)
	if err != nil {
		t.Fatalf("load timezone: %v", err)
	}

	unique := make(map[string]usageEvent)
	for _, ev := range fixture.DeliveryBatch {
		if prior, exists := unique[ev.EventID]; exists && prior != ev {
			t.Fatalf("conflicting duplicate event %s", ev.EventID)
		}
		unique[ev.EventID] = ev
	}
	if len(unique) != fixture.Expected.UniqueEvents {
		t.Fatalf("unique events=%d want %d", len(unique), fixture.Expected.UniqueEvents)
	}

	var total counts
	byKey := make(map[string]counts)
	daily := make(map[string]counts)
	for _, ev := range unique {
		if ev.KeyID == "" || ev.AccountID == "" || ev.Outcome != "success" || !ev.Estimated {
			t.Errorf("invalid event identity/outcome: %+v", ev)
		}
		if ev.TotalTokens != ev.InputTokens+ev.OutputTokens {
			t.Errorf("%s: total is not input+output", ev.EventID)
		}
		if ev.CachedTokens < 0 || ev.CachedTokens > ev.InputTokens {
			t.Errorf("%s: cached tokens are not an input subset", ev.EventID)
		}
		started, err := time.Parse(time.RFC3339, ev.StartedAt)
		if err != nil {
			t.Fatalf("started_at: %v", err)
		}
		completed, err := time.Parse(time.RFC3339, ev.CompletedAt)
		if err != nil {
			t.Fatalf("completed_at: %v", err)
		}
		if completed.Before(started) {
			t.Errorf("%s: completed before started", ev.EventID)
		}
		if got := completed.In(location).Format("2006-01-02"); got != ev.LocalDate {
			t.Errorf("%s: local date=%s want %s", ev.EventID, got, ev.LocalDate)
		}
		total.add(ev)
		keyCounts := byKey[ev.KeyID]
		keyCounts.add(ev)
		byKey[ev.KeyID] = keyCounts
		dayCounts := daily[ev.LocalDate]
		dayCounts.add(ev)
		daily[ev.LocalDate] = dayCounts
	}
	if total != fixture.Expected.Totals {
		t.Errorf("totals=%+v want %+v", total, fixture.Expected.Totals)
	}
	for key, want := range fixture.Expected.ByKey {
		if got := byKey[key]; got != want {
			t.Errorf("key %s totals=%+v want %+v", key, got, want)
		}
	}
	for _, want := range fixture.Expected.Daily {
		if got := daily[want.Date]; got != want.Counts {
			t.Errorf("daily %s=%+v want %+v", want.Date, got, want.Counts)
		}
	}
	if got := daily[fixture.Expected.Today.Date]; got != fixture.Expected.Today.Counts {
		t.Errorf("today=%+v want %+v", got, fixture.Expected.Today.Counts)
	}
	if !fixture.Expected.AfterRestart {
		t.Error("restart comparison must remain present and true")
	}
}

func TestQuotaAndCCSwitchCases(t *testing.T) {
	var quota struct {
		Accounts []struct {
			State   string  `json:"state"`
			Source  string  `json:"source"`
			AsOf    *string `json:"as_of"`
			Windows []struct {
				RemainingPercent *float64 `json:"remaining_percent"`
				UsedPercent      *float64 `json:"used_percent"`
				ResetAt          *string  `json:"reset_at"`
				Semantics        string   `json:"semantics"`
			} `json:"windows"`
		} `json:"accounts"`
		ExpectedBusiness struct {
			Source    string            `json:"source"`
			AsOf      string            `json:"as_of"`
			Stale     bool              `json:"stale"`
			Partial   bool              `json:"partial"`
			Windows   []json.RawMessage `json:"windows"`
			AccountID string            `json:"account_id"`
		} `json:"expected_business"`
	}
	readJSON(t, "fixtures/quota-partial-unavailable.json", &quota)
	states := make(map[string]int)
	var oldest string
	for _, account := range quota.Accounts {
		states[account.State]++
		if account.AsOf != nil && (oldest == "" || *account.AsOf < oldest) {
			oldest = *account.AsOf
		}
		for _, window := range account.Windows {
			if window.RemainingPercent != nil {
				value := *window.RemainingPercent
				if value < 0 || value > 100 {
					t.Errorf("remaining percent out of range: %v", value)
				}
			}
			if window.Semantics == "unknown" &&
				(window.RemainingPercent != nil || window.UsedPercent != nil || window.ResetAt != nil) {
				t.Error("unknown semantics must remain null")
			}
		}
	}
	if states["missing"] != 1 || states["stale"] != 1 || states["fresh"] != 1 {
		t.Errorf("unexpected account states: %+v", states)
	}
	business := quota.ExpectedBusiness
	if business.Source != "mixed" || business.AsOf != oldest || !business.Stale || !business.Partial {
		t.Errorf("invalid aggregate freshness: %+v", business)
	}
	if len(business.Windows) != 0 || business.AccountID != "" {
		t.Error("unaggregatable account data leaked into business view")
	}

	var cc struct {
		TargetClientTested bool `json:"target_client_tested"`
		Cases              []struct {
			Name string `json:"name"`
			HTTP struct {
				Status  int               `json:"status"`
				Headers map[string]string `json:"headers"`
				Body    map[string]any    `json:"body"`
			} `json:"http"`
		} `json:"cases"`
	}
	readJSON(t, "../cc-switch/fixtures/cc-switch-cases.json", &cc)
	if cc.TargetClientTested {
		t.Fatal("target client must remain unverified")
	}
	wantStatus := map[string]int{
		"fresh-200": 200, "unauthorized-401": 401, "rate-limited-429": 429,
		"no-snapshot-503": 503, "unknown-200": 200, "stale-200": 200,
		"multi-window-200": 200, "null-time-200": 200,
	}
	for _, item := range cc.Cases {
		if item.HTTP.Status != wantStatus[item.Name] {
			t.Errorf("%s: unexpected status %d", item.Name, item.HTTP.Status)
		}
		if item.HTTP.Headers["Cache-Control"] != "no-store" {
			t.Errorf("%s: missing no-store", item.Name)
		}
		delete(wantStatus, item.Name)
		switch item.Name {
		case "rate-limited-429":
			if item.HTTP.Headers["Retry-After"] != "120" {
				t.Error("429 must retain Retry-After")
			}
		case "unknown-200", "null-time-200":
			windows := item.HTTP.Body["windows"].([]any)
			window := windows[0].(map[string]any)
			if value, present := window["remaining_percent"]; !present || value != nil {
				t.Errorf("%s: remaining_percent must be explicit null", item.Name)
			}
			if value, present := window["reset_at"]; !present || value != nil {
				t.Errorf("%s: reset_at must be explicit null", item.Name)
			}
		}
		if item.Name == "null-time-200" && item.HTTP.Body["as_of"] != nil {
			t.Error("null-time as_of must be null")
		}
		if item.Name == "stale-200" && item.HTTP.Body["stale"] != true {
			t.Error("stale fixture must be marked stale")
		}
		if item.Name == "multi-window-200" && len(item.HTTP.Body["windows"].([]any)) != 2 {
			t.Error("multi-window fixture must have two independent windows")
		}
	}
	if len(wantStatus) != 0 {
		t.Errorf("missing CC Switch cases: %+v", wantStatus)
	}
}

func TestConversationProtectionAndC2(t *testing.T) {
	var fixture struct {
		Preview struct {
			Complete    bool `json:"complete"`
			DeleteCalls int  `json:"delete_calls"`
		} `json:"preview"`
		Items []struct {
			AccountID      string  `json:"account_id"`
			ConversationID string  `json:"conversation_id"`
			Origin         string  `json:"origin"`
			Evidence       string  `json:"evidence"`
			LastActivityAt *string `json:"last_activity_at"`
			Protection     struct {
				Generating     bool `json:"generating"`
				Leased         bool `json:"leased"`
				UsableCursor   bool `json:"usable_cursor"`
				Committing     bool `json:"committing"`
				CleanupPending bool `json:"cleanup_pending"`
			} `json:"protection"`
			ExpectedClass string `json:"expected_class"`
		} `json:"items"`
		ExpectedCounts map[string]int `json:"expected_counts"`
		PostPreview    struct {
			ExpectedInOldBatch bool `json:"expected_in_old_batch"`
		} `json:"post_preview_item"`
		AllMode struct {
			Enabled      bool     `json:"enabled"`
			ReasonCode   string   `json:"reason_code"`
			ServerStatus int      `json:"server_status"`
			UIDisabled   bool     `json:"ui_disabled"`
			OfficialURLs []string `json:"official_urls"`
		} `json:"all_mode"`
	}
	readJSON(t, "fixtures/conversations-mixed-active-cache.json", &fixture)
	if !fixture.Preview.Complete || fixture.Preview.DeleteCalls != 0 {
		t.Fatal("preview must be complete and have zero delete calls")
	}

	actualCounts := make(map[string]int)
	keys := make(map[string]bool)
	conversationIDs := make(map[string]int)
	for _, item := range fixture.Items {
		class := "candidate"
		switch {
		case item.Origin != "gateway" || item.Evidence != "gateway_created":
			class = "excluded_origin"
		case item.LastActivityAt == nil:
			class = "excluded_time_unknown"
		case item.Protection.Generating || item.Protection.Leased ||
			item.Protection.UsableCursor || item.Protection.Committing ||
			item.Protection.CleanupPending:
			class = "skipped_protected"
		}
		if class != item.ExpectedClass {
			t.Errorf("%s/%s: class=%s want %s", item.AccountID,
				item.ConversationID, class, item.ExpectedClass)
		}
		actualCounts[class]++
		keys[item.AccountID+"\x00"+item.ConversationID] = true
		conversationIDs[item.ConversationID]++
	}
	if len(keys) != len(fixture.Items) {
		t.Error("account+conversation composite keys are not unique")
	}
	if conversationIDs["conv_same"] != 2 {
		t.Error("cross-account same-ID fixture is missing")
	}
	if actualCounts["candidate"] != fixture.ExpectedCounts["candidates"] ||
		actualCounts["skipped_protected"] != fixture.ExpectedCounts["protected"] ||
		actualCounts["excluded_origin"] != fixture.ExpectedCounts["excluded_origin"] ||
		actualCounts["excluded_time_unknown"] != fixture.ExpectedCounts["excluded_time_unknown"] {
		t.Errorf("counts=%+v want %+v", actualCounts, fixture.ExpectedCounts)
	}
	if fixture.PostPreview.ExpectedInOldBatch {
		t.Error("new item must not enter an old preview")
	}
	all := fixture.AllMode
	if all.Enabled || !all.UIDisabled || all.ServerStatus != 503 ||
		all.ReasonCode != "GEMINI_WEB_HISTORY_API_UNAVAILABLE" || len(all.OfficialURLs) != 3 {
		t.Errorf("C2 disable contract mismatch: %+v", all)
	}
}

func TestFrozenDocumentsAndAdapter(t *testing.T) {
	api := readText(t, "api.md")
	for _, required := range []string{
		"/v1/usage", "/v1/usage/history", "/v1/usage/quota",
		"/api/admin/usage/quota", "/api/admin/usage/quota/refresh",
		"/api/admin/conversations/capabilities", "/api/admin/conversations/preview",
		"/api/admin/conversations/jobs", "/api/admin/usage/clear",
		"Cache-Control: no-store", "X-CSRF-Token", "ROBIN_APIKEY_INVALID",
		"GEMINI_WEB_HISTORY_API_UNAVAILABLE", "https://myactivity.google.com/product/gemini",
		"usage_query_enabled", "conversation_cleanup_enabled",
	} {
		if !strings.Contains(api, required) {
			t.Errorf("api.md missing %q", required)
		}
	}

	integration := readText(t, "integration.md")
	for _, required := range []string{
		"NewSuccessEvent", "NewServerWithDependencies", "recordTurnUsageV2",
		"普通 `ExecuteTurn` 不自动接受条款", "原子写盘成功才替换活动状态",
		"15 秒心跳不得提前提交 200", "Protector", "R 合入后",
	} {
		if !strings.Contains(integration, required) {
			t.Errorf("integration.md missing %q", required)
		}
	}

	adapter := readText(t, "../cc-switch/robin2api-usage.js")
	for _, required := range []string{"{{apiKey}}", "{{baseUrl}}", "/v1/usage/quota"} {
		if !strings.Contains(adapter, required) {
			t.Errorf("adapter missing %q", required)
		}
	}
	for _, forbidden := range []string{"process.env", "require(", "isValid:", "isValid ="} {
		if strings.Contains(adapter, forbidden) {
			t.Errorf("adapter contains forbidden content %q", forbidden)
		}
	}
	if !strings.Contains(readText(t, "../cc-switch/README.md"), "目标客户端未实测") {
		t.Error("CC Switch target client must be marked untested")
	}
	for _, path := range []string{
		"../cc-switch/research/cc-switch-capability.md",
		"../cc-switch/research/gemini-capability.md",
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("research copy %s: %v", path, err)
		}
	}
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}
