package usage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	V2StorageFileName = "usage_v2.json"
	migrationVersion  = 1

	defaultMaxEvents   = 4096
	defaultMaxKeys     = 256
	defaultMaxAccounts = 256
	defaultMaxModels   = 256
	absoluteMaxEvents  = 20000
	absoluteMaxDims    = 4096
)

// Limits 限制明细和高维基数。零值使用安全默认值。
type Limits struct {
	MaxEvents   int
	MaxKeys     int
	MaxAccounts int
	MaxModels   int
}

// Config 配置独立 v2 存储。Now 仅用于注入时钟，生产可留空。
type Config struct {
	DataDir string
	Now     func() time.Time
	Limits  Limits
	// AutoCompact 在明细达到 MaxEvents 上限时将较旧事件无损折叠进按日/Key/账号/模型归档桶，防止长期运行后永久拒写。
	AutoCompact bool
}

type archivedUsageBucket struct {
	Date         string `json:"date"`
	KeyID        string `json:"key_id"`
	AccountID    string `json:"account_id"`
	Model        string `json:"model"`
	Estimated    bool   `json:"estimated"`
	Requests     int64  `json:"requests"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CachedTokens int64  `json:"cached_tokens"`
	TotalTokens  int64  `json:"total_tokens"`
}

type migrationMetadata struct {
	MigrationVersion int        `json:"migration_version"`
	MigratedAt       *time.Time `json:"migrated_at"`
	SourceSHA256     string     `json:"source_sha256"`
	SourcePresent    bool       `json:"source_present"`
	Completed        bool       `json:"completed"`
	ClearedAt        *time.Time `json:"cleared_at,omitempty"`
}

// Fingerprints are packed as three 128-bit digests per request, base64 in JSON.
// Keep the original buckets readable even when older writers stored no IDs.
type usageID [16]byte

func digest(b []byte) (id usageID) { sum := sha256.Sum256(b); copy(id[:], sum[:]); return }
func fingerprints(ev Event) (usageID, usageID, usageID, error) {
	data, err := json.Marshal(normalizeEvent(ev))
	return digest([]byte(ev.EventID)), digest([]byte(ev.LogicalRequestID)), digest(data), err
}

type persistedUsageV2 struct {
	Dedup         []byte                `json:"archived_ids_v1,omitempty"`
	SchemaVersion int                   `json:"schema_version"`
	TrackingSince time.Time             `json:"tracking_since"`
	Events        []Event               `json:"events"`
	Archived      []archivedUsageBucket `json:"archived_buckets,omitempty"`
	Legacy        persistedUsage        `json:"legacy_unassigned"`
	Migration     migrationMetadata     `json:"migration"`
	Health        Health                `json:"health"`
}

// Store 是同步、并发安全的事件存储和查询 Reader。
// 明细始终有界；查询按事件重建筛选聚合，避免双份计数不一致。
type Store struct {
	mu          sync.Mutex
	legacyPath  string
	v2Path      string
	nowFunc     func() time.Time
	loc         *time.Location
	limits      Limits
	autoCompact bool
	state       persistedUsageV2
	health      Health
	fileBytes   int64
	storageErr  error
	writeAtomic func(string, []byte) error

	archivedIDs     map[usageID]usageID
	archivedLogical map[usageID]struct{}
	eventIdx        map[string]int
	logicalIdx      map[string]string
	keySet          map[string]struct{}
	accountSet      map[string]struct{}
	modelSet        map[string]struct{}
}

// OpenV2 在 dataDir 打开 usage_v2.json，并在首次启动时迁移旧 usage.json。
func OpenV2(dataDir string) (*Store, error) {
	return OpenStore(Config{DataDir: dataDir, AutoCompact: true})
}

// OpenStore 打开独立 v2 存储。损坏或未来版本以只读降级方式返回，Health 明示原因。
func OpenStore(cfg Config) (*Store, error) {
	dataDir := strings.TrimSpace(cfg.DataDir)
	if dataDir == "" {
		dataDir = "./data"
	}
	absDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(TimezoneName)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", TimezoneName, err)
	}
	limits, err := normalizeLimits(cfg.Limits)
	if err != nil {
		return nil, err
	}
	nowFunc := cfg.Now
	if nowFunc == nil {
		nowFunc = time.Now
	}
	s := &Store{
		legacyPath:  filepath.Join(absDir, storageFileName),
		v2Path:      filepath.Join(absDir, V2StorageFileName),
		nowFunc:     nowFunc,
		loc:         loc,
		limits:      limits,
		autoCompact: cfg.AutoCompact,
		writeAtomic: writeFileAtomic,
	}
	s.state = s.emptyState(s.nowFunc())
	s.health = healthyStatus()
	s.rebuildIndexesLocked()

	raw, readErr := readFileBounded(s.v2Path)
	switch {
	case readErr == nil:
		s.fileBytes = int64(len(raw))
		s.loadV2(raw)
		return s, nil
	case !os.IsNotExist(readErr):
		if errors.Is(readErr, ErrStorageCorrupt) {
			s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.v2Path)
		} else {
			s.setStorageError(ErrStorageRead, HealthCodeStorageRead, s.v2Path)
		}
		return s, nil
	}

	legacyRaw, legacyReadErr := readFileBounded(s.legacyPath)
	if legacyReadErr != nil && !os.IsNotExist(legacyReadErr) {
		if errors.Is(legacyReadErr, ErrStorageCorrupt) {
			s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.legacyPath)
		} else {
			s.setStorageError(ErrStorageRead, HealthCodeStorageRead, s.legacyPath)
		}
		return s, nil
	}

	legacy := emptyLegacyUsage()
	sourcePresent := legacyReadErr == nil
	if sourcePresent {
		if err := json.Unmarshal(legacyRaw, &legacy); err != nil {
			s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.legacyPath)
			return s, nil
		}
		if legacy.Version > 1 {
			s.setStorageError(ErrFutureVersion, HealthCodeFutureVersion, s.legacyPath)
			return s, nil
		}
		normalizeLegacy(&legacy)
		if err := validateLegacyUsage(legacy); err != nil {
			s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.legacyPath)
			return s, nil
		}
	}

	now := s.nowFunc().UTC()
	digest := sha256.Sum256(legacyRaw)
	s.state.Legacy = clonePersistedUsage(legacy)
	s.state.Migration = migrationMetadata{
		MigrationVersion: migrationVersion,
		MigratedAt:       copyTimePtr(&now),
		SourceSHA256:     hex.EncodeToString(digest[:]),
		SourcePresent:    sourcePresent,
		Completed:        true,
	}
	s.state.Health = healthyStatus()
	if err := s.saveCandidate(s.state); err != nil {
		s.markPersistenceFailure(err)
		return s, err
	}
	s.health = s.state.Health
	return s, nil
}

func normalizeLimits(in Limits) (Limits, error) {
	set := func(value, def int) int {
		if value == 0 {
			return def
		}
		return value
	}
	out := Limits{
		MaxEvents:   set(in.MaxEvents, defaultMaxEvents),
		MaxKeys:     set(in.MaxKeys, defaultMaxKeys),
		MaxAccounts: set(in.MaxAccounts, defaultMaxAccounts),
		MaxModels:   set(in.MaxModels, defaultMaxModels),
	}
	if out.MaxEvents < 1 || out.MaxEvents > absoluteMaxEvents ||
		out.MaxKeys < 1 || out.MaxKeys > absoluteMaxDims ||
		out.MaxAccounts < 1 || out.MaxAccounts > absoluteMaxDims ||
		out.MaxModels < 1 || out.MaxModels > absoluteMaxDims {
		return Limits{}, fmt.Errorf("usage: invalid storage limits")
	}
	return out, nil
}

func (s *Store) emptyState(now time.Time) persistedUsageV2 {
	now = now.UTC()
	digest := sha256.Sum256(nil)
	return persistedUsageV2{
		SchemaVersion: StorageSchemaVersion,
		TrackingSince: now,
		Events:        make([]Event, 0),
		Legacy:        emptyLegacyUsage(),
		Migration: migrationMetadata{
			MigrationVersion: migrationVersion,
			MigratedAt:       copyTimePtr(&now),
			SourceSHA256:     hex.EncodeToString(digest[:]),
			Completed:        true,
		},
		Health: healthyStatus(),
	}
}

func healthyStatus() Health {
	return Health{State: HealthOK, LastErrorCode: "", PendingEvents: 0}
}

func (s *Store) loadV2(raw []byte) {
	var candidate persistedUsageV2
	if err := json.Unmarshal(raw, &candidate); err != nil {
		s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.v2Path)
		return
	}
	if candidate.SchemaVersion > StorageSchemaVersion {
		s.setStorageError(ErrFutureVersion, HealthCodeFutureVersion, s.v2Path)
		return
	}
	if candidate.SchemaVersion != StorageSchemaVersion || candidate.TrackingSince.IsZero() ||
		candidate.Migration.MigrationVersion != migrationVersion || !candidate.Migration.Completed {
		s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.v2Path)
		return
	}
	if candidate.Events == nil {
		candidate.Events = make([]Event, 0)
	}
	candidate.TrackingSince = candidate.TrackingSince.UTC()
	for _, b := range candidate.Archived {
		if b.Date == "" || b.KeyID == "" || b.AccountID == "" || b.Model == "" ||
			b.Requests < 0 || b.InputTokens < 0 || b.OutputTokens < 0 || b.CachedTokens < 0 || b.TotalTokens < 0 {
			s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.v2Path)
			return
		}
	}
	normalizeLegacy(&candidate.Legacy)
	if err := validateLegacyUsage(candidate.Legacy); err != nil {
		s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.v2Path)
		return
	}
	if len(candidate.Dedup)%48 != 0 {
		s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.v2Path)
		return
	}
	seenEvents := make(map[string]struct{}, len(candidate.Events))
	seenLogical := make(map[string]struct{}, len(candidate.Events))
	for i := range candidate.Events {
		candidate.Events[i] = normalizeEvent(candidate.Events[i])
		ev := candidate.Events[i]
		if err := validateEvent(ev); err != nil {
			s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.v2Path)
			return
		}
		if _, ok := seenEvents[ev.EventID]; ok {
			s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.v2Path)
			return
		}
		if _, ok := seenLogical[ev.LogicalRequestID]; ok {
			s.setStorageError(ErrStorageCorrupt, HealthCodeCorrupt, s.v2Path)
			return
		}
		seenEvents[ev.EventID] = struct{}{}
		seenLogical[ev.LogicalRequestID] = struct{}{}
	}
	if candidate.Health.State == "" {
		candidate.Health = healthyStatus()
	}
	candidate.Health.StoragePath = ""
	s.state = candidate
	s.health = candidate.Health
	s.health.StoragePath = s.v2Path
	if s.health.State == HealthOK {
		s.health.LastErrorCode = ""
	}
	s.rebuildIndexesLocked()
}

func (s *Store) rebuildIndexesLocked() {
	s.archivedIDs = make(map[usageID]usageID, len(s.state.Dedup)/48)
	s.archivedLogical = make(map[usageID]struct{}, len(s.state.Dedup)/48)
	for b := s.state.Dedup; len(b) >= 48; b = b[48:] {
		s.archivedIDs[usageID(b[:16])] = usageID(b[32:48])
		s.archivedLogical[usageID(b[16:32])] = struct{}{}
	}
	s.eventIdx = make(map[string]int, len(s.state.Events))
	s.logicalIdx = make(map[string]string, len(s.state.Events))
	s.keySet = make(map[string]struct{})
	s.accountSet = make(map[string]struct{})
	s.modelSet = make(map[string]struct{})
	for i, ev := range s.state.Events {
		s.eventIdx[ev.EventID] = i
		s.logicalIdx[ev.LogicalRequestID] = ev.EventID
		s.keySet[ev.KeyID] = struct{}{}
		s.accountSet[ev.AccountID] = struct{}{}
		s.modelSet[ev.Model] = struct{}{}
	}
	for _, b := range s.state.Archived {
		s.keySet[b.KeyID] = struct{}{}
		s.accountSet[b.AccountID] = struct{}{}
		s.modelSet[b.Model] = struct{}{}
	}
}

// RecordSuccess 同步写盘。重复且内容一致的 EventID 直接成功；冲突或失败不发布候选。
func (s *Store) RecordSuccess(ctx context.Context, ev Event) error {
	if s == nil {
		return ErrPersistence
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.storageErr != nil {
		s.health.RejectedEvents++
		return s.storageErr
	}
	ev = normalizeEvent(ev)
	if err := validateEvent(ev); err != nil {
		s.markRejected(HealthCodeInvalidEvent, err)
		return err
	}
	if len(s.archivedIDs) > 0 {
		id, logical, body, err := fingerprints(ev)
		if err != nil {
			return fmt.Errorf("%w: invalid event timestamp", ErrInvalidEvent)
		}
		prev, seen := s.archivedIDs[id]
		_, used := s.archivedLogical[logical]
		if seen && prev == body {
			return nil
		}
		if seen || used {
			s.markRejected(HealthCodeDedupConflict, ErrDedupConflict)
			return ErrDedupConflict
		}
	}
	if idx, ok := s.eventIdx[ev.EventID]; ok {
		if eventsEqual(s.state.Events[idx], ev) {
			return nil
		}
		err := fmt.Errorf("%w: event_id already has different content", ErrDedupConflict)
		s.markRejected(HealthCodeDedupConflict, err)
		return err
	}
	if _, ok := s.logicalIdx[ev.LogicalRequestID]; ok {
		err := fmt.Errorf("%w: logical_request_id already has a different event", ErrDedupConflict)
		s.markRejected(HealthCodeDedupConflict, err)
		return err
	}
	if err := s.checkDimensions(ev); err != nil {
		s.markRejected(HealthCodeDimensionLimit, err)
		return err
	}
	needCompact := len(s.state.Events) >= s.limits.MaxEvents
	if needCompact && !s.autoCompact {
		s.markRejected(HealthCodeEventLimit, ErrEventLimit)
		return ErrEventLimit
	}

	// Under s.mu, append only past the published slice length. Existing
	// events and legacy data stay immutable. Compaction mutates bucket totals
	// and therefore must copy the buckets before preparing the candidate.
	candidate := s.state
	if needCompact {
		candidate.Archived = append([]archivedUsageBucket(nil), s.state.Archived...)
		s.compactOldEvents(&candidate)
		if len(candidate.Events) >= s.limits.MaxEvents {
			s.markRejected(HealthCodeEventLimit, ErrEventLimit)
			return ErrEventLimit
		}
	}
	candidate.Events = append(candidate.Events, ev)
	candidate.Health = healthyStatus()
	candidate.Health.RejectedEvents = s.health.RejectedEvents
	now := s.nowFunc().UTC()
	candidate.Health.LastSuccessAt = copyTimePtr(&now)
	if err := s.saveCandidate(candidate); err != nil {
		s.markPersistenceFailure(err)
		return err
	}
	s.state = candidate
	s.health = candidate.Health
	s.health.StoragePath = s.v2Path
	if needCompact {
		s.rebuildIndexesLocked()
	} else {
		s.eventIdx[ev.EventID] = len(candidate.Events) - 1
		s.logicalIdx[ev.LogicalRequestID] = ev.EventID
		s.keySet[ev.KeyID] = struct{}{}
		s.accountSet[ev.AccountID] = struct{}{}
		s.modelSet[ev.Model] = struct{}{}
	}
	return nil
}

func (s *Store) compactOldEvents(state *persistedUsageV2) {
	keep := s.limits.MaxEvents / 2
	if keep < maxRecentRecords {
		keep = min(maxRecentRecords, s.limits.MaxEvents-1)
	}
	if keep < 0 {
		keep = 0
	}
	if len(state.Events) <= keep {
		return
	}
	foldCount := len(state.Events) - keep
	byKey := make(map[string]int, len(state.Archived))
	for i, b := range state.Archived {
		byKey[archivedBucketKey(b.Date, b.KeyID, b.AccountID, b.Model)] = i
	}
	state.Dedup = state.Dedup[:len(state.Dedup):len(state.Dedup)]
	for _, ev := range state.Events[:foldCount] {
		// Already persisted events have successfully passed json.Marshal.
		id, logical, body, _ := fingerprints(ev)
		state.Dedup = append(state.Dedup, id[:]...)
		state.Dedup = append(state.Dedup, logical[:]...)
		state.Dedup = append(state.Dedup, body[:]...)
		day := s.dayKey(ev.CompletedAt)
		k := archivedBucketKey(day, ev.KeyID, ev.AccountID, ev.Model)
		if idx, ok := byKey[k]; ok {
			b := &state.Archived[idx]
			b.Requests++
			b.InputTokens += ev.InputTokens
			b.OutputTokens += ev.OutputTokens
			b.CachedTokens += ev.CachedTokens
			b.TotalTokens += ev.TotalTokens
			b.Estimated = b.Estimated || ev.Estimated
		} else {
			byKey[k] = len(state.Archived)
			state.Archived = append(state.Archived, archivedUsageBucket{
				Date:         day,
				KeyID:        ev.KeyID,
				AccountID:    ev.AccountID,
				Model:        ev.Model,
				Estimated:    ev.Estimated,
				Requests:     1,
				InputTokens:  ev.InputTokens,
				OutputTokens: ev.OutputTokens,
				CachedTokens: ev.CachedTokens,
				TotalTokens:  ev.TotalTokens,
			})
		}
	}
	state.Events = append([]Event(nil), state.Events[foldCount:]...)
}

func archivedBucketKey(day, keyID, accountID, model string) string {
	return day + "\x00" + keyID + "\x00" + accountID + "\x00" + model
}

func (s *Store) checkDimensions(ev Event) error {
	_, keySeen := s.keySet[ev.KeyID]
	_, accountSeen := s.accountSet[ev.AccountID]
	_, modelSeen := s.modelSet[ev.Model]
	if (!keySeen && len(s.keySet) >= s.limits.MaxKeys) ||
		(!accountSeen && len(s.accountSet) >= s.limits.MaxAccounts) ||
		(!modelSeen && len(s.modelSet) >= s.limits.MaxModels) {
		return ErrDimensionLimit
	}
	return nil
}

func (s *Store) saveCandidate(candidate persistedUsageV2) error {
	raw, err := json.Marshal(candidate)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPersistence, err)
	}
	if err := s.writeAtomic(s.v2Path, raw); err != nil {
		return fmt.Errorf("%w: %v", ErrPersistence, err)
	}
	s.fileBytes = int64(len(raw))
	return nil
}

// Capacity reports the last committed file size without filesystem I/O.
func (s *Store) Capacity() (used, limit int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fileBytes, maxUsageFileBytes
}

// Clear 同步清空 v2 和旧 usage.json。旧文件先准备，v2 最后提交；失败时恢复旧文件且不发布内存。
func (s *Store) Clear() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.storageErr != nil {
		return s.storageErr
	}
	candidate := s.emptyState(s.nowFunc())
	candidate.Health.RejectedEvents = s.health.RejectedEvents
	now := s.nowFunc().UTC()
	candidate.Health.LastSuccessAt = copyTimePtr(&now)
	candidate.Migration.ClearedAt = copyTimePtr(&now)
	legacyCandidate := emptyLegacyUsage()
	v2Raw, err := json.Marshal(candidate)
	if err != nil {
		s.markPersistenceFailure(err)
		return fmt.Errorf("%w: %v", ErrPersistence, err)
	}
	legacyRaw, err := json.MarshalIndent(legacyCandidate, "", "  ")
	if err != nil {
		s.markPersistenceFailure(err)
		return fmt.Errorf("%w: %v", ErrPersistence, err)
	}
	oldLegacy, readErr := readFileBounded(s.legacyPath)
	legacyExisted := readErr == nil
	if readErr != nil && !os.IsNotExist(readErr) {
		s.markPersistenceFailure(readErr)
		return fmt.Errorf("%w: %v", ErrPersistence, readErr)
	}
	if err := s.writeAtomic(s.legacyPath, legacyRaw); err != nil {
		s.markPersistenceFailure(err)
		return fmt.Errorf("%w: %v", ErrPersistence, err)
	}
	if err := s.writeAtomic(s.v2Path, v2Raw); err != nil {
		var rollbackErr error
		if legacyExisted {
			rollbackErr = s.writeAtomic(s.legacyPath, oldLegacy)
		} else {
			rollbackErr = os.Remove(s.legacyPath)
		}
		s.markPersistenceFailure(err)
		if rollbackErr != nil {
			return fmt.Errorf("%w: %v (rollback legacy failed: %v)", ErrPersistence, err, rollbackErr)
		}
		return fmt.Errorf("%w: %v", ErrPersistence, err)
	}
	s.fileBytes = int64(len(v2Raw))
	s.state = candidate
	s.health = candidate.Health
	s.health.StoragePath = s.v2Path
	s.rebuildIndexesLocked()
	return nil
}

// ClearedAt 返回最近一次 Clear 的 UTC 时间；从未清空时返回 nil。用于管理端区分“清空后暂无数据”和“尚未追踪”。
func (s *Store) ClearedAt() *time.Time {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return copyTimePtr(s.state.Migration.ClearedAt)
}

// Health 返回当前脱敏健康快照。PendingEvents 恒为 0，因为采用同步写盘且无后台队列。
func (s *Store) Health() Health {
	if s == nil {
		return Health{State: HealthUnhealthy, LastErrorCode: HealthCodePersistence}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneHealth(s.health)
}

func (s *Store) markRejected(code string, _ error) {
	s.health.State = HealthDegraded
	s.health.LastErrorCode = code
	s.health.RejectedEvents++
	s.health.PendingEvents = 0
	s.health.StoragePath = s.v2Path
}

func (s *Store) markPersistenceFailure(_ error) {
	s.health.State = HealthUnhealthy
	s.health.LastErrorCode = HealthCodePersistence
	s.health.ConsecutiveFailures++
	s.health.RejectedEvents++
	s.health.PendingEvents = 0
	s.health.StoragePath = s.v2Path
}

func (s *Store) setStorageError(err error, code, path string) {
	s.storageErr = err
	s.health.State = HealthUnhealthy
	s.health.LastErrorCode = code
	s.health.PendingEvents = 0
	s.health.StoragePath = path
}

func cloneHealth(in Health) Health {
	in.LastSuccessAt = copyTimePtr(in.LastSuccessAt)
	return in
}

func emptyLegacyUsage() persistedUsage {
	return persistedUsage{Version: 1, Daily: make(map[string]*DailyBucket), Recent: make([]Record, 0)}
}

func normalizeLegacy(state *persistedUsage) {
	if state.Version == 0 {
		state.Version = 1
	}
	if state.Daily == nil {
		state.Daily = make(map[string]*DailyBucket)
	}
	if state.Recent == nil {
		state.Recent = make([]Record, 0)
	}
	if len(state.Recent) > maxRecentRecords {
		state.Recent = append([]Record(nil), state.Recent[:maxRecentRecords]...)
	}
	for day, bucket := range state.Daily {
		if bucket == nil {
			delete(state.Daily, day)
			continue
		}
		if bucket.Date == "" {
			bucket.Date = day
		}
		if bucket.ByModel == nil {
			bucket.ByModel = make(map[string]*Counts)
		}
	}
}

func validateLegacyUsage(state persistedUsage) error {
	if state.Version < 0 || state.Version > 1 || !validCounts(state.AllTime) {
		return ErrStorageCorrupt
	}
	for day, bucket := range state.Daily {
		if bucket == nil || day == "" || !validDailyCounts(*bucket) {
			return ErrStorageCorrupt
		}
		for model, counts := range bucket.ByModel {
			if model == "" || counts == nil || !validCounts(*counts) {
				return ErrStorageCorrupt
			}
		}
	}
	for _, rec := range state.Recent {
		if rec.InputTokens < 0 || rec.OutputTokens < 0 || rec.CachedTokens < 0 || rec.TotalTokens < 0 {
			return ErrStorageCorrupt
		}
	}
	return nil
}

func validDailyCounts(bucket DailyBucket) bool {
	return bucket.Requests >= 0 && bucket.InputTokens >= 0 && bucket.OutputTokens >= 0 &&
		bucket.CachedTokens >= 0 && bucket.TotalTokens >= 0
}

func validCounts(c Counts) bool {
	return c.Requests >= 0 && c.InputTokens >= 0 && c.OutputTokens >= 0 &&
		c.CachedTokens >= 0 && c.TotalTokens >= 0
}

func clonePersistedUsage(in persistedUsage) persistedUsage {
	out := persistedUsage{
		Version: in.Version,
		AllTime: in.AllTime,
		Daily:   make(map[string]*DailyBucket, len(in.Daily)),
		Recent:  append([]Record(nil), in.Recent...),
	}
	if out.Recent == nil {
		out.Recent = make([]Record, 0)
	}
	for day, bucket := range in.Daily {
		if bucket == nil {
			continue
		}
		copyBucket := *bucket
		copyBucket.ByModel = make(map[string]*Counts, len(bucket.ByModel))
		for model, counts := range bucket.ByModel {
			if counts == nil {
				continue
			}
			copyCounts := *counts
			copyBucket.ByModel[model] = &copyCounts
		}
		out.Daily[day] = &copyBucket
	}
	return out
}
