package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/wire"
)

type acceptanceMatrix struct {
	SchemaVersion     int      `json:"schema_version"`
	PlanMappingStatus string   `json:"plan_mapping_status"`
	PlanSourceNote    string   `json:"plan_source_note"`
	Fixtures          []string `json:"fixtures"`
	Rows              []struct {
		ID                string   `json:"id"`
		Title             string   `json:"title"`
		Acceptance        string   `json:"acceptance"`
		Execution         string   `json:"execution"`
		Tests             []string `json:"tests"`
		Commands          []string `json:"commands"`
		PreparationStatus string   `json:"preparation_status"`
		BlockedReason     string   `json:"blocked_reason"`
	} `json:"rows"`
}

func TestAcceptanceMatrix(t *testing.T) {
	var matrix acceptanceMatrix
	readJSONFile(t, "matrix.json", &matrix)
	if matrix.SchemaVersion != 1 || matrix.PlanMappingStatus != "provisional_contract_mapping" || matrix.PlanSourceNote == "" {
		t.Fatal("矩阵必须显式保留 T01-T12 原计划缺失状态")
	}
	if len(matrix.Rows) != 12 {
		t.Fatalf("矩阵行数=%d，要求 12", len(matrix.Rows))
	}
	seen := make(map[string]bool)
	source, err := os.ReadFile("live_test.go")
	if err != nil {
		t.Fatalf("读取 live_test.go：%v", err)
	}
	defaultSource, err := os.ReadFile("matrix_test.go")
	if err != nil {
		t.Fatalf("读取 harness_default_test.go：%v", err)
	}
	allSource := append(append([]byte(nil), source...), defaultSource...)
	for index, row := range matrix.Rows {
		wantID := fmt.Sprintf("T%02d", index+1)
		if row.ID != wantID || seen[row.ID] {
			t.Errorf("第 %d 行 ID=%q，要求唯一 %s", index, row.ID, wantID)
		}
		seen[row.ID] = true
		if row.Title == "" || row.Acceptance == "" || len(row.Commands) == 0 {
			t.Errorf("%s 缺少标题、行为验收口径或执行命令", row.ID)
		}
		switch row.Execution {
		case "automatic", "manual", "mixed":
		default:
			t.Errorf("%s execution=%q 无效", row.ID, row.Execution)
		}
		if row.Execution == "automatic" && len(row.Tests) == 0 {
			t.Errorf("%s 标为 automatic 却没有自动测试", row.ID)
		}
		if row.PreparationStatus == "blocked" || row.PreparationStatus == "partial" {
			if row.BlockedReason == "" {
				t.Errorf("%s 缺少 blocked_reason", row.ID)
			}
		}
		for _, testName := range row.Tests {
			pattern := regexp.MustCompile(`func ` + regexp.QuoteMeta(testName) + `\(t \*testing\.T\)`)
			if !pattern.Match(allSource) {
				t.Errorf("%s 引用了不存在的测试 %s", row.ID, testName)
			}
		}
		t.Logf("%s %s：%s；%s", row.ID, row.Title, row.PreparationStatus, row.BlockedReason)
	}
	for _, fixture := range matrix.Fixtures {
		var content map[string]any
		readJSONFile(t, filepath.Clean(fixture), &content)
		if content["synthetic"] != true {
			t.Errorf("fixture %s 未标记 synthetic=true", fixture)
		}
	}
}

func TestHarnessSyntheticFixtures(t *testing.T) {
	paths := []string{
		filepath.Join("..", "..", "docs", "contracts", "fixtures", "usage-dual-key-timezone.json"),
		filepath.Join("..", "..", "docs", "contracts", "fixtures", "quota-partial-unavailable.json"),
		filepath.Join("..", "..", "docs", "contracts", "fixtures", "conversations-mixed-active-cache.json"),
		filepath.Join("..", "..", "docs", "cc-switch", "fixtures", "cc-switch-cases.json"),
	}
	for _, path := range paths {
		var fixture map[string]any
		readJSONFile(t, path, &fixture)
		if fixture["synthetic"] != true {
			t.Errorf("%s 不是显式合成数据", path)
		}
	}
}

// TestHarnessFixtureBackedMockQuota 只验证 harness 能复用冻结 fixture；不断言产品路由通过。
func TestHarnessFixtureBackedMockQuota(t *testing.T) {
	var fixture struct {
		Synthetic        bool `json:"synthetic"`
		ExpectedBusiness struct {
			State   string `json:"state"`
			Stale   bool   `json:"stale"`
			Partial bool   `json:"partial"`
			AsOf    string `json:"as_of"`
			Windows []any  `json:"windows"`
		} `json:"expected_business"`
	}
	readJSONFile(t, filepath.Join("..", "..", "docs", "contracts", "fixtures", "quota-partial-unavailable.json"), &fixture)
	if !fixture.Synthetic {
		t.Fatal("quota fixture 必须为合成数据")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/usage/quota" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(fixture.ExpectedBusiness)
	}))
	defer server.Close()
	resp, err := server.Client().Get(server.URL + "/v1/usage/quota")
	if err != nil {
		t.Fatalf("读取 fixture mock：%v", err)
	}
	defer resp.Body.Close()
	var decoded struct {
		State   string `json:"state"`
		Stale   bool   `json:"stale"`
		Partial bool   `json:"partial"`
		AsOf    string `json:"as_of"`
		Windows []any  `json:"windows"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		t.Fatalf("解析 fixture mock：%v", err)
	}
	if resp.Header.Get("Cache-Control") != "no-store" || decoded.State != "stale" || !decoded.Stale || !decoded.Partial || decoded.AsOf != fixture.ExpectedBusiness.AsOf || len(decoded.Windows) != 0 {
		t.Fatalf("fixture mock 未保留 stale/partial/null 聚合语义：%+v headers=%v", decoded, resp.Header)
	}
}

// TestLegacyImmediateCleanupSingleDelete 是真实基线行为验收，不是模拟器自检。
func TestLegacyImmediateCleanupSingleDelete(t *testing.T) {
	h := newInProcessHarness(t)
	h.chat(t, "alpha")
	deadline := time.Now().Add(2 * time.Second)
	for h.deleteCalls() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := h.deleteCalls(); got != 1 {
		t.Fatalf("单次旧即时清理删除调用=%d，要求恰好 1", got)
	}
	time.Sleep(150 * time.Millisecond)
	if got := h.deleteCalls(); got != 1 {
		t.Fatalf("旧即时清理与后续路径发生重复删除，调用=%d", got)
	}
	if got := h.processQueryCalls(); got != 1 {
		t.Fatalf("合成推理 ProcessQuery 调用=%d，要求 1", got)
	}
}

func TestMockUpstreamRejectsUnknownRPC(t *testing.T) {
	upstream := newMockUpstream()
	defer upstream.server.Close()
	resp, err := upstream.server.Client().Get(upstream.server.URL + "/synthetic/unknown")
	if err != nil {
		t.Fatalf("请求未知 RPC：%v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("未知 RPC status=%d，要求 404", resp.StatusCode)
	}
	if upstream.count(wire.RPCDeleteConversation) != 0 {
		t.Fatal("未知 RPC 不得增加删除计数")
	}
}
