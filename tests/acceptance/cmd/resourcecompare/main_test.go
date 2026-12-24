package main

import (
	"math"
	"testing"
)

func TestPercentileNearestRank(t *testing.T) {
	values := make([]float64, 100)
	for i := range values {
		values[i] = float64(100 - i)
	}
	if got := percentile(values, 0.50); got != 50 {
		t.Fatalf("P50=%v，要求 50", got)
	}
	if got := percentile(values, 0.95); got != 95 {
		t.Fatalf("P95=%v，要求 95", got)
	}
	if got := percentile(values, 0.99); got != 99 {
		t.Fatalf("P99=%v，要求 99", got)
	}
}

func TestFinalizeComputesProcessAndLatencyDeltas(t *testing.T) {
	document := sampleDocument{
		SchemaVersion: 1, Platform: "linux/arm64", MemoryLimitBytes: memory256MiB,
		TicksPerSecond: 100, GoTestExit: 0,
		Load: loadSignature{Test: "TestLiveResourceWorkload", Requests: 3, Concurrency: 1},
		Samples: []resourceSample{
			{ElapsedMS: 0, RSSBytes: 10, CPUTicks: 100, WriteBytes: 1000, DataDirBytes: 200},
			{ElapsedMS: 1000, RSSBytes: 30, CPUTicks: 150, WriteBytes: 1600, DataDirBytes: 300},
			{ElapsedMS: 2000, RSSBytes: 20, CPUTicks: 200, WriteBytes: 2000, DataDirBytes: 250},
		},
	}
	summary, err := finalize(document, []metricLine{{Status: 200, LatencyMS: 30}, {Status: 200, LatencyMS: 10}, {Status: 200, LatencyMS: 20}})
	if err != nil {
		t.Fatalf("finalize：%v", err)
	}
	if summary.MaxRSSBytes != 30 || summary.P95RSSBytes != 30 || summary.WriteBytesDelta != 1000 || summary.MaxDataDirBytes != 300 {
		t.Fatalf("资源增量错误：%+v", summary)
	}
	if math.Abs(summary.CPUPercent-50) > 0.001 || summary.P95LatencyMS != 30 || summary.RequestCount != 3 {
		t.Fatalf("CPU/P95 计算错误：%+v", summary)
	}
}

func TestFinalizeRejectsNonLinuxOrFailedWorkload(t *testing.T) {
	base := sampleDocument{SchemaVersion: 1, Platform: "windows/amd64", GoTestExit: 0}
	if _, err := finalize(base, []metricLine{{LatencyMS: 1}}); err == nil {
		t.Fatal("Windows 样本不得生成 Linux ARM64 实测摘要")
	}
	base.Platform = "linux/arm64"
	base.MemoryLimitBytes = memory256MiB
	base.GoTestExit = 1
	if _, err := finalize(base, []metricLine{{LatencyMS: 1}}); err == nil {
		t.Fatal("失败或 BLOCKED 负载不得生成通过摘要")
	}
}

func TestCompareRequiresSameLoadAndRollbackEvidence(t *testing.T) {
	load := loadSignature{Test: "TestLiveResourceWorkload", Requests: 100, Concurrency: 4}
	baseline := resourceSummary{Platform: "linux/arm64", MemoryLimitBytes: memory256MiB, Load: load, MaxRSSBytes: 100, P95LatencyMS: 10}
	candidate := baseline
	candidate.Load.Requests = 101
	report := compareSummaries(baseline, candidate, 10, 20)
	if report.LoadMatched || report.Passed || report.Status != "blocked_rollback_evidence" {
		t.Fatalf("不同负载或缺失回退证据不得通过：%+v", report)
	}
	candidate = baseline
	baseline.Rollback = rollbackEvidence{Checked: true, Passed: true}
	candidate.Rollback = rollbackEvidence{Checked: true, Passed: true}
	report = compareSummaries(baseline, candidate, 10, 20)
	if !report.Passed || report.Status != "passed" {
		t.Fatalf("相同负载、无回归且回退证据完整应通过：%+v", report)
	}
	candidate.P95LatencyMS = 31
	report = compareSummaries(baseline, candidate, 10, 20)
	if report.ResourcePassed || report.Status != "failed" {
		t.Fatalf("P95 超阈值必须失败：%+v", report)
	}
}
