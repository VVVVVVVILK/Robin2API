package logging

import (
	"io"
	"testing"
)

func TestRingBufferLevelsAndSearch(t *testing.T) {
	l := New("debug", 3)
	l.SetOutput(io.Discard)

	l.Debug("Wire", "frame 1")
	l.Info("OAuth", "token refreshed")
	l.Warn("Scheduler", "reason-8 backoff")
	l.Error("Engine", "upstream timeout")

	// Ring capacity 3 should have evicted "frame 1"
	all := l.Query(10, "ALL", "")
	if len(all) != 3 || all[0].Module != "OAuth" || all[2].Level != "ERROR" {
		t.Fatalf("unexpected ring contents: %+v", all)
	}

	errs := l.Query(10, "ERROR", "timeout")
	if len(errs) != 1 || errs[0].Module != "Engine" {
		t.Fatalf("unexpected filtered logs: %+v", errs)
	}

	st := l.Stats()
	if st.WarnCount != 1 || st.ErrorCount != 1 {
		t.Fatalf("unexpected stats: %+v", st)
	}

	l.Clear()
	if len(l.Query(10, "", "")) != 0 {
		t.Fatal("Clear did not empty entries")
	}
}
