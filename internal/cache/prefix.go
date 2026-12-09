package cache

import (
	"container/list"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/toolproto"
	"github.com/vilk/robin2api/internal/wire"
)

const (
	DefaultMaxEntries         = 160
	DefaultMaxEntriesPerOwner = 12
	DefaultIdleTTL            = 20 * time.Minute
	DefaultMaxAge             = 50 * time.Minute
	DefaultMaxTurnsPerConv    = 48
	MaxPromptBytes            = 4 * 1024 * 1024
)

var strictToolCallIDRE = regexp.MustCompile(`^call([0-9a-f]{24})$`)

// NormalizeToolCallID 将纯字母数字格式的 `call<24hex>` 规整为 `call_<24hex>`，其余 ID 保持原样。
func NormalizeToolCallID(id string) string {
	if m := strictToolCallIDRE.FindStringSubmatch(id); m != nil {
		return "call_" + m[1]
	}
	return id
}

// ChatMessage 表示参与前缀哈希与增量拼接的标准化消息结构。
type ChatMessage struct {
	Role       string                     `json:"role"`
	Name       string                     `json:"name,omitempty"`
	Content    string                     `json:"content"`
	ToolCallID string                     `json:"tool_call_id,omitempty"`
	ToolCalls  []toolproto.ParsedToolCall `json:"tool_calls,omitempty"`
}

// PlanInput 携带判定前缀缓存是否可命中或写入种子所需的请求上下文。
type PlanInput struct {
	Model          string
	ThinkingLevel  int
	Messages       []ChatMessage
	Policy         *toolproto.Policy
	StoreDisabled  bool
	HasImages      bool
	HasStructured  bool
	NativeSearch   bool
	NativeYoutube  bool
	FullPromptLen  int
}

// ContinuationPlan 描述当前请求是否可复用已缓存会话游标或写入新游标。
type ContinuationPlan struct {
	Eligible         bool
	CanHit           bool
	CanSeed          bool
	PrefixHash       string
	DeltaPrompt      string
	FullPromptChars  int
	DeltaPromptChars int
	policyHash       string
	normalizedAll    []normalizedMsg
}

type normalizedMsg struct {
	Role       string           `json:"role"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	Content    string           `json:"content"`
	ToolCalls  []normalizedCall `json:"tool_calls,omitempty"`
}

type normalizedCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

func normalizeMessage(m ChatMessage) normalizedMsg {
	switch m.Role {
	case "tool":
		return normalizedMsg{
			Role:       "tool",
			ToolCallID: NormalizeToolCallID(m.ToolCallID),
			Content:    m.Content,
		}
	case "assistant":
		if len(m.ToolCalls) == 0 {
			return normalizedMsg{Role: "assistant", Content: m.Content}
		}
		calls := make([]normalizedCall, 0, len(m.ToolCalls))
		for _, c := range m.ToolCalls {
			canonArgs := c.Function.Arguments
			if parsed, err := toolproto.ParseBoundedJSON(c.Function.Arguments, 400); err == nil {
				canonArgs = toolproto.CanonicalJSON(parsed)
			}
			calls = append(calls, normalizedCall{
				ID:        NormalizeToolCallID(c.ID),
				Name:      c.Function.Name,
				Arguments: canonArgs,
			})
		}
		content := m.Content
		if strings.TrimSpace(content) == "" {
			content = ""
		}
		return normalizedMsg{Role: "assistant", Content: content, ToolCalls: calls}
	default:
		return normalizedMsg{Role: m.Role, Content: m.Content}
	}
}

func hashPrefix(policyHash string, msgs []normalizedMsg) string {
	h := sha256.New()
	h.Write([]byte("robin2api-prefix-v1:"))
	h.Write([]byte(policyHash))
	for _, m := range msgs {
		h.Write([]byte{0})
		b, _ := json.Marshal(m)
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// BuildPlan 评估请求是否符合前缀缓存条件，校验 ID 冲突并生成增量提示与前缀哈希。
func BuildPlan(in PlanInput) ContinuationPlan {
	if in.StoreDisabled || in.HasImages || in.HasStructured || in.NativeSearch || in.NativeYoutube {
		return ContinuationPlan{}
	}
	if in.Model == "" || in.Model == "gemini-auto" || len(in.Messages) == 0 {
		return ContinuationPlan{}
	}

	// 同历史内 ID 归一化冲突保护：若同时存在 `call<24hex>` 与 `call_<24hex>`，直接跳过缓存。
	seenNormIDs := make(map[string]string)
	for _, m := range in.Messages {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				norm := NormalizeToolCallID(tc.ID)
				if prev, exists := seenNormIDs[norm]; exists && prev != tc.ID {
					return ContinuationPlan{}
				}
				seenNormIDs[norm] = tc.ID
			}
		}
	}

	lastAsst := -1
	for i := len(in.Messages) - 1; i >= 0; i-- {
		if in.Messages[i].Role == "assistant" {
			lastAsst = i
			break
		}
	}
	if lastAsst == len(in.Messages)-1 {
		return ContinuationPlan{}
	}

	serializedTools := "[]"
	choiceMode := "auto"
	forced := ""
	if in.Policy != nil {
		serializedTools = in.Policy.SerializedTools
		choiceMode = in.Policy.ChoiceMode
		forced = in.Policy.ForcedName
	}
	polBytes, _ := json.Marshal(map[string]any{
		"model":    in.Model,
		"thinking": in.ThinkingLevel,
		"tools":    serializedTools,
		"choice":   choiceMode,
		"forced":   forced,
	})
	phSum := sha256.Sum256(polBytes)
	policyHash := hex.EncodeToString(phSum[:])

	normAll := make([]normalizedMsg, len(in.Messages))
	for i, m := range in.Messages {
		normAll[i] = normalizeMessage(m)
	}

	plan := ContinuationPlan{
		Eligible:        true,
		CanSeed:         true,
		FullPromptChars: in.FullPromptLen,
		policyHash:      policyHash,
		normalizedAll:   normAll,
	}

	if lastAsst >= 0 {
		rawDelta := in.Messages[lastAsst+1:]
		allSafe := len(rawDelta) > 0
		for _, m := range rawDelta {
			if m.Role != "user" && m.Role != "tool" {
				allSafe = false
				break
			}
		}
		if allSafe {
			prevAsst := in.Messages[lastAsst]
			type callMeta struct {
				idx  int
				name string
			}
			callByID := make(map[string]callMeta, len(prevAsst.ToolCalls))
			for idx, c := range prevAsst.ToolCalls {
				callByID[c.ID] = callMeta{idx: idx, name: c.Function.Name}
				callByID[NormalizeToolCallID(c.ID)] = callMeta{idx: idx, name: c.Function.Name}
			}
			var parts []string
			hasToolRes := false
			for _, m := range rawDelta {
				if m.Role == "user" {
					parts = append(parts, "### User\n"+m.Content)
				} else {
					hasToolRes = true
					var idxPtr *int
					var fnName string
					if meta, ok := callByID[m.ToolCallID]; ok {
						i := meta.idx
						idxPtr = &i
						fnName = meta.name
					} else if meta, ok := callByID[NormalizeToolCallID(m.ToolCallID)]; ok {
						i := meta.idx
						idxPtr = &i
						fnName = meta.name
					}
					parts = append(parts, toolproto.FormatCallerToolResult(m.ToolCallID, m.Content, idxPtr, fnName))
				}
			}
			tail := ""
			if in.Policy != nil && in.Policy.Enabled {
				tail = toolproto.BuildToolTailReminder(in.Policy)
			} else if hasToolRes {
				tail = "\n\n" + toolproto.BuildToolInstruction(nil)
			}
			delta := strings.Join(parts, "\n\n") + tail
			if len(delta) <= MaxPromptBytes {
				plan.CanHit = true
				plan.PrefixHash = hashPrefix(policyHash, normAll[:lastAsst+1])
				plan.DeltaPrompt = delta
				plan.DeltaPromptChars = len(delta)
			}
		}
	}
	return plan
}

// ComputeNextPrefixHash 计算追加本轮助手回复后的下一轮前缀键。
func (p ContinuationPlan) ComputeNextPrefixHash(assistantMsg ChatMessage) string {
	if !p.Eligible || assistantMsg.Role != "assistant" {
		return ""
	}
	all := make([]normalizedMsg, len(p.normalizedAll)+1)
	copy(all, p.normalizedAll)
	all[len(p.normalizedAll)] = normalizeMessage(assistantMsg)
	return hashPrefix(p.policyHash, all)
}

// Guard 记录回合开始时的代际计数，避免停用或吊销后产生过期写入。
type Guard struct {
	Epoch        uint64
	OwnerEpoch   uint64
	AccountEpoch uint64
}

// StatsSnapshot 输出不含敏感内容的前缀缓存运行统计。
type StatsSnapshot struct {
	Enabled        bool  `json:"enabled"`
	Entries        int   `json:"entries"`
	MaxEntries     int   `json:"max_entries"`
	Leased         int   `json:"leased"`
	Hits           int64 `json:"hits"`
	Misses         int64 `json:"misses"`
	Seeds          int64 `json:"seeds"`
	Fallbacks      int64 `json:"fallbacks"`
	Bypasses       int64 `json:"bypasses"`
	Evictions      int64 `json:"evictions"`
	SavedWireBytes int64 `json:"saved_wire_bytes"`
}

// Lease 表示对单个已缓存会话游标的独占写租约。
type Lease struct {
	AccountID string
	ConvID    string
	ContBytes []byte
	Turns     int

	cache      *PrefixCache
	entry      *cursorEntry
	owner      string
	partition  string
	generation uint64
	guard      Guard
	finished   bool
}

type cursorEntry struct {
	key        string
	owner      string
	partition  string
	accountID  string
	convID     string
	contBytes  []byte
	createdAt  time.Time
	lastUsedAt time.Time
	turns      int
	leased     bool
	generation uint64
	alive      bool
	elem       *list.Element
}

// PrefixCache 是仅驻留内存、按进程随机 HMAC 隔离的单写租约会话游标缓存。
type PrefixCache struct {
	mu            sync.Mutex
	secret        []byte
	maxEntries    int
	maxPerOwner   int
	idleTTL       time.Duration
	maxAge        time.Duration
	maxTurns      int
	now           func() time.Time

	ll            *list.List
	byKey         map[string]*cursorEntry
	byConvID      map[string]*cursorEntry
	ownerCounts   map[string]int
	epoch         uint64
	ownerEpochs   map[string]uint64
	accountEpochs map[string]uint64

	hits           int64
	misses         int64
	seeds          int64
	fallbacks      int64
	bypasses       int64
	evictions      int64
	savedWireBytes int64
}

// NewPrefixCache 创建一个新的进程内纯内存前缀缓存实例。
func NewPrefixCache() *PrefixCache {
	sec := make([]byte, 32)
	_, _ = rand.Read(sec)
	return &PrefixCache{
		secret:        sec,
		maxEntries:    DefaultMaxEntries,
		maxPerOwner:   DefaultMaxEntriesPerOwner,
		idleTTL:       DefaultIdleTTL,
		maxAge:        DefaultMaxAge,
		maxTurns:      DefaultMaxTurnsPerConv,
		now:           time.Now,
		ll:            list.New(),
		byKey:         make(map[string]*cursorEntry),
		byConvID:      make(map[string]*cursorEntry),
		ownerCounts:   make(map[string]int),
		ownerEpochs:   make(map[string]uint64),
		accountEpochs: make(map[string]uint64),
	}
}

func (c *PrefixCache) hmacKey(owner, partition, prefixHash string) string {
	mac := hmac.New(sha256.New, c.secret)
	mac.Write([]byte("robin2api-cache:"))
	mac.Write([]byte(owner))
	mac.Write([]byte{':'})
	mac.Write([]byte(partition))
	mac.Write([]byte{':'})
	mac.Write([]byte(prefixHash))
	return hex.EncodeToString(mac.Sum(nil))
}

func validHandle(convID string, contBytes []byte) bool {
	return convID != "" && len(convID) <= wire.MaxConversationIDLen &&
		len(contBytes) > 0 && len(contBytes) <= wire.MaxContinuationBytes
}

func (c *PrefixCache) isExpiredLocked(e *cursorEntry, now time.Time) bool {
	return now.Sub(e.lastUsedAt) > c.idleTTL ||
		now.Sub(e.createdAt) > c.maxAge ||
		e.turns >= c.maxTurns
}

func (c *PrefixCache) deleteEntryLocked(e *cursorEntry, countEviction bool) {
	if cur, ok := c.byKey[e.key]; ok && cur == e {
		delete(c.byKey, e.key)
		c.ownerCounts[e.owner]--
		if c.ownerCounts[e.owner] <= 0 {
			delete(c.ownerCounts, e.owner)
		}
		if countEviction {
			c.evictions++
		}
	}
	if cur, ok := c.byConvID[e.convID]; ok && cur == e {
		delete(c.byConvID, e.convID)
	}
	if e.elem != nil {
		c.ll.Remove(e.elem)
		e.elem = nil
	}
	e.alive = false
}

func (c *PrefixCache) purgeExpiredLocked(now time.Time) {
	for elem := c.ll.Back(); elem != nil; {
		prev := elem.Prev()
		e := elem.Value.(*cursorEntry)
		if !e.leased && c.isExpiredLocked(e, now) {
			c.deleteEntryLocked(e, true)
		}
		elem = prev
	}
}

func (c *PrefixCache) evictOldestLocked(owner string) bool {
	for elem := c.ll.Back(); elem != nil; elem = elem.Prev() {
		e := elem.Value.(*cursorEntry)
		if e.leased {
			continue
		}
		if owner != "" && e.owner != owner {
			continue
		}
		c.deleteEntryLocked(e, true)
		return true
	}
	return false
}

// CaptureGuard 在回合开始时记录当前代际快照，用于提交前校验。
func (c *PrefixCache) CaptureGuard(owner, accountID string) Guard {
	c.mu.Lock()
	defer c.mu.Unlock()
	return Guard{
		Epoch:        c.epoch,
		OwnerEpoch:   c.ownerEpochs[owner],
		AccountEpoch: c.accountEpochs[accountID],
	}
}

func (c *PrefixCache) guardValidLocked(g Guard, owner, accountID string) bool {
	if g.Epoch != c.epoch {
		return false
	}
	if owner != "" && g.OwnerEpoch != c.ownerEpochs[owner] {
		return false
	}
	if accountID != "" && g.AccountEpoch != c.accountEpochs[accountID] {
		return false
	}
	return true
}

// LookupAccount 查询缓存前缀对应的亲和账号 ID，不占用租约。
func (c *PrefixCache) LookupAccount(owner, partition, prefixHash string) string {
	if owner == "" || prefixHash == "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.byKey[c.hmacKey(owner, partition, prefixHash)]
	if !ok || e.leased || c.isExpiredLocked(e, c.now()) {
		return ""
	}
	return e.accountID
}

// AcquireLease 非阻塞地尝试独占获取指定前缀的游标租约；并发分叉时直接未命中。
func (c *PrefixCache) AcquireLease(owner, partition, prefixHash string, allowedAccounts map[string]bool) *Lease {
	c.mu.Lock()
	defer c.mu.Unlock()
	if owner == "" || prefixHash == "" {
		c.misses++
		return nil
	}
	now := c.now()
	c.purgeExpiredLocked(now)
	key := c.hmacKey(owner, partition, prefixHash)
	e, ok := c.byKey[key]
	if !ok || e.leased {
		c.misses++
		return nil
	}
	if c.isExpiredLocked(e, now) {
		c.deleteEntryLocked(e, true)
		c.misses++
		return nil
	}
	if allowedAccounts != nil && !allowedAccounts[e.accountID] {
		c.misses++
		return nil
	}
	e.leased = true
	e.generation++
	c.hits++
	return &Lease{
		AccountID:  e.accountID,
		ConvID:     e.convID,
		ContBytes:  append([]byte(nil), e.contBytes...),
		Turns:      e.turns,
		cache:      c,
		entry:      e,
		owner:      owner,
		partition:  partition,
		generation: e.generation,
		guard: Guard{
			Epoch:        c.epoch,
			OwnerEpoch:   c.ownerEpochs[owner],
			AccountEpoch: c.accountEpochs[e.accountID],
		},
	}
}

// Commit 在本轮干净结束后推进游标到新的前缀键。
func (l *Lease) Commit(nextPrefixHash, nextConvID string, nextContBytes []byte, savedWireBytes int64) bool {
	if l == nil {
		return false
	}
	c := l.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if l.finished {
		return false
	}
	l.finished = true
	e := l.entry
	if !e.alive || e.generation != l.generation || !c.guardValidLocked(l.guard, l.owner, e.accountID) ||
		nextPrefixHash == "" || !validHandle(nextConvID, nextContBytes) || nextConvID != e.convID {
		if e.alive && e.generation == l.generation {
			c.deleteEntryLocked(e, false)
		}
		return false
	}
	now := c.now()
	nextTurns := e.turns + 1
	if now.Sub(e.createdAt) > c.maxAge || nextTurns >= c.maxTurns {
		c.deleteEntryLocked(e, true)
		if savedWireBytes > 0 {
			c.savedWireBytes += savedWireBytes
		}
		return false
	}
	nextKey := c.hmacKey(l.owner, l.partition, nextPrefixHash)
	if col, exists := c.byKey[nextKey]; exists && col != e {
		c.deleteEntryLocked(col, true)
	}
	delete(c.byKey, e.key)
	e.key = nextKey
	e.contBytes = append([]byte(nil), nextContBytes...)
	e.turns = nextTurns
	e.lastUsedAt = now
	e.leased = false
	c.byKey[nextKey] = e
	if e.elem != nil {
		c.ll.MoveToFront(e.elem)
	}
	if savedWireBytes > 0 {
		c.savedWireBytes += savedWireBytes
	}
	return true
}

// Invalidate 在游标失效回退或请求中止时丢弃当前租约条目。
func (l *Lease) Invalidate() {
	if l == nil {
		return
	}
	c := l.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if l.finished {
		return
	}
	l.finished = true
	if l.entry.alive && l.entry.generation == l.generation {
		c.deleteEntryLocked(l.entry, false)
	}
}

// SaveTurnCursor 在完整回放回合干净结束后写入新的会话游标。
func (c *PrefixCache) SaveTurnCursor(owner, partition, accountID, nextPrefixHash, convID string, contBytes []byte, g Guard) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.guardValidLocked(g, owner, accountID) {
		return false
	}
	if owner == "" || accountID == "" || nextPrefixHash == "" || !validHandle(convID, contBytes) {
		return false
	}
	now := c.now()
	c.purgeExpiredLocked(now)

	if prev, ok := c.byConvID[convID]; ok {
		if prev.leased {
			return false
		}
		c.deleteEntryLocked(prev, false)
	}
	key := c.hmacKey(owner, partition, nextPrefixHash)
	if prev, ok := c.byKey[key]; ok {
		if prev.leased {
			return false
		}
		c.deleteEntryLocked(prev, false)
	}

	for c.ownerCounts[owner] >= c.maxPerOwner {
		if !c.evictOldestLocked(owner) {
			return false
		}
	}
	for len(c.byKey) >= c.maxEntries {
		if !c.evictOldestLocked("") {
			return false
		}
	}

	e := &cursorEntry{
		key:        key,
		owner:      owner,
		partition:  partition,
		accountID:  accountID,
		convID:     convID,
		contBytes:  append([]byte(nil), contBytes...),
		createdAt:  now,
		lastUsedAt: now,
		turns:      1,
		alive:      true,
	}
	e.elem = c.ll.PushFront(e)
	c.byKey[key] = e
	c.byConvID[convID] = e
	c.ownerCounts[owner]++
	c.seeds++
	return true
}

// RecordFallback 记录一次增量续聊失败回退到全量回放的事件。
func (c *PrefixCache) RecordFallback() {
	c.mu.Lock()
	c.fallbacks++
	c.mu.Unlock()
}

// RecordBypass 记录一次不满足条件而跳过前缀缓存的请求。
func (c *PrefixCache) RecordBypass() {
	c.mu.Lock()
	c.bypasses++
	c.mu.Unlock()
}

// EvictByAccount 清除指定账号关联的全部游标并递增其代际计数。
func (c *PrefixCache) EvictByAccount(accountID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accountEpochs[accountID]++
	removed := 0
	for _, e := range c.byKey {
		if e.accountID == accountID {
			c.deleteEntryLocked(e, true)
			removed++
		}
	}
	return removed
}

// EvictByOwner 清除指定 API 密钥关联的全部游标并递增其代际计数。
func (c *PrefixCache) EvictByOwner(owner string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ownerEpochs[owner]++
	removed := 0
	for _, e := range c.byKey {
		if e.owner == owner {
			c.deleteEntryLocked(e, true)
			removed++
		}
	}
	return removed
}

// Clear 清空全部缓存游标并递增全局代际计数。
func (c *PrefixCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	for _, e := range c.byKey {
		e.alive = false
	}
	c.ll.Init()
	c.byKey = make(map[string]*cursorEntry)
	c.byConvID = make(map[string]*cursorEntry)
	c.ownerCounts = make(map[string]int)
}

// Snapshot 返回当前前缀缓存的统计快照。
func (c *PrefixCache) Snapshot(enabled bool) StatsSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	leased := 0
	for _, e := range c.byKey {
		if e.leased {
			leased++
		}
	}
	return StatsSnapshot{
		Enabled:        enabled,
		Entries:        len(c.byKey),
		MaxEntries:     c.maxEntries,
		Leased:         leased,
		Hits:           c.hits,
		Misses:         c.misses,
		Seeds:          c.seeds,
		Fallbacks:      c.fallbacks,
		Bypasses:       c.bypasses,
		Evictions:      c.evictions,
		SavedWireBytes: c.savedWireBytes,
	}
}
