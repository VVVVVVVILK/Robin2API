package usage

import (
	"context"
	"math"
	"sort"
	"time"
)

const (
	ScopeAdmin      = "admin"
	ScopeCurrentKey = "current_key"

	DayStatusObserved       = "observed"
	DayStatusZero           = "zero"
	DayStatusBeforeTracking = "before_tracking"
)

// Query 必须显式选择 Admin 或 CurrentKeyID，避免认证结果缺失时退化为全局查询。
// 当前 Key 查询强制使用 CurrentKeyID，忽略管理筛选不可能扩大范围。
type Query struct {
	Days         int
	CurrentKeyID string
	Admin        bool
	KeyID        string
	AccountID    string
	Model        string
}

// HistoryDay 用指针区分 before_tracking(null) 与实际 zero(0)。
type HistoryDay struct {
	Date         string `json:"date"`
	Status       string `json:"status"`
	Requests     *int64 `json:"requests"`
	InputTokens  *int64 `json:"input_tokens"`
	OutputTokens *int64 `json:"output_tokens"`
	CachedTokens *int64 `json:"cached_tokens"`
	TotalTokens  *int64 `json:"total_tokens"`
}

// History 是连续自然日序列。
type History struct {
	SchemaVersion int          `json:"schema_version"`
	Scope         string       `json:"scope"`
	Days          int          `json:"days"`
	Timezone      string       `json:"timezone"`
	TrackingSince *time.Time   `json:"tracking_since"`
	Daily         []HistoryDay `json:"daily"`
}

// KeySummary 是管理端按 Key 的稳定 ID 聚合。
type KeySummary struct {
	KeyID        string  `json:"key_id"`
	Label        string  `json:"label,omitempty"`
	Requests     int64   `json:"requests"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	TotalTokens  int64   `json:"total_tokens"`
	SharePercent float64 `json:"share_percent"`
}

// AccountSummary 是管理端按最终成功账号的聚合。
type AccountSummary struct {
	AccountID    string  `json:"account_id"`
	Label        string  `json:"label,omitempty"`
	Requests     int64   `json:"requests"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	TotalTokens  int64   `json:"total_tokens"`
	SharePercent float64 `json:"share_percent"`
}

type queryData struct {
	days          int
	scope         string
	now           time.Time
	events        []Event
	archived      []archivedUsageBucket
	includeLegacy bool
	legacy        persistedUsage
	trackingSince time.Time
	health        Health
}

// Report 返回保留旧字段的管理/业务汇总。业务查询不包含 by_key、by_account、recent 或账号 ID。
func (s *Store) Report(ctx context.Context, q Query) (Report, error) {
	data, err := s.prepareQuery(ctx, q)
	if err != nil {
		return Report{}, err
	}
	return s.buildReport(data), nil
}

// History 返回 Asia/Shanghai 的连续自然日序列。
func (s *Store) History(ctx context.Context, q Query) (History, error) {
	data, err := s.prepareQuery(ctx, q)
	if err != nil {
		return History{}, err
	}
	daily := make([]HistoryDay, 0, data.days)
	byDay := make(map[string]Counts)
	for _, ev := range data.events {
		day := s.dayKey(ev.CompletedAt)
		counts := byDay[day]
		addEventCounts(&counts, ev)
		byDay[day] = counts
	}
	for _, b := range data.archived {
		counts := byDay[b.Date]
		mergeArchivedCounts(&counts, b)
		byDay[b.Date] = counts
	}
	trackingDate := s.dayKey(data.trackingSince)
	for i := data.days - 1; i >= 0; i-- {
		date := s.dayStart(data.now).AddDate(0, 0, -i)
		day := date.Format("2006-01-02")
		counts, observed := byDay[day]
		status := DayStatusZero
		if observed && counts.Requests > 0 {
			status = DayStatusObserved
		} else if day < trackingDate {
			status = DayStatusBeforeTracking
		}
		daily = append(daily, newHistoryDay(day, status, counts))
	}
	trackingSince := data.trackingSince.UTC()
	return History{
		SchemaVersion: ResponseSchemaVersion,
		Scope:         data.scope,
		Days:          data.days,
		Timezone:      TimezoneName,
		TrackingSince: &trackingSince,
		Daily:         daily,
	}, nil
}

func (s *Store) prepareQuery(ctx context.Context, q Query) (queryData, error) {
	if s == nil {
		return queryData{}, ErrPersistence
	}
	if err := ctx.Err(); err != nil {
		return queryData{}, err
	}
	if q.Days == 0 {
		q.Days = 7
	}
	if q.Days != 7 && q.Days != 14 && q.Days != 30 {
		return queryData{}, ErrInvalidDays
	}
	if q.Admin && q.CurrentKeyID != "" {
		return queryData{}, ErrScopeForbidden
	}
	if !q.Admin && q.CurrentKeyID == "" {
		return queryData{}, ErrScopeRequired
	}
	if q.Admin {
		if err := validateOptionalFilter(q.KeyID, maxDimensionIDBytes, false); err != nil {
			return queryData{}, err
		}
		if err := validateOptionalFilter(q.AccountID, maxDimensionIDBytes, false); err != nil {
			return queryData{}, err
		}
	} else {
		if q.KeyID != "" && q.KeyID != q.CurrentKeyID {
			return queryData{}, ErrScopeForbidden
		}
		if q.AccountID != "" {
			return queryData{}, ErrScopeForbidden
		}
		q.KeyID = q.CurrentKeyID
	}
	if err := validateOptionalFilter(q.Model, maxModelBytes, true); err != nil {
		return queryData{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return queryData{}, err
	}
	data := queryData{
		days:          q.Days,
		scope:         ScopeCurrentKey,
		now:           s.nowFunc(),
		events:        make([]Event, 0),
		includeLegacy: q.Admin && q.KeyID == "" && q.AccountID == "" && q.Model == "",
		legacy:        clonePersistedUsage(s.state.Legacy),
		trackingSince: s.state.TrackingSince,
		health:        cloneHealth(s.health),
	}
	if q.Admin {
		data.scope = ScopeAdmin
	}
	for _, ev := range s.state.Events {
		if q.KeyID != "" && ev.KeyID != q.KeyID {
			continue
		}
		if q.AccountID != "" && ev.AccountID != q.AccountID {
			continue
		}
		if q.Model != "" && ev.Model != q.Model {
			continue
		}
		data.events = append(data.events, ev)
	}
	for _, b := range s.state.Archived {
		if q.KeyID != "" && b.KeyID != q.KeyID {
			continue
		}
		if q.AccountID != "" && b.AccountID != q.AccountID {
			continue
		}
		if q.Model != "" && b.Model != q.Model {
			continue
		}
		data.archived = append(data.archived, b)
	}
	return data, nil
}

func validateOptionalFilter(value string, maxBytes int, allowSlash bool) error {
	if value == "" {
		return nil
	}
	if err := validateSafeText(value, "query_filter", maxBytes, allowSlash); err != nil {
		return ErrScopeForbidden
	}
	return nil
}

func (s *Store) buildReport(data queryData) Report {
	windowStart := s.dayStart(data.now).AddDate(0, 0, -(data.days - 1))
	windowStartKey := windowStart.Format("2006-01-02")
	todayKey := s.dayKey(data.now)
	daily := make([]DailySummary, 0, data.days)
	byDay := make(map[string]Counts)
	modelAgg := make(map[string]*Counts)
	keyAgg := make(map[string]*Counts)
	accountAgg := make(map[string]*Counts)
	var allTime Counts
	estimated := false

	for _, ev := range data.events {
		addEventCounts(&allTime, ev)
		day := s.dayKey(ev.CompletedAt)
		if day < windowStartKey || day > todayKey {
			continue
		}
		estimated = estimated || ev.Estimated
		counts := byDay[day]
		addEventCounts(&counts, ev)
		byDay[day] = counts
		addToAggregate(modelAgg, ev.Model, ev)
		addToAggregate(keyAgg, ev.KeyID, ev)
		addToAggregate(accountAgg, ev.AccountID, ev)
	}
	for _, b := range data.archived {
		mergeArchivedCounts(&allTime, b)
		if b.Date < windowStartKey || b.Date > todayKey {
			continue
		}
		estimated = estimated || b.Estimated
		counts := byDay[b.Date]
		mergeArchivedCounts(&counts, b)
		byDay[b.Date] = counts
		addArchivedToAggregate(modelAgg, b.Model, b)
		addArchivedToAggregate(keyAgg, b.KeyID, b)
		addArchivedToAggregate(accountAgg, b.AccountID, b)
	}
	if data.includeLegacy {
		mergeCounts(&allTime, data.legacy.AllTime)
		for day, bucket := range data.legacy.Daily {
			if bucket == nil || day < windowStartKey || day > todayKey {
				continue
			}
			if bucket.Requests > 0 {
				estimated = true
			}
			counts := byDay[day]
			mergeDailyCounts(&counts, *bucket)
			byDay[day] = counts
			for model, modelCounts := range bucket.ByModel {
				if modelCounts == nil {
					continue
				}
				dst := modelAgg[model]
				if dst == nil {
					dst = &Counts{}
					modelAgg[model] = dst
				}
				mergeCounts(dst, *modelCounts)
			}
		}
	}

	var window Counts
	for i := data.days - 1; i >= 0; i-- {
		day := s.dayStart(data.now).AddDate(0, 0, -i).Format("2006-01-02")
		counts := byDay[day]
		mergeCounts(&window, counts)
		daily = append(daily, dailySummaryFromCounts(day, counts))
	}
	today := DailySummary{Date: todayKey}
	if len(daily) > 0 {
		today = daily[len(daily)-1]
	}
	report := Report{
		SchemaVersion: ResponseSchemaVersion,
		Scope:         data.scope,
		Days:          data.days,
		Timezone:      TimezoneName,
		Estimated:     estimated,
		TrackingSince: copyTimePtr(&data.trackingSince),
		Today:         today,
		Totals: TotalsSummary{
			Days:                data.days,
			Requests:            window.Requests,
			InputTokens:         window.InputTokens,
			OutputTokens:        window.OutputTokens,
			CachedTokens:        window.CachedTokens,
			TotalTokens:         window.TotalTokens,
			CacheHitRate:        window.CacheHitRate(),
			AllTimeRequests:     allTime.Requests,
			AllTimeInputTokens:  allTime.InputTokens,
			AllTimeOutputTokens: allTime.OutputTokens,
			AllTimeCachedTokens: allTime.CachedTokens,
			AllTimeTotalTokens:  allTime.TotalTokens,
			AllTimeCacheHitRate: allTime.CacheHitRate(),
		},
		Daily:   daily,
		ByModel: modelSummaries(modelAgg, window.TotalTokens),
		Recent:  make([]Record, 0),
	}
	health := cloneHealth(data.health)
	if data.scope == ScopeCurrentKey {
		health.StoragePath = ""
	} else {
		report.ByKey = keySummaries(keyAgg, window.TotalTokens)
		report.ByAccount = accountSummaries(accountAgg, window.TotalTokens)
		if data.includeLegacy {
			legacyAllTime := data.legacy.AllTime
			report.LegacyUnassigned = &legacyAllTime
		}
		report.Recent = recentRecords(data.events, data.includeLegacy, data.legacy.Recent)
	}
	report.Persistence = &health
	return report
}

func recentRecords(events []Event, includeLegacy bool, legacy []Record) []Record {
	sorted := append([]Event(nil), events...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].CompletedAt.Equal(sorted[j].CompletedAt) {
			return sorted[i].EventID < sorted[j].EventID
		}
		return sorted[i].CompletedAt.After(sorted[j].CompletedAt)
	})
	result := make([]Record, 0, maxRecentRecords)
	for _, ev := range sorted {
		if len(result) >= maxRecentRecords {
			break
		}
		result = append(result, Record{
			Timestamp:    ev.CompletedAt.UTC().Format(time.RFC3339Nano),
			Model:        ev.Model,
			AccountLabel: ev.AccountID,
			Protocol:     string(ev.Protocol),
			InputTokens:  ev.InputTokens,
			OutputTokens: ev.OutputTokens,
			CachedTokens: ev.CachedTokens,
			TotalTokens:  ev.TotalTokens,
		})
	}
	if includeLegacy {
		for _, rec := range legacy {
			if len(result) >= maxRecentRecords {
				break
			}
			result = append(result, rec)
		}
	}
	return result
}

func (s *Store) dayKey(value time.Time) string {
	return value.In(s.loc).Format("2006-01-02")
}

func (s *Store) dayStart(value time.Time) time.Time {
	local := value.In(s.loc)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, s.loc)
}

func newHistoryDay(date, status string, counts Counts) HistoryDay {
	day := HistoryDay{Date: date, Status: status}
	if status == DayStatusBeforeTracking {
		return day
	}
	day.Requests = int64Ptr(counts.Requests)
	day.InputTokens = int64Ptr(counts.InputTokens)
	day.OutputTokens = int64Ptr(counts.OutputTokens)
	day.CachedTokens = int64Ptr(counts.CachedTokens)
	day.TotalTokens = int64Ptr(counts.TotalTokens)
	return day
}

func int64Ptr(value int64) *int64 { return &value }

func addEventCounts(dst *Counts, ev Event) {
	dst.Requests++
	dst.InputTokens += ev.InputTokens
	dst.OutputTokens += ev.OutputTokens
	dst.CachedTokens += ev.CachedTokens
	dst.TotalTokens += ev.TotalTokens
}

func mergeArchivedCounts(dst *Counts, b archivedUsageBucket) {
	dst.Requests += b.Requests
	dst.InputTokens += b.InputTokens
	dst.OutputTokens += b.OutputTokens
	dst.CachedTokens += b.CachedTokens
	dst.TotalTokens += b.TotalTokens
}

func addArchivedToAggregate(aggregate map[string]*Counts, id string, b archivedUsageBucket) {
	counts := aggregate[id]
	if counts == nil {
		counts = &Counts{}
		aggregate[id] = counts
	}
	mergeArchivedCounts(counts, b)
}

func mergeDailyCounts(dst *Counts, bucket DailyBucket) {
	dst.Requests += bucket.Requests
	dst.InputTokens += bucket.InputTokens
	dst.OutputTokens += bucket.OutputTokens
	dst.CachedTokens += bucket.CachedTokens
	dst.TotalTokens += bucket.TotalTokens
}

func mergeCounts(dst *Counts, src Counts) {
	dst.Requests += src.Requests
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	dst.CachedTokens += src.CachedTokens
	dst.TotalTokens += src.TotalTokens
}

func addToAggregate(aggregate map[string]*Counts, id string, ev Event) {
	counts := aggregate[id]
	if counts == nil {
		counts = &Counts{}
		aggregate[id] = counts
	}
	addEventCounts(counts, ev)
}

func dailySummaryFromCounts(date string, counts Counts) DailySummary {
	return DailySummary{
		Date:         date,
		Requests:     counts.Requests,
		InputTokens:  counts.InputTokens,
		OutputTokens: counts.OutputTokens,
		CachedTokens: counts.CachedTokens,
		TotalTokens:  counts.TotalTokens,
	}
}

func sharePercent(counts, total int64) float64 {
	if total <= 0 {
		return 0
	}
	return math.Round(float64(counts)*1000/float64(total)) / 10
}

func modelSummaries(aggregate map[string]*Counts, total int64) []ModelSummary {
	result := make([]ModelSummary, 0, len(aggregate))
	for model, counts := range aggregate {
		if counts == nil {
			continue
		}
		result = append(result, ModelSummary{
			Model: model, Requests: counts.Requests, InputTokens: counts.InputTokens,
			OutputTokens: counts.OutputTokens, CachedTokens: counts.CachedTokens,
			TotalTokens: counts.TotalTokens, SharePercent: sharePercent(counts.TotalTokens, total),
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].TotalTokens != result[j].TotalTokens {
			return result[i].TotalTokens > result[j].TotalTokens
		}
		if result[i].Requests != result[j].Requests {
			return result[i].Requests > result[j].Requests
		}
		return result[i].Model < result[j].Model
	})
	return result
}

func keySummaries(aggregate map[string]*Counts, total int64) []KeySummary {
	result := make([]KeySummary, 0, len(aggregate))
	for id, counts := range aggregate {
		result = append(result, KeySummary{
			KeyID: id, Requests: counts.Requests, InputTokens: counts.InputTokens,
			OutputTokens: counts.OutputTokens, CachedTokens: counts.CachedTokens,
			TotalTokens: counts.TotalTokens, SharePercent: sharePercent(counts.TotalTokens, total),
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].TotalTokens != result[j].TotalTokens {
			return result[i].TotalTokens > result[j].TotalTokens
		}
		return result[i].KeyID < result[j].KeyID
	})
	return result
}

func accountSummaries(aggregate map[string]*Counts, total int64) []AccountSummary {
	result := make([]AccountSummary, 0, len(aggregate))
	for id, counts := range aggregate {
		result = append(result, AccountSummary{
			AccountID: id, Requests: counts.Requests, InputTokens: counts.InputTokens,
			OutputTokens: counts.OutputTokens, CachedTokens: counts.CachedTokens,
			TotalTokens: counts.TotalTokens, SharePercent: sharePercent(counts.TotalTokens, total),
		})
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].TotalTokens != result[j].TotalTokens {
			return result[i].TotalTokens > result[j].TotalTokens
		}
		return result[i].AccountID < result[j].AccountID
	})
	return result
}
