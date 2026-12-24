package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
)

const memory256MiB = int64(256 * 1024 * 1024)

type loadSignature struct {
	Test        string `json:"test"`
	Requests    int    `json:"requests"`
	Concurrency int    `json:"concurrency"`
	Harness     string `json:"harness"`
}

type rollbackEvidence struct {
	Checked bool   `json:"checked"`
	Passed  bool   `json:"passed"`
	Reason  string `json:"reason"`
}

type resourceSample struct {
	ElapsedMS    int64   `json:"elapsed_ms"`
	RSSBytes     int64   `json:"rss_bytes"`
	CPUTicks     int64   `json:"cpu_ticks"`
	WriteBytes   int64   `json:"write_bytes"`
	DataDirBytes int64   `json:"data_dir_bytes"`
	LatencyMS    float64 `json:"-"`
}

type sampleDocument struct {
	SchemaVersion    int              `json:"schema_version"`
	Platform         string           `json:"platform"`
	Role             string           `json:"role"`
	Source           string           `json:"source"`
	MemoryLimitBytes int64            `json:"memory_limit_bytes"`
	TicksPerSecond   int64            `json:"ticks_per_second"`
	Load             loadSignature    `json:"load"`
	Samples          []resourceSample `json:"samples"`
	GoTestExit       int              `json:"go_test_exit"`
	Rollback         rollbackEvidence `json:"rollback"`
}

type metricLine struct {
	Status    int     `json:"status"`
	LatencyMS float64 `json:"latency_ms"`
}

type resourceSummary struct {
	SchemaVersion    int              `json:"schema_version"`
	Platform         string           `json:"platform"`
	Role             string           `json:"role"`
	Source           string           `json:"source"`
	MemoryLimitBytes int64            `json:"memory_limit_bytes"`
	Load             loadSignature    `json:"load"`
	GoTestExit       int              `json:"go_test_exit"`
	SampleCount      int              `json:"sample_count"`
	DurationMS       int64            `json:"duration_ms"`
	MaxRSSBytes      int64            `json:"max_rss_bytes"`
	P95RSSBytes      int64            `json:"p95_rss_bytes"`
	CPUPercent       float64          `json:"cpu_percent_one_core"`
	WriteBytesDelta  int64            `json:"write_bytes_delta"`
	MaxDataDirBytes  int64            `json:"max_data_dir_bytes"`
	RequestCount     int              `json:"request_count"`
	StatusCounts     map[string]int   `json:"status_counts"`
	P50LatencyMS     float64          `json:"p50_latency_ms"`
	P95LatencyMS     float64          `json:"p95_latency_ms"`
	P99LatencyMS     float64          `json:"p99_latency_ms"`
	Rollback         rollbackEvidence `json:"rollback"`
}

type comparisonReport struct {
	SchemaVersion         int             `json:"schema_version"`
	Baseline              resourceSummary `json:"baseline"`
	Candidate             resourceSummary `json:"candidate"`
	LoadMatched           bool            `json:"load_matched"`
	MemoryMatched         bool            `json:"memory_matched"`
	MaxRSSRegressionPct   *float64        `json:"max_rss_regression_pct"`
	P95RegressionPct      *float64        `json:"p95_regression_pct"`
	MaxRSSRegressionLimit float64         `json:"max_rss_regression_limit_pct"`
	P95RegressionLimit    float64         `json:"p95_regression_limit_pct"`
	ResourcePassed        bool            `json:"resource_passed"`
	RollbackPassed        bool            `json:"rollback_passed"`
	Status                string          `json:"status"`
	Passed                bool            `json:"passed"`
}

func percentile(values []float64, fraction float64) float64 {
	if len(values) == 0 {
		return 0
	}
	copyOfValues := append([]float64(nil), values...)
	sort.Float64s(copyOfValues)
	index := int(math.Ceil(fraction*float64(len(copyOfValues)))) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(copyOfValues) {
		index = len(copyOfValues) - 1
	}
	return copyOfValues[index]
}

func percentileInt64(values []int64, fraction float64) int64 {
	if len(values) == 0 {
		return 0
	}
	copyOfValues := append([]int64(nil), values...)
	sort.Slice(copyOfValues, func(i, j int) bool { return copyOfValues[i] < copyOfValues[j] })
	index := int(math.Ceil(fraction*float64(len(copyOfValues)))) - 1
	if index < 0 {
		index = 0
	}
	return copyOfValues[index]
}

func readJSON(path string, target any) error {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return err
	}
	defer file.Close()
	decoder := json.NewDecoder(bufio.NewReader(file))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if decoder.More() {
		return errors.New("JSON 后存在多余内容")
	}
	return nil
}

func readMetrics(path string) ([]metricLine, error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var metrics []metricLine
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		var metric metricLine
		if err := json.Unmarshal(scanner.Bytes(), &metric); err != nil {
			return nil, fmt.Errorf("延迟 JSONL 第 %d 行：%w", len(metrics)+1, err)
		}
		if metric.LatencyMS < 0 || math.IsNaN(metric.LatencyMS) || math.IsInf(metric.LatencyMS, 0) {
			return nil, fmt.Errorf("延迟 JSONL 第 %d 行数值无效", len(metrics)+1)
		}
		metrics = append(metrics, metric)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(metrics) == 0 {
		return nil, errors.New("延迟 JSONL 为空，不能计算 P95")
	}
	return metrics, nil
}

func finalize(document sampleDocument, metrics []metricLine) (resourceSummary, error) {
	summary := resourceSummary{
		SchemaVersion: 1, Platform: document.Platform, Role: document.Role, Source: document.Source,
		MemoryLimitBytes: document.MemoryLimitBytes, Load: document.Load, GoTestExit: document.GoTestExit,
		StatusCounts: make(map[string]int), Rollback: document.Rollback,
	}
	if document.SchemaVersion != 1 || document.Platform != "linux/arm64" {
		return summary, fmt.Errorf("只接受真实 linux/arm64 采样，实际=%q", document.Platform)
	}
	if document.MemoryLimitBytes != memory256MiB {
		return summary, fmt.Errorf("cgroup 内存上限=%d，要求 %d", document.MemoryLimitBytes, memory256MiB)
	}
	if document.GoTestExit != 0 {
		return summary, fmt.Errorf("功能负载退出码=%d，失败或 BLOCKED 不得生成通过摘要", document.GoTestExit)
	}
	if len(document.Samples) == 0 || document.TicksPerSecond <= 0 {
		return summary, errors.New("缺少进程样本或时钟刻度")
	}
	if document.Load.Test != "TestLiveResourceWorkload" || document.Load.Requests <= 0 || document.Load.Concurrency <= 0 {
		return summary, errors.New("负载签名无效")
	}
	if len(metrics) != document.Load.Requests {
		return summary, fmt.Errorf("延迟样本=%d，固定负载请求=%d", len(metrics), document.Load.Requests)
	}

	first := document.Samples[0]
	last := document.Samples[len(document.Samples)-1]
	if last.ElapsedMS <= first.ElapsedMS || last.CPUTicks < first.CPUTicks || last.WriteBytes < first.WriteBytes {
		return summary, errors.New("采样计数器非单调或时长为零")
	}
	rssValues := make([]int64, 0, len(document.Samples))
	latencies := make([]float64, 0, len(metrics))
	for _, sample := range document.Samples {
		if sample.RSSBytes < 0 || sample.DataDirBytes < 0 {
			return summary, errors.New("RSS 或目录大小为负")
		}
		rssValues = append(rssValues, sample.RSSBytes)
		if sample.RSSBytes > summary.MaxRSSBytes {
			summary.MaxRSSBytes = sample.RSSBytes
		}
		if sample.DataDirBytes > summary.MaxDataDirBytes {
			summary.MaxDataDirBytes = sample.DataDirBytes
		}
	}
	for _, metric := range metrics {
		latencies = append(latencies, metric.LatencyMS)
		summary.StatusCounts[strconv.Itoa(metric.Status)]++
	}
	summary.SampleCount = len(document.Samples)
	summary.DurationMS = last.ElapsedMS - first.ElapsedMS
	summary.P95RSSBytes = percentileInt64(rssValues, 0.95)
	elapsedSeconds := float64(summary.DurationMS) / 1000
	summary.CPUPercent = float64(last.CPUTicks-first.CPUTicks) / float64(document.TicksPerSecond) / elapsedSeconds * 100
	summary.WriteBytesDelta = last.WriteBytes - first.WriteBytes
	summary.RequestCount = len(metrics)
	summary.P50LatencyMS = percentile(latencies, 0.50)
	summary.P95LatencyMS = percentile(latencies, 0.95)
	summary.P99LatencyMS = percentile(latencies, 0.99)
	return summary, nil
}

func regressionPercent(baseline, candidate float64) *float64 {
	if baseline == 0 {
		return nil
	}
	value := (candidate - baseline) / baseline * 100
	return &value
}

func exceedsThreshold(regression *float64, baseline, candidate, limit float64) bool {
	if regression != nil {
		return *regression > limit
	}
	return baseline == 0 && candidate > 0
}

func compareSummaries(baseline, candidate resourceSummary, maxRSSLimit, p95Limit float64) comparisonReport {
	report := comparisonReport{
		SchemaVersion: 1, Baseline: baseline, Candidate: candidate,
		LoadMatched:           baseline.Load == candidate.Load,
		MemoryMatched:         baseline.Platform == candidate.Platform && baseline.MemoryLimitBytes == candidate.MemoryLimitBytes,
		MaxRSSRegressionPct:   regressionPercent(float64(baseline.MaxRSSBytes), float64(candidate.MaxRSSBytes)),
		P95RegressionPct:      regressionPercent(baseline.P95LatencyMS, candidate.P95LatencyMS),
		MaxRSSRegressionLimit: maxRSSLimit, P95RegressionLimit: p95Limit,
	}
	report.ResourcePassed = report.LoadMatched && report.MemoryMatched &&
		baseline.GoTestExit == 0 && candidate.GoTestExit == 0 &&
		!exceedsThreshold(report.MaxRSSRegressionPct, float64(baseline.MaxRSSBytes), float64(candidate.MaxRSSBytes), maxRSSLimit) &&
		!exceedsThreshold(report.P95RegressionPct, baseline.P95LatencyMS, candidate.P95LatencyMS, p95Limit)
	report.RollbackPassed = baseline.Rollback.Checked && baseline.Rollback.Passed && candidate.Rollback.Checked && candidate.Rollback.Passed
	report.Passed = report.ResourcePassed && report.RollbackPassed
	switch {
	case report.Passed:
		report.Status = "passed"
	case !report.RollbackPassed:
		report.Status = "blocked_rollback_evidence"
	default:
		report.Status = "failed"
	}
	return report
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

func run(args []string) error {
	flags := flag.NewFlagSet("resourcecompare", flag.ContinueOnError)
	mode := flags.String("mode", "finalize", "finalize 或 compare")
	samplesPath := flags.String("samples", "", "resource_linux.sh 生成的 samples.json")
	metricsPath := flags.String("metrics", "", "TestLiveResourceWorkload 生成的 metrics.jsonl")
	outputPath := flags.String("output", "", "输出 JSON 路径")
	baselinePath := flags.String("baseline", "", "基线 summary.json")
	candidatePath := flags.String("candidate", "", "候选 summary.json")
	maxRSSLimit := flags.Float64("max-rss-regression-pct", -1, "允许的最大 RSS 回归百分比，compare 必填")
	p95Limit := flags.Float64("max-p95-regression-pct", -1, "允许的 P95 回归百分比，compare 必填")
	if err := flags.Parse(args); err != nil {
		return err
	}
	switch *mode {
	case "finalize":
		if *samplesPath == "" || *metricsPath == "" || *outputPath == "" {
			return errors.New("finalize 需要 -samples、-metrics 和 -output")
		}
		var document sampleDocument
		if err := readJSON(*samplesPath, &document); err != nil {
			return err
		}
		metrics, err := readMetrics(*metricsPath)
		if err != nil {
			return err
		}
		summary, err := finalize(document, metrics)
		if err != nil {
			return err
		}
		if err := writeJSON(*outputPath, summary); err != nil {
			return err
		}
		fmt.Printf("已生成 %s；rollback.checked=%v，未通过回退检查不得整体验收。\n", *outputPath, summary.Rollback.Checked)
		return nil
	case "compare":
		if *baselinePath == "" || *candidatePath == "" || *outputPath == "" || *maxRSSLimit < 0 || *p95Limit < 0 {
			return errors.New("compare 需要 -baseline、-candidate、-output 及两个非负回归阈值")
		}
		var baseline, candidate resourceSummary
		if err := readJSON(*baselinePath, &baseline); err != nil {
			return err
		}
		if err := readJSON(*candidatePath, &candidate); err != nil {
			return err
		}
		report := compareSummaries(baseline, candidate, *maxRSSLimit, *p95Limit)
		if err := writeJSON(*outputPath, report); err != nil {
			return err
		}
		fmt.Printf("对比状态=%s，报告=%s\n", report.Status, *outputPath)
		if !report.Passed {
			return fmt.Errorf("相同负载资源/回退验收未通过：%s", report.Status)
		}
		return nil
	default:
		return fmt.Errorf("未知 mode=%q", *mode)
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "resourcecompare:", err)
		os.Exit(1)
	}
}
