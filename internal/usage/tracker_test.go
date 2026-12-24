package usage

import (
	"sync"
	"testing"
	"time"
)

func TestTrackerConcurrentMultiDayPersistenceAndClear(t *testing.T) {
	dir := t.TempDir()
	tr, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	baseNow := time.Date(2026, 12, 17, 15, 0, 0, 0, time.Local)

	// 1. 超过 30 天的旧记录应被自动裁剪
	tr.nowFunc = func() time.Time { return baseNow.AddDate(0, 0, -35) }
	tr.Record(Record{Model: "gemini-neon", AccountLabel: "old", Protocol: "openai", InputTokens: 500, OutputTokens: 100})

	// 2. 10 天前记录：应出现在 14/30 天报告中，不出现在 7 天报告中
	tr.nowFunc = func() time.Time { return baseNow.AddDate(0, 0, -10) }
	tr.Record(Record{Model: "gemini-carbon", AccountLabel: "u1", Protocol: "anthropic", InputTokens: 1000, OutputTokens: 400, CachedTokens: 200})

	// 3. 今天并发写入（8 goroutines × 10 次 = 80 条），验证线程安全、最近明细封顶 50 条与模型聚合
	tr.nowFunc = func() time.Time { return baseNow }
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			model := "gemini-neon"
			proto := "openai"
			if id%2 == 1 {
				model = "gemini-hydrogen"
				proto = "responses"
			}
			for i := 0; i < 10; i++ {
				tr.Record(Record{
					Model:        model,
					AccountLabel: MaskAccountLabel("", "pilot@example.com", "acc_1"),
					Protocol:     proto,
					InputTokens:  100,
					OutputTokens: 50,
					CachedTokens: 25,
				})
			}
		}(g)
	}
	wg.Wait()

	rep7 := tr.Report(7)
	if rep7.Days != 7 || len(rep7.Daily) != 7 {
		t.Fatalf("expected 7 daily entries, got days=%d len=%d", rep7.Days, len(rep7.Daily))
	}
	if rep7.Totals.Requests != 80 || rep7.Totals.InputTokens != 8000 || rep7.Totals.OutputTokens != 4000 || rep7.Totals.CachedTokens != 2000 || rep7.Totals.TotalTokens != 12000 {
		t.Fatalf("unexpected 7-day totals: %+v", rep7.Totals)
	}
	if rep7.Totals.CacheHitRate != 25.0 {
		t.Fatalf("expected cache hit rate 25.0%%, got %.1f%%", rep7.Totals.CacheHitRate)
	}
	if len(rep7.Recent) != 50 {
		t.Fatalf("expected Recent capped at 50, got %d", len(rep7.Recent))
	}
	if rep7.Recent[0].AccountLabel != "pi***@example.com" {
		t.Fatalf("expected masked email label, got %q", rep7.Recent[0].AccountLabel)
	}
	if len(rep7.ByModel) != 2 || rep7.ByModel[0].TotalTokens != 6000 || rep7.ByModel[0].SharePercent != 50.0 {
		t.Fatalf("unexpected 7-day by_model: %+v", rep7.ByModel)
	}

	// 14 天报告应包含 10 天前的 gemini-carbon 记录
	rep14 := tr.Report(14)
	if rep14.Totals.Requests != 81 || rep14.Totals.TotalTokens != 13400 || len(rep14.ByModel) != 3 {
		t.Fatalf("unexpected 14-day report: totals=%+v models=%+v", rep14.Totals, rep14.ByModel)
	}

	// 30 天报告不应包含 35 天前已裁剪的桶
	rep30 := tr.Report(30)
	if rep30.Totals.Requests != 81 || len(rep30.Daily) != 30 {
		t.Fatalf("expected 30-day report to exclude -35d pruned bucket, got totals=%+v len=%d", rep30.Totals, len(rep30.Daily))
	}

	// 4. 重启后从 usage.json 完整恢复
	tr2, err := Open(dir)
	if err != nil {
		t.Fatalf("Re-open usage.json failed: %v", err)
	}
	tr2.nowFunc = func() time.Time { return baseNow }
	reloaded := tr2.Report(14)
	if reloaded.Totals.Requests != 81 || reloaded.Totals.TotalTokens != 13400 || len(reloaded.Recent) != 50 {
		t.Fatalf("persisted usage mismatch after reload: totals=%+v recent=%d", reloaded.Totals, len(reloaded.Recent))
	}

	// 5. 清空记录并确认落盘生效
	if err := tr2.Clear(); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	tr3, err := Open(dir)
	if err != nil {
		t.Fatalf("Open after clear: %v", err)
	}
	tr3.nowFunc = func() time.Time { return baseNow }
	afterClear := tr3.Report(30)
	if afterClear.Totals.Requests != 0 || afterClear.Totals.TotalTokens != 0 || afterClear.Totals.AllTimeRequests != 0 || len(afterClear.Recent) != 0 {
		t.Fatalf("expected empty usage after Clear, got %+v", afterClear)
	}
}

func TestMaskAccountLabel(t *testing.T) {
	if got := MaskAccountLabel("主号Pro", "a@b.com", "acc_1"); got != "主号Pro" {
		t.Fatalf("custom label should stay intact, got %q", got)
	}
	if got := MaskAccountLabel("", "alice@example.com", "acc_1"); got != "al***@example.com" {
		t.Fatalf("email should be masked, got %q", got)
	}
	if got := MaskAccountLabel("", "", "acc_99"); got != "acc_99" {
		t.Fatalf("fallback ID expected, got %q", got)
	}
}

func TestTrackerAsiaShanghaiDayBucketingAndResetMemory(t *testing.T) {
	dir := t.TempDir()
	tr, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// 2026-12-23 17:30 UTC is 2026-12-24 01:30 Asia/Shanghai.
	utcTime := time.Date(2026, 12, 23, 17, 30, 0, 0, time.UTC)
	tr.nowFunc = func() time.Time { return utcTime }
	if err := tr.RecordWithError(Record{Model: "gemini-neon", AccountLabel: "u1", Protocol: "openai", InputTokens: 10, OutputTokens: 5}); err != nil {
		t.Fatalf("RecordWithError: %v", err)
	}
	rep := tr.Report(7)
	if rep.Totals.Requests != 1 || len(rep.Daily) == 0 || rep.Daily[len(rep.Daily)-1].Date != "2026-12-24" {
		t.Fatalf("expected Asia/Shanghai date 2026-12-24, got %+v", rep.Daily)
	}

	// ResetMemory clears in-memory state without calling writeAtomic.
	writes := 0
	tr.writeAtomic = func(path string, data []byte) error {
		writes++
		return nil
	}
	tr.ResetMemory()
	if writes != 0 {
		t.Fatalf("expected ResetMemory to avoid disk writes, got %d", writes)
	}
	after := tr.Report(7)
	if after.Totals.Requests != 0 || after.Totals.AllTimeRequests != 0 {
		t.Fatalf("expected zeroed memory report after ResetMemory, got %+v", after.Totals)
	}
}
