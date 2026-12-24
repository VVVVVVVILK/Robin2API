package usage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRollbackIsolatedUsageData covers RB-01 to RB-05 on synthetic data only.
func TestRollbackIsolatedUsageData(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, storageFileName)
	legacy := `{"version":1,"all_time":{"requests":3,"input_tokens":30,"output_tokens":9,"cached_tokens":0,"total_tokens":39},"daily":{"2026-12-21":{"date":"2026-12-21","requests":3,"input_tokens":30,"output_tokens":9,"cached_tokens":0,"total_tokens":39}},"recent":[]}`
	if err := os.WriteFile(legacyPath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	legacySHA := shaOf(t, legacyPath)

	// RB-01/RB-02: first migration writes v2, legacy totals stay unassigned and byte-identical.
	s := openTestStore(t, dir, func() time.Time { return testNow })
	ctx := context.Background()
	appended := testEvent(t, "ev-rb-1", "req-rb-1", "key-rb", "acct-rb", "model-rb", 11, 2, 3,
		testNow.Add(-time.Second), testNow)
	if err := s.RecordSuccess(ctx, appended); err != nil {
		t.Fatal(err)
	}
	report, err := s.Report(ctx, Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if report.LegacyUnassigned == nil || report.LegacyUnassigned.TotalTokens != 39 || len(report.ByKey) != 1 || report.ByKey[0].TotalTokens != 13 {
		t.Fatalf("legacy unassigned/bykey mismatch: %+v", report)
	}
	keyReport, err := s.Report(ctx, Query{CurrentKeyID: "key-rb", Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if keyReport.Totals.AllTimeTotalTokens != 13 || keyReport.LegacyUnassigned != nil {
		t.Fatalf("business key saw legacy bucket: %+v", keyReport)
	}
	if shaOf(t, legacyPath) != legacySHA {
		t.Fatal("legacy usage.json was modified by migration/append")
	}
	v2Path := filepath.Join(dir, V2StorageFileName)
	v2Raw, err := os.ReadFile(v2Path)
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		SchemaVersion int `json:"schema_version"`
		Migration     struct {
			MigrationVersion int  `json:"migration_version"`
			Completed        bool `json:"completed"`
		} `json:"migration"`
	}
	if err := json.Unmarshal(v2Raw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.SchemaVersion != StorageSchemaVersion || meta.Migration.MigrationVersion != 1 || !meta.Migration.Completed {
		t.Fatalf("migration metadata: %+v", meta)
	}

	// RB-01 second startup must not double events or legacy buckets.
	s2 := openTestStore(t, dir, func() time.Time { return testNow })
	r2, err := s2.Report(ctx, Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if r2.Totals.AllTimeTotalTokens != 52 || r2.Totals.AllTimeRequests != 4 {
		t.Fatalf("second open doubled totals: %+v", r2.Totals)
	}
	v2AfterSecond, _ := os.ReadFile(v2Path)
	if string(v2AfterSecond) != string(v2Raw) {
		t.Fatal("second startup rewrote v2 file")
	}

	// RB-03: write/rename failure leaves in-memory view and both files unchanged.
	beforeV2 := shaOf(t, v2Path)
	beforeLegacy := shaOf(t, legacyPath)
	s2.writeAtomic = func(string, []byte) error { return errors.New("rename/write failure") }
	failed := testEvent(t, "ev-rb-fail", "req-rb-fail", "key-rb", "acct-rb", "model-rb", 1, 1, 0,
		testNow.Add(-time.Second), testNow)
	if err := s2.RecordSuccess(ctx, failed); !errors.Is(err, ErrPersistence) {
		t.Fatalf("expected persistence error, got %v", err)
	}
	if shaOf(t, v2Path) != beforeV2 || shaOf(t, legacyPath) != beforeLegacy {
		t.Fatal("failed write changed files")
	}
	r3, err := s2.Report(ctx, Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if r3.Totals.AllTimeTotalTokens != 52 || r3.Persistence == nil || r3.Persistence.State != HealthUnhealthy {
		t.Fatalf("failed write published or health missing: %+v", r3)
	}

	// RB-04: higher schema version must refuse overwrite.
	futureDir := t.TempDir()
	futurePath := filepath.Join(futureDir, V2StorageFileName)
	futureBody := `{"schema_version":99,"tracking_since":"2026-12-22T00:00:00Z"}`
	if err := os.WriteFile(futurePath, []byte(futureBody), 0o600); err != nil {
		t.Fatal(err)
	}
	future := openTestStore(t, futureDir, func() time.Time { return testNow })
	futureEv := testEvent(t, "ev-future", "req-future", "key-rb", "acct-rb", "model-rb", 1, 1, 0,
		testNow.Add(-time.Second), testNow)
	if err := future.RecordSuccess(ctx, futureEv); err == nil {
		t.Fatal("future version accepted write")
	}
	if err := future.Clear(); !errors.Is(err, ErrFutureVersion) {
		t.Fatalf("future version clear error = %v", err)
	}
	if raw, _ := os.ReadFile(futurePath); string(raw) != futureBody {
		t.Fatal("future version file overwritten")
	}

	// RB-05: clear only usage storage and does not touch unrelated state files.
	unrelated := filepath.Join(dir, "quota.json")
	if err := os.WriteFile(unrelated, []byte(`{"synthetic":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	unrelatedSHA := shaOf(t, unrelated)
	clean := openTestStore(t, dir, func() time.Time { return testNow })
	if err := clean.Clear(); err != nil {
		t.Fatal(err)
	}
	cleared, err := openTestStore(t, dir, func() time.Time { return testNow }).Report(ctx, Query{Admin: true, Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Totals.AllTimeRequests != 0 || cleared.Totals.TotalTokens != 0 {
		t.Fatalf("clear left usage: %+v", cleared.Totals)
	}
	if shaOf(t, unrelated) != unrelatedSHA {
		t.Fatal("usage clear modified unrelated file")
	}
	// legacy usage.json is also reset on clear for rollback compatibility.
	if shaOf(t, legacyPath) == legacySHA {
		t.Fatal("legacy usage.json not cleared")
	}
}

func shaOf(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
