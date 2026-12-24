package gateway

import (
	"github.com/vilk/robin2api/internal/oauth"
	"math"
	"testing"
	"time"
)

func TestNativeUsageDirection(t *testing.T) {
	rows, e := oauth.DecodeUsageInfo(buildTestUsageFrame("Current usage", 0.625)[5:])
	if e != nil || len(rows) != 1 {
		t.Fatal(e)
	}
	resetStr := "2026-12-23T15:31:13.677867Z"
	rows[0].ProviderTimestamp = resetStr
	info := oauth.QuotaInfo{Source: "official", Provider: "robin-native", Status: "ok", UsageRows: rows}
	get := func() bool {
		w := buildQuotaSnapshotFromUsageInfo(info, time.Now()).Windows[0]
		return w.Semantics == "confirmed" && w.RemainingPercent != nil
	}
	w := buildQuotaSnapshotFromUsageInfo(info, time.Now()).Windows[0]
	wantReset, _ := time.Parse(time.RFC3339Nano, resetStr)
	if !get() || *w.RemainingPercent != 37.5 || *w.UsedPercent != 62.5 || w.Total != nil || w.ResetAt == nil || !w.ResetAt.Equal(wantReset) || w.WindowID != "gxu_1" || w.Label != "5h额度" || rows[0].Label != "Current usage" {
		t.Fatalf("%+v", w)
	}
	rows[0].ProviderTimestamp = "not-a-time"
	if wBad := buildQuotaSnapshotFromUsageInfo(info, time.Now()).Windows[0]; wBad.ResetAt != nil {
		t.Fatalf("invalid timestamp should produce nil reset_at: %+v", wBad)
	}
	rows[0].ProviderTimestamp = ""
	info.Provider = "other"
	if get() {
		t.Fatal("unverified source")
	}
	info.Provider = "robin-native"
	info.UsageRows = append(rows, rows[0])
	if get() {
		t.Fatal("duplicate")
	}
	info.UsageRows = rows
	rows[0].Label = "Weekly limit"
	if get() {
		t.Fatal("type mismatch")
	}
	*rows[0].GroupType = 2
	if usageWindowLabel(rows[0]) != "周额度" {
		t.Fatalf("weekly label=%q want 周额度", usageWindowLabel(rows[0]))
	}
	if w2 := buildQuotaSnapshotFromUsageInfo(info, time.Now()).Windows[0]; w2.Semantics != "confirmed" || w2.Label != "周额度" || w2.WindowID != "gxu_2" {
		t.Fatalf("weekly: %+v", w2)
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), -1, 101} {
		*rows[0].ProviderPercent = v
		if get() {
			t.Fatal("invalid percentage")
		}
	}
	rows[0].ProviderPercent = nil
	if get() {
		t.Fatal("absent")
	}
}
