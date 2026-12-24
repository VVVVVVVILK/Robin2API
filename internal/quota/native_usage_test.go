package quota

import (
	"testing"
	"time"
)

func TestNativeMeanWindows(t *testing.T) {
	now := time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC)
	reset5hEarly := now.Add(2 * time.Hour)
	reset5hLate := now.Add(4 * time.Hour)
	reset5hPast := now.Add(-10 * time.Minute)
	resetWeekEarly := now.Add(48 * time.Hour)
	resetWeekLate := now.Add(96 * time.Hour)
	makeWin := func(id, label string, u float64, reset *time.Time) Window {
		r := 100 - u
		return Window{WindowID: id, Label: label, Source: SourceProvider, Unit: "percent", Kind: "gxu_usage", Semantics: "confirmed", UsedPercent: &u, RemainingPercent: &r, ResetAt: reset}
	}
	a := accountResult{ref: AccountRef{Weight: 4}, hasGood: true, snap: Snapshot{Source: SourceProvider, ObservedAt: &now, Windows: []Window{makeWin("gxu_1", "5h额度", 10, &reset5hLate), makeWin("gxu_2", "周额度", 0, &resetWeekLate)}}}
	b := accountResult{ref: AccountRef{Weight: 4}, hasGood: true, snap: Snapshot{Source: SourceProvider, ObservedAt: &now, Windows: []Window{makeWin("gxu_2", "周额度", 100, &resetWeekEarly), makeWin("gxu_1", "5h额度", 50, &reset5hEarly)}}}
	view := func() View { return buildView(ScopeSharedPool, []accountResult{a, b}) }
	v := view()
	if len(v.Windows) != 2 || *v.Windows[0].RemainingPercent != 70 || *v.Windows[1].RemainingPercent != 50 || v.Windows[0].Kind != "plan_weighted" || v.Windows[0].Total != nil || v.Windows[0].Label != "5h额度" || v.Windows[1].Label != "周额度" {
		t.Fatalf("%+v", v)
	}
	if v.Windows[0].ResetAt == nil || !v.Windows[0].ResetAt.Equal(reset5hEarly) {
		t.Fatalf("5h reset=%v want %v", v.Windows[0].ResetAt, reset5hEarly)
	}
	if v.Windows[1].ResetAt == nil || !v.Windows[1].ResetAt.Equal(resetWeekEarly) {
		t.Fatalf("week reset=%v want %v", v.Windows[1].ResetAt, resetWeekEarly)
	}
	// Past reset should not beat upcoming reset when both exist.
	c := accountResult{ref: AccountRef{Weight: 4}, hasGood: true, snap: Snapshot{Source: SourceProvider, ObservedAt: &now, Windows: []Window{makeWin("gxu_1", "5h额度", 0, &reset5hPast), makeWin("gxu_2", "周额度", 0, nil)}}}
	v3 := buildView(ScopeSharedPool, []accountResult{a, b, c})
	if v3.Windows[0].ResetAt == nil || !v3.Windows[0].ResetAt.Equal(reset5hEarly) {
		t.Fatalf("past reset should not override upcoming: %v", v3.Windows[0].ResetAt)
	}
	a.snap.Windows[0].ResetAt = &reset5hPast
	b.snap.Windows[1].ResetAt = &now
	if view().Windows[0].ResetAt != nil {
		t.Fatal("past resets must not be shown")
	}
	// All nil reset_at stays nil.
	a.snap.Windows[0].ResetAt = nil
	b.snap.Windows[1].ResetAt = nil
	if vNil := view(); vNil.Windows[0].ResetAt != nil {
		t.Fatalf("nil resets should stay nil: %v", vNil.Windows[0].ResetAt)
	}
	a.snap.Windows[0].ResetAt = &reset5hLate
	b.snap.Windows[1].ResetAt = &reset5hEarly
	b.ref.Weight = 20
	if x := view(); *x.Windows[0].RemainingPercent != 56.7 {
		t.Fatal("5x")
	}
	b.ref.Weight = 80
	if x := view(); *x.Windows[0].RemainingPercent != 51.9 {
		t.Fatal("20x")
	}
	b.ref.Weight = 0
	if x := view(); !x.Partial || len(x.Windows) != 0 {
		t.Fatal("unknown plan")
	}
	b.ref.Weight = 4
	b.snap.Windows[0].RemainingPercent = nil
	if x := view(); !x.Partial || len(x.Windows) > 0 {
		t.Fatal("incomplete")
	}
	b.hasGood = false
	if x := view(); !x.Partial || len(x.Windows) > 0 {
		t.Fatal("missing")
	}
}
