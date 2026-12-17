package usage

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxRetainDays    = 30
	maxRecentRecords = 50
	storageFileName  = "usage.json"
)

// Counts 保存一组聚合后的请求数与 Token 用量指标。
type Counts struct {
	Requests     int64 `json:"requests"`
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	CachedTokens int64 `json:"cached_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
}

func (c *Counts) add(inTok, outTok, cachedTok, totalTok int64) {
	c.Requests++
	c.InputTokens += inTok
	c.OutputTokens += outTok
	c.CachedTokens += cachedTok
	c.TotalTokens += totalTok
}

// CacheHitRate 计算缓存命中率百分比（保留 1 位小数，范围 0~100）。
func (c Counts) CacheHitRate() float64 {
	denom := c.InputTokens
	if c.CachedTokens > denom {
		denom = c.CachedTokens
	}
	if denom <= 0 {
		return 0
	}
	pct := float64(c.CachedTokens) * 100.0 / float64(denom)
	if pct > 100 {
		pct = 100
	}
	return math.Round(pct*10) / 10
}

// DailyBucket 表示单日（本地 YYYY-MM-DD）汇总及按模型拆分。
type DailyBucket struct {
	Date         string             `json:"date"`
	Requests     int64              `json:"requests"`
	InputTokens  int64              `json:"input_tokens"`
	OutputTokens int64              `json:"output_tokens"`
	CachedTokens int64              `json:"cached_tokens"`
	TotalTokens  int64              `json:"total_tokens"`
	ByModel      map[string]*Counts `json:"by_model,omitempty"`
}

// DailySummary 用于接口返回的每日连续时间序列条目。
type DailySummary struct {
	Date         string `json:"date"`
	Requests     int64  `json:"requests"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CachedTokens int64  `json:"cached_tokens"`
	TotalTokens  int64  `json:"total_tokens"`
}

// ModelSummary 表示指定区间内单个模型的汇总用量。
type ModelSummary struct {
	Model        string  `json:"model"`
	Requests     int64   `json:"requests"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	TotalTokens  int64   `json:"total_tokens"`
	SharePercent float64 `json:"share_percent"`
}

// Record 表示单次调用的 Token 消耗明细流水。
type Record struct {
	Timestamp    string `json:"timestamp"`
	Model        string `json:"model"`
	AccountLabel string `json:"account_label"`
	Protocol     string `json:"protocol"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CachedTokens int64  `json:"cached_tokens"`
	TotalTokens  int64  `json:"total_tokens"`
}

// TotalsSummary 汇总所选时间段及历史累计总消耗与缓存命中率。
type TotalsSummary struct {
	Days                int     `json:"days"`
	Requests            int64   `json:"requests"`
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	CachedTokens        int64   `json:"cached_tokens"`
	TotalTokens         int64   `json:"total_tokens"`
	CacheHitRate        float64 `json:"cache_hit_rate"`
	AllTimeRequests     int64   `json:"all_time_requests"`
	AllTimeInputTokens  int64   `json:"all_time_input_tokens"`
	AllTimeOutputTokens int64   `json:"all_time_output_tokens"`
	AllTimeCachedTokens int64   `json:"all_time_cached_tokens"`
	AllTimeTotalTokens  int64   `json:"all_time_total_tokens"`
	AllTimeCacheHitRate float64 `json:"all_time_cache_hit_rate"`
}

// Report 是 GET /api/admin/usage 的完整响应结构。
type Report struct {
	Days    int            `json:"days"`
	Today   DailySummary   `json:"today"`
	Totals  TotalsSummary  `json:"totals"`
	Daily   []DailySummary `json:"daily"`
	ByModel []ModelSummary `json:"by_model"`
	Recent  []Record       `json:"recent"`
}

type persistedUsage struct {
	Version int                     `json:"version"`
	AllTime Counts                  `json:"all_time"`
	Daily   map[string]*DailyBucket `json:"daily"`
	Recent  []Record                `json:"recent"`
}

// Tracker 负责线程安全的 Token 消耗按天/按模型聚合统计与原子持久化。
type Tracker struct {
	mu       sync.Mutex
	filePath string
	nowFunc  func() time.Time
	state    persistedUsage
}

// Open 在 dataDir 下加载或初始化 usage.json。
func Open(dataDir string) (*Tracker, error) {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = "./data"
	}
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, err
	}
	t := &Tracker{
		filePath: filepath.Join(absDir, storageFileName),
		nowFunc:  time.Now,
		state: persistedUsage{
			Version: 1,
			Daily:   make(map[string]*DailyBucket),
			Recent:  make([]Record, 0),
		},
	}
	raw, err := os.ReadFile(t.filePath)
	if err != nil {
		if os.IsNotExist(err) {
			return t, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(raw, &t.state); err != nil {
		// 损坏文件不阻塞网关启动，以空统计继续运行
		t.state = persistedUsage{
			Version: 1,
			Daily:   make(map[string]*DailyBucket),
			Recent:  make([]Record, 0),
		}
		return t, nil
	}
	if t.state.Daily == nil {
		t.state.Daily = make(map[string]*DailyBucket)
	}
	if t.state.Recent == nil {
		t.state.Recent = make([]Record, 0)
	}
	t.pruneLocked(t.nowFunc())
	return t, nil
}

// Record 记录单次成功回合的 Token 消耗并原子持久化到 usage.json。
func (t *Tracker) Record(rec Record) {
	if t == nil {
		return
	}
	if rec.InputTokens < 0 {
		rec.InputTokens = 0
	}
	if rec.OutputTokens < 0 {
		rec.OutputTokens = 0
	}
	if rec.CachedTokens < 0 {
		rec.CachedTokens = 0
	}
	if rec.TotalTokens <= 0 {
		rec.TotalTokens = rec.InputTokens + rec.OutputTokens
	}
	rec.Model = strings.TrimSpace(rec.Model)
	if rec.Model == "" {
		rec.Model = "unknown"
	}
	rec.Protocol = strings.TrimSpace(rec.Protocol)
	if rec.Protocol == "" {
		rec.Protocol = "openai"
	}
	rec.AccountLabel = strings.TrimSpace(rec.AccountLabel)
	if rec.AccountLabel == "" {
		rec.AccountLabel = "-"
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.nowFunc()
	if strings.TrimSpace(rec.Timestamp) == "" {
		rec.Timestamp = now.Format("2006-01-02 15:04:05")
	}
	dayKey := now.Format("2006-01-02")

	t.state.AllTime.add(rec.InputTokens, rec.OutputTokens, rec.CachedTokens, rec.TotalTokens)

	bucket, ok := t.state.Daily[dayKey]
	if !ok || bucket == nil {
		bucket = &DailyBucket{
			Date:    dayKey,
			ByModel: make(map[string]*Counts),
		}
		t.state.Daily[dayKey] = bucket
	}
	if bucket.ByModel == nil {
		bucket.ByModel = make(map[string]*Counts)
	}
	bucket.Requests++
	bucket.InputTokens += rec.InputTokens
	bucket.OutputTokens += rec.OutputTokens
	bucket.CachedTokens += rec.CachedTokens
	bucket.TotalTokens += rec.TotalTokens

	mc, ok := bucket.ByModel[rec.Model]
	if !ok || mc == nil {
		mc = &Counts{}
		bucket.ByModel[rec.Model] = mc
	}
	mc.add(rec.InputTokens, rec.OutputTokens, rec.CachedTokens, rec.TotalTokens)

	// 最新明细排在最前，最多保留 maxRecentRecords 条
	nextRecent := make([]Record, 0, min(len(t.state.Recent)+1, maxRecentRecords))
	nextRecent = append(nextRecent, rec)
	for i := 0; i < len(t.state.Recent) && len(nextRecent) < maxRecentRecords; i++ {
		nextRecent = append(nextRecent, t.state.Recent[i])
	}
	t.state.Recent = nextRecent

	t.pruneLocked(now)
	_ = t.saveLocked()
}

// Clear 清空全部历史 Token 统计并同步落盘。
func (t *Tracker) Clear() error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.state = persistedUsage{
		Version: 1,
		Daily:   make(map[string]*DailyBucket),
		Recent:  make([]Record, 0),
	}
	return t.saveLocked()
}

// Report 返回最近 days 天（支持 7 / 14 / 30，默认 7）的聚合报告。
func (t *Tracker) Report(days int) Report {
	if days != 7 && days != 14 && days != 30 {
		days = 7
	}
	if t == nil {
		return Report{Days: days, Daily: []DailySummary{}, ByModel: []ModelSummary{}, Recent: []Record{}}
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.nowFunc()
	todayKey := now.Format("2006-01-02")

	daily := make([]DailySummary, 0, days)
	var windowCounts Counts
	modelAgg := make(map[string]*Counts)

	for i := days - 1; i >= 0; i-- {
		dKey := now.AddDate(0, 0, -i).Format("2006-01-02")
		ds := DailySummary{Date: dKey}
		if b, ok := t.state.Daily[dKey]; ok && b != nil {
			ds.Requests = b.Requests
			ds.InputTokens = b.InputTokens
			ds.OutputTokens = b.OutputTokens
			ds.CachedTokens = b.CachedTokens
			ds.TotalTokens = b.TotalTokens

			windowCounts.Requests += b.Requests
			windowCounts.InputTokens += b.InputTokens
			windowCounts.OutputTokens += b.OutputTokens
			windowCounts.CachedTokens += b.CachedTokens
			windowCounts.TotalTokens += b.TotalTokens

			for model, mc := range b.ByModel {
				if mc == nil {
					continue
				}
				dst, exists := modelAgg[model]
				if !exists {
					dst = &Counts{}
					modelAgg[model] = dst
				}
				dst.Requests += mc.Requests
				dst.InputTokens += mc.InputTokens
				dst.OutputTokens += mc.OutputTokens
				dst.CachedTokens += mc.CachedTokens
				dst.TotalTokens += mc.TotalTokens
			}
		}
		daily = append(daily, ds)
	}

	todaySummary := DailySummary{Date: todayKey}
	if len(daily) > 0 {
		todaySummary = daily[len(daily)-1]
	}

	byModel := make([]ModelSummary, 0, len(modelAgg))
	for model, mc := range modelAgg {
		share := 0.0
		if windowCounts.TotalTokens > 0 {
			share = math.Round(float64(mc.TotalTokens)*1000.0/float64(windowCounts.TotalTokens)) / 10.0
		}
		byModel = append(byModel, ModelSummary{
			Model:        model,
			Requests:     mc.Requests,
			InputTokens:  mc.InputTokens,
			OutputTokens: mc.OutputTokens,
			CachedTokens: mc.CachedTokens,
			TotalTokens:  mc.TotalTokens,
			SharePercent: share,
		})
	}
	sort.Slice(byModel, func(i, j int) bool {
		if byModel[i].TotalTokens != byModel[j].TotalTokens {
			return byModel[i].TotalTokens > byModel[j].TotalTokens
		}
		if byModel[i].Requests != byModel[j].Requests {
			return byModel[i].Requests > byModel[j].Requests
		}
		return byModel[i].Model < byModel[j].Model
	})

	recent := make([]Record, len(t.state.Recent))
	copy(recent, t.state.Recent)

	return Report{
		Days:  days,
		Today: todaySummary,
		Totals: TotalsSummary{
			Days:                days,
			Requests:            windowCounts.Requests,
			InputTokens:         windowCounts.InputTokens,
			OutputTokens:        windowCounts.OutputTokens,
			CachedTokens:        windowCounts.CachedTokens,
			TotalTokens:         windowCounts.TotalTokens,
			CacheHitRate:        windowCounts.CacheHitRate(),
			AllTimeRequests:     t.state.AllTime.Requests,
			AllTimeInputTokens:  t.state.AllTime.InputTokens,
			AllTimeOutputTokens: t.state.AllTime.OutputTokens,
			AllTimeCachedTokens: t.state.AllTime.CachedTokens,
			AllTimeTotalTokens:  t.state.AllTime.TotalTokens,
			AllTimeCacheHitRate: t.state.AllTime.CacheHitRate(),
		},
		Daily:   daily,
		ByModel: byModel,
		Recent:  recent,
	}
}

func (t *Tracker) pruneLocked(now time.Time) {
	cutoff := now.AddDate(0, 0, -(maxRetainDays - 1)).Format("2006-01-02")
	for dayKey := range t.state.Daily {
		if dayKey < cutoff {
			delete(t.state.Daily, dayKey)
		}
	}
}

func (t *Tracker) saveLocked() error {
	if t.filePath == "" {
		return nil
	}
	raw, err := json.MarshalIndent(t.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := t.filePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, t.filePath)
}

// MaskAccountLabel 对账号展示名做轻度脱敏（邮箱保留前两位与域名，普通备注原样保留）。
func MaskAccountLabel(label, email, fallbackID string) string {
	cand := strings.TrimSpace(label)
	if cand == "" {
		cand = strings.TrimSpace(email)
	}
	if cand == "" {
		return strings.TrimSpace(fallbackID)
	}
	if at := strings.IndexByte(cand, '@'); at > 0 && at < len(cand)-1 {
		local := cand[:at]
		domain := cand[at:]
		runes := []rune(local)
		if len(runes) <= 2 {
			return string(runes[:1]) + "***" + domain
		}
		return string(runes[:2]) + "***" + domain
	}
	return cand
}
