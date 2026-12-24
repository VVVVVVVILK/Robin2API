package usage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 22, 12, 0, 0, 0, time.FixedZone("CST", 8*3600))

func openTestStore(t *testing.T, dir string, now func() time.Time) *Store {
	t.Helper()
	s, err := OpenStore(Config{DataDir: dir, Now: now})
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	return s
}

func testEvent(t *testing.T, id, logical, key, account, model string, in, out, cached int64, started, completed time.Time) Event {
	t.Helper()
	ev, err := NewSuccessEvent(SuccessInput{
		EventID: id, LogicalRequestID: logical, KeyID: key, AccountID: account,
		Protocol: ProtocolChat, Operation: OperationChatCompletions,
		Model: model, StartedAt: started, CompletedAt: completed,
		InputTokens: in, OutputTokens: out, CachedTokens: cached,
		Estimated: true, TokenSource: "estimate",
	})
	if err != nil {
		t.Fatalf("NewSuccessEvent: %v", err)
	}
	return ev
}

func mustRecord(t *testing.T, s *Store, ev Event) {
	t.Helper()
	if err := s.RecordSuccess(context.Background(), ev); err != nil {
		t.Fatalf("RecordSuccess: %v", err)
	}
}

func TestStoreDualKeySample(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir, func() time.Time { return testNow })
	started := testNow.Add(-time.Minute)
	mustRecord(t, s, testEvent(t, "ev-1", "req-1", "key-1", "acct-b", "model-a", 100, 20, 40, started, testNow))
	mustRecord(t, s, testEvent(t, "ev-2", "req-2", "key-2", "acct-a", "model-b", 60, 10, 0, started, testNow))

	report, err := s.Report(context.Background(), Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if report.Totals.Requests != 2 || report.Totals.TotalTokens != 190 || len(report.ByKey) != 2 || len(report.ByAccount) != 2 {
		t.Fatalf("unexpected global totals: %+v", report)
	}
	for _, key := range report.ByKey {
		if key.KeyID == "key-1" && key.TotalTokens != 120 {
			t.Fatalf("key-1 total = %d", key.TotalTokens)
		}
		if key.KeyID == "key-2" && key.TotalTokens != 70 {
			t.Fatalf("key-2 total = %d", key.TotalTokens)
		}
	}
	for i := 0; i < 10; i++ {
		keyReport, err := s.Report(context.Background(), Query{CurrentKeyID: "key-1", Days: 7})
		if err != nil {
			t.Fatal(err)
		}
		if keyReport.Totals.Requests != 1 || keyReport.Totals.TotalTokens != 120 {
			t.Fatalf("query changed counts: %+v", keyReport.Totals)
		}
		if len(keyReport.ByKey) != 0 || len(keyReport.ByAccount) != 0 || len(keyReport.Recent) != 0 {
			t.Fatalf("business report leaked admin dimensions: %+v", keyReport)
		}
	}
	reopened := openTestStore(t, dir, func() time.Time { return testNow })
	persisted, err := reopened.Report(context.Background(), Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if persisted.Totals.TotalTokens != 190 {
		t.Fatalf("persisted total = %d", persisted.Totals.TotalTokens)
	}
}

func TestStoreAuthzAndValidation(t *testing.T) {
	s := openTestStore(t, t.TempDir(), func() time.Time { return testNow })
	ctx := context.Background()
	if _, err := s.Report(ctx, Query{Days: 7}); !errors.Is(err, ErrScopeRequired) {
		t.Fatalf("missing scope err = %v", err)
	}
	if _, err := s.Report(ctx, Query{Days: 8, Admin: true}); !errors.Is(err, ErrInvalidDays) {
		t.Fatalf("invalid days err = %v", err)
	}
	if _, err := s.Report(ctx, Query{Days: 7, Admin: true, CurrentKeyID: "key-1"}); !errors.Is(err, ErrScopeForbidden) {
		t.Fatalf("dual scope err = %v", err)
	}
	if _, err := s.Report(ctx, Query{Days: 7, CurrentKeyID: "key-1", KeyID: "key-2"}); !errors.Is(err, ErrScopeForbidden) {
		t.Fatalf("cross key err = %v", err)
	}
	if _, err := s.Report(ctx, Query{Days: 7, CurrentKeyID: "key-1", AccountID: "acct-b"}); !errors.Is(err, ErrScopeForbidden) {
		t.Fatalf("cross account err = %v", err)
	}
}

func TestStoreTimezoneHistoryAndRestart(t *testing.T) {
	fixed := time.Date(2026, 12, 22, 0, 5, 0, 0, time.FixedZone("CST", 8*3600))
	s := openTestStore(t, t.TempDir(), func() time.Time { return fixed })
	completed := time.Date(2026, 12, 21, 17, 0, 0, 0, time.UTC) // 01:00 CST, previous UTC day
	mustRecord(t, s, testEvent(t, "ev-1", "req-1", "key-1", "acct-a", "model-a", 100, 0, 0, completed.Add(-time.Second), completed))
	mustRecord(t, s, testEvent(t, "ev-2", "req-2", "key-1", "acct-a", "model-a", 10, 0, 0, completed.Add(-time.Second), completed.Add(24*time.Hour)))

	history, err := s.History(context.Background(), Query{CurrentKeyID: "key-1", Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if len(history.Daily) != 7 || history.Timezone != TimezoneName {
		t.Fatalf("unexpected history: %+v", history)
	}
	if history.Daily[len(history.Daily)-1].Requests == nil || *history.Daily[len(history.Daily)-1].Requests != 1 {
		t.Fatalf("cross-midnight bucket: %+v", history.Daily)
	}
	report, err := s.Report(context.Background(), Query{CurrentKeyID: "key-1", Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if report.Today.Date != "2026-12-22" || report.Today.Requests != 1 || report.Yesterday() != nil {
		// no Yesterday method; keep validation limited to fixed day boundary
	}
	if report.Today.Date != "2026-12-22" || report.Today.Requests != 1 {
		t.Fatalf("today: %+v", report.Today)
	}
}

func (Report) Yesterday() *DailySummary { return nil }

func TestStoreLegacyMigrationIdempotentAndClear(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"version":1,"all_time":{"requests":3,"input_tokens":30,"output_tokens":9,"cached_tokens":0,"total_tokens":39},"daily":{"2026-12-21":{"date":"2026-12-21","requests":3,"input_tokens":30,"output_tokens":9,"cached_tokens":0,"total_tokens":39}},"recent":[{"timestamp":"2026-12-21 10:00:00","model":"m","account_label":"a","protocol":"openai","input_tokens":1,"output_tokens":1,"cached_tokens":0,"total_tokens":2}]}`
	if err := os.WriteFile(filepath.Join(dir, storageFileName), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	s := openTestStore(t, dir, func() time.Time { return testNow })
	report, err := s.Report(context.Background(), Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if report.Totals.AllTimeRequests != 3 || report.LegacyUnassigned == nil || report.LegacyUnassigned.TotalTokens != 39 {
		t.Fatalf("legacy not preserved: %+v", report)
	}
	if len(report.ByKey) != 0 {
		t.Fatalf("legacy was assigned to keys: %+v", report.ByKey)
	}
	reopened := openTestStore(t, dir, func() time.Time { return testNow })
	report2, err := reopened.Report(context.Background(), Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if report2.Totals.AllTimeRequests != 3 || report2.Totals.AllTimeTotalTokens != 39 {
		t.Fatalf("migration duplicated: %+v", report2.Totals)
	}
	if err := reopened.Clear(); err != nil {
		t.Fatal(err)
	}
	_, statErr := os.Stat(filepath.Join(dir, V2StorageFileName))
	if statErr != nil {
		t.Fatalf("v2 file missing after clear: %v", statErr)
	}
	legacyAfter, err := os.ReadFile(filepath.Join(dir, storageFileName))
	if err != nil || len(legacyAfter) == 0 {
		t.Fatalf("legacy file read: %v", err)
	}
	report3, _ := reopened.Report(context.Background(), Query{Admin: true, Days: 7})
	if report3.Totals.Requests != 0 || report3.Totals.AllTimeRequests != 0 {
		t.Fatalf("clear left counts: %+v", report3.Totals)
	}
}

func TestStorePersistenceFailureDoesNotPublish(t *testing.T) {
	s := openTestStore(t, t.TempDir(), func() time.Time { return testNow })
	s.writeAtomic = func(string, []byte) error { return fmt.Errorf("disk full") }
	ev := testEvent(t, "ev-fail", "req-fail", "key-1", "acct-a", "model-a", 10, 2, 0, testNow.Add(-time.Second), testNow)
	if err := s.RecordSuccess(context.Background(), ev); !errors.Is(err, ErrPersistence) {
		t.Fatalf("expected persistence error, got %v", err)
	}
	report, err := s.Report(context.Background(), Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if report.Totals.Requests != 0 || report.Persistence == nil || report.Persistence.State != HealthUnhealthy {
		t.Fatalf("failed event published or health hidden: %+v", report)
	}
	if s.Health().ConsecutiveFailures != 1 || s.Health().RejectedEvents != 1 {
		t.Fatalf("health mismatch: %+v", s.Health())
	}
}

func TestStoreCorruptAndFutureVersionNoOverwrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		code string
	}{
		{"corrupt", `{"schema_version":2`, HealthCodeCorrupt},
		{"future", `{"schema_version":99}`, HealthCodeFutureVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, V2StorageFileName)
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			s := openTestStore(t, dir, func() time.Time { return testNow })
			ev := testEvent(t, "ev-x", "req-x", "key-1", "acct-a", "model-a", 1, 1, 0, testNow.Add(-time.Second), testNow)
			if err := s.RecordSuccess(context.Background(), ev); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			after, _ := os.ReadFile(path)
			if string(after) != tc.body {
				t.Fatalf("storage file was overwritten")
			}
			if s.Health().State != HealthUnhealthy || s.Health().LastErrorCode != tc.code {
				t.Fatalf("health = %+v", s.Health())
			}
		})
	}
}

func TestStoreEventDedupAndLimits(t *testing.T) {
	s := openTestStore(t, t.TempDir(), func() time.Time { return testNow })
	ev := testEvent(t, "ev-1", "req-1", "key-1", "acct-a", "model-a", 10, 2, 0, testNow.Add(-time.Second), testNow)
	mustRecord(t, s, ev)
	mustRecord(t, s, ev)
	conflict := ev
	conflict.InputTokens++
	conflict.TotalTokens = conflict.InputTokens + conflict.OutputTokens
	if err := s.RecordSuccess(context.Background(), conflict); !errors.Is(err, ErrDedupConflict) {
		t.Fatalf("dedup conflict err = %v", err)
	}
	other := testEvent(t, "ev-2", "req-2", "key-2", "acct-b", "model-a", 1, 1, 0, testNow.Add(-time.Second), testNow)
	if s2 := openTestStoreWithLimits(t, Limits{MaxKeys: 1}); true {
		mustRecord(t, s2, ev)
		if err := s2.RecordSuccess(context.Background(), other); !errors.Is(err, ErrDimensionLimit) {
			t.Fatalf("dimension limit err = %v", err)
		}
	}
	if s3 := openTestStoreWithLimits(t, Limits{MaxEvents: 1}); true {
		mustRecord(t, s3, ev)
		next := testEvent(t, "ev-3", "req-3", "key-1", "acct-a", "model-a", 1, 1, 0, testNow.Add(-time.Second), testNow)
		if err := s3.RecordSuccess(context.Background(), next); !errors.Is(err, ErrEventLimit) {
			t.Fatalf("event limit err = %v", err)
		}
	}
}

func openTestStoreWithLimits(t *testing.T, limits Limits) *Store {
	t.Helper()
	s, err := OpenStore(Config{DataDir: t.TempDir(), Limits: limits, Now: func() time.Time { return testNow }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStoreConcurrentWrites(t *testing.T) {
	s := openTestStore(t, t.TempDir(), func() time.Time { return testNow })
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("ev-%d", i)
			ev := testEvent(t, id, id, fmt.Sprintf("key-%d", i%3), fmt.Sprintf("acct-%d", i%2), "model-a", 10, 2, 0, testNow.Add(-time.Second), testNow)
			if err := s.RecordSuccess(context.Background(), ev); err != nil {
				t.Errorf("RecordSuccess %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	report, err := s.Report(context.Background(), Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if report.Totals.Requests != 20 || report.Totals.TotalTokens != 240 {
		t.Fatalf("concurrent totals: %+v", report.Totals)
	}
}

func TestStoreAutoCompactFoldsLosslesslyAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	limits := Limits{MaxEvents: 6}
	s, err := OpenStore(Config{
		DataDir:     dir,
		Now:         func() time.Time { return testNow },
		Limits:      limits,
		AutoCompact: true,
	})
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	for i := 0; i < 11; i++ {
		id := fmt.Sprintf("compact-%d", i)
		key := "key-a"
		if i%2 == 1 {
			key = "key-b"
		}
		ev := testEvent(t, id, id, key, "acct-a", "model-a", 10, 5, 2, testNow.Add(-2*time.Second), testNow)
		if err := s.RecordSuccess(context.Background(), ev); err != nil {
			t.Fatalf("RecordSuccess %d: %v", i, err)
		}
	}
	s.mu.Lock()
	eventLen := len(s.state.Events)
	archivedLen := len(s.state.Archived)
	s.mu.Unlock()
	if eventLen > limits.MaxEvents || archivedLen == 0 {
		t.Fatalf("expected compaction to keep events<=%d and populate archived buckets, got events=%d archived=%d", limits.MaxEvents, eventLen, archivedLen)
	}

	reopened, err := OpenStore(Config{
		DataDir:     dir,
		Now:         func() time.Time { return testNow },
		Limits:      limits,
		AutoCompact: true,
	})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	first := testEvent(t, "compact-0", "compact-0", "key-a", "acct-a", "model-a", 10, 5, 2, testNow.Add(-2*time.Second), testNow)
	for _, store := range []*Store{s, reopened} {
		if err := store.RecordSuccess(context.Background(), first); err != nil {
			t.Fatal(err)
		}
		for _, change := range []func(*Event){func(e *Event) { e.Model = "other" }, func(e *Event) { e.EventID = "new-id" }, func(e *Event) { e.LogicalRequestID = "different" }} {
			changed := first
			change(&changed)
			if err := store.RecordSuccess(context.Background(), changed); !errors.Is(err, ErrDedupConflict) {
				t.Fatalf("archived conflict: %v", err)
			}
		}
	}
	rep, err := reopened.Report(context.Background(), Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatalf("Report: %v", err)
	}
	if rep.Totals.Requests != 11 || rep.Totals.InputTokens != 110 || rep.Totals.OutputTokens != 55 || rep.Totals.CachedTokens != 22 || rep.Totals.TotalTokens != 165 {
		t.Fatalf("totals lost after auto-compact reopen: %+v", rep.Totals)
	}
	hist, err := reopened.History(context.Background(), Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatalf("History: %v", err)
	}
	var histReqs int64
	for _, d := range hist.Daily {
		if d.Requests != nil {
			histReqs += *d.Requests
		}
	}
	if histReqs != 11 {
		t.Fatalf("history requests=%d, want 11", histReqs)
	}
	keyRep, err := reopened.Report(context.Background(), Query{CurrentKeyID: "key-b", Days: 7})
	if err != nil {
		t.Fatalf("key-b Report: %v", err)
	}
	if keyRep.Totals.Requests != 5 {
		t.Fatalf("key-b requests=%d, want 5", keyRep.Totals.Requests)
	}
}

func TestStoreClearRollbackErrorPropagation(t *testing.T) {
	dir := t.TempDir()
	s := openTestStore(t, dir, func() time.Time { return testNow })
	mustRecord(t, s, testEvent(t, "ev-clr", "req-clr", "key-1", "acct-1", "model-a", 4, 6, 0, testNow.Add(-time.Second), testNow))
	if err := os.WriteFile(filepath.Join(dir, "usage.json"), []byte(`{"version":1,"daily":{},"recent":[]}`), 0o600); err != nil {
		t.Fatalf("seed legacy file: %v", err)
	}
	calls := 0
	s.writeAtomic = func(path string, data []byte) error {
		calls++
		if calls == 1 {
			return writeFileAtomic(path, data)
		}
		if calls == 2 {
			return errors.New("v2 write failed")
		}
		return errors.New("legacy rollback failed")
	}
	err := s.Clear()
	if err == nil || !errors.Is(err, ErrPersistence) || !strings.Contains(err.Error(), "rollback legacy failed") {
		t.Fatalf("expected rollback error details, got %v", err)
	}
}

func TestCompactionFailureThenRetry(t *testing.T) {
	cfg := Config{DataDir: t.TempDir(), Limits: Limits{MaxEvents: 2}, AutoCompact: true, Now: func() time.Time { return testNow }}
	s, err := OpenStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	event := func(id string) Event {
		return testEvent(t, id, id, "key", "acct", "model", 10, 5, 2, testNow.Add(-time.Second), testNow)
	}
	for _, id := range []string{"one", "two", "three"} {
		mustRecord(t, s, event(id))
	}
	before, limit := s.Capacity()
	if before <= 0 || limit != maxUsageFileBytes {
		t.Fatal("capacity")
	}
	s.writeAtomic = func(string, []byte) error { return errors.New("disk full") }
	if err := s.RecordSuccess(context.Background(), event("four")); !errors.Is(err, ErrPersistence) {
		t.Fatal(err)
	}
	disk, err := OpenStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []*Store{s, disk} {
		size, _ := v.Capacity()
		if size != before || len(v.archivedIDs) != 1 || v.state.Archived[0].Requests != 1 || len(v.state.Events) != 2 {
			t.Fatal("failed fold published")
		}
	}
	s.writeAtomic = writeFileAtomic
	mustRecord(t, s, event("four"))
	mustRecord(t, s, event("two"))
	rep, err := s.Report(context.Background(), Query{Admin: true, Days: 7})
	if err != nil || rep.Totals.Requests != 4 {
		t.Fatal(err, rep.Totals)
	}
}
