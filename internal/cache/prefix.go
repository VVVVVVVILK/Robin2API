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
	DefaultCleanupBlockTTL    = 24 * time.Hour
	DefaultMaxCleanupBlocked  = 4096
	MaxPromptBytes            = 4 * 1024 * 1024
	CompactThreshold          = MaxPromptBytes * 7 / 8
	// Only long histories receive a short grace period for client compaction.
	compactionGraceTurns = 8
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
	Model         string
	ThinkingLevel int
	Messages      []ChatMessage
	Policy        *toolproto.Policy
	StoreDisabled bool
	HasImages     bool
	HasStructured bool
	NativeSearch  bool
	NativeYoutube bool
	FullPromptLen int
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
		"model":       in.Model,
		"thinking":    in.ThinkingLevel,
		"tools":       serializedTools,
		"choice":      choiceMode,
		"forced":      forced,
		"single_call": in.Policy != nil && in.Policy.SingleCall,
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
	BusyMisses     int64 `json:"busy_misses"`
	NotFoundMisses int64 `json:"not_found_misses"`
	TurnRotations  int64 `json:"turn_rotations"`
	AgeRotations   int64 `json:"age_rotations"`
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
	scoped     bool
	finished   bool
}

type cursorEntry struct {
	grace      bool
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
	mu          sync.Mutex
	secret      []byte
	maxEntries  int
	maxPerOwner int
	idleTTL     time.Duration
	maxAge      time.Duration
	maxTurns    int
	cleanupBlockTTL   time.Duration
	maxCleanupBlocked int
	now         func() time.Time

	ll                 *list.List
	byKey              map[string]*cursorEntry
	byConvID           map[string]*cursorEntry
	byAccountConv      map[string]map[string]*cursorEntry
	ownerCounts        map[string]int
	epoch              uint64
	ownerEpochs        map[string]uint64
	accountEpochs      map[string]uint64
	convEpochs         map[string]uint64
	cleanupPending     map[string]CleanupPermit
	cleanupBlocked     map[string]*cleanupBlockEntry
	cleanupBlockedList *list.List
	cleanupGenerations map[string]uint64

	busyMisses     int64
	notFoundMisses int64
	turnRotations  int64
	ageRotations   int64
	hits           int64
	misses         int64
	seeds          int64
	fallbacks      int64
	bypasses       int64
	evictions      int64
	savedWireBytes int64
}

type cleanupBlockEntry struct {
	key       string
	blockedAt time.Time
	elem      *list.Element
}

// NewPrefixCache 创建一个新的进程内纯内存前缀缓存实例。
func NewPrefixCache() *PrefixCache {
	sec := make([]byte, 32)
	_, _ = rand.Read(sec)
	return &PrefixCache{
		secret:             sec,
		maxEntries:         DefaultMaxEntries,
		maxPerOwner:        DefaultMaxEntriesPerOwner,
		idleTTL:            DefaultIdleTTL,
		maxAge:             DefaultMaxAge,
		maxTurns:           DefaultMaxTurnsPerConv,
		cleanupBlockTTL:    DefaultCleanupBlockTTL,
		maxCleanupBlocked:  DefaultMaxCleanupBlocked,
		now:                time.Now,
		ll:                 list.New(),
		byKey:              make(map[string]*cursorEntry),
		byConvID:           make(map[string]*cursorEntry),
		byAccountConv:      make(map[string]map[string]*cursorEntry),
		ownerCounts:        make(map[string]int),
		ownerEpochs:        make(map[string]uint64),
		accountEpochs:      make(map[string]uint64),
		convEpochs:         make(map[string]uint64),
		cleanupPending:     make(map[string]CleanupPermit),
		cleanupBlocked:     make(map[string]*cleanupBlockEntry),
		cleanupBlockedList: list.New(),
		cleanupGenerations: make(map[string]uint64),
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

func (c *PrefixCache) scopedKey(accountID, owner, partition, prefixHash string) string {
	mac := hmac.New(sha256.New, c.secret)
	mac.Write([]byte("robin2api-cache:v2:"))
	mac.Write([]byte(accountID))
	mac.Write([]byte{0})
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

func (c *PrefixCache) turnLimit(grace bool) int {
	if grace {
		return c.maxTurns + compactionGraceTurns
	}
	return c.maxTurns
}

func (c *PrefixCache) isExpiredLocked(e *cursorEntry, now time.Time) bool {
	return now.Sub(e.lastUsedAt) > c.idleTTL ||
		now.Sub(e.createdAt) > c.maxAge ||
		e.turns >= c.turnLimit(e.grace)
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
	if entries, ok := c.byAccountConv[e.accountID]; ok {
		if cur, exists := entries[e.convID]; exists && cur == e {
			delete(entries, e.convID)
		}
		if len(entries) == 0 {
			delete(c.byAccountConv, e.accountID)
		}
	}
	if e.elem != nil {
		c.ll.Remove(e.elem)
		e.elem = nil
	}
	e.alive = false
}

// CleanupPermit is the atomically acquired cleanup permission for one
// account-bound conversation. It is a short in-memory lock, never a network
// operation lease.
type CleanupPermit struct {
	AccountID      string
	ConversationID string
	ListingVersion string
	Generation     uint64
}

func cleanupKey(accountID, conversationID string) string {
	return accountID + "\x00" + conversationID
}

// CleanupProtection is the account-bound, read-only protection view exposed to
// the conversations service adapter. It never crosses the cache mutex for I/O.
type CleanupProtection struct {
	Leased         bool
	UsableCursor   bool
	Committing     bool
	CleanupPending bool
	Generation     uint64
}

func (p CleanupProtection) Protected() bool {
	return p.Leased || p.UsableCursor || p.Committing || p.CleanupPending
}

func (c *PrefixCache) cleanupBlockLimit() int {
	if c.maxCleanupBlocked > 0 {
		return c.maxCleanupBlocked
	}
	return DefaultMaxCleanupBlocked
}

func (c *PrefixCache) cleanupBlockExpiry() time.Duration {
	if c.cleanupBlockTTL > 0 {
		return c.cleanupBlockTTL
	}
	return DefaultCleanupBlockTTL
}

func (c *PrefixCache) removeCleanupBlockedLocked(key string) {
	e, ok := c.cleanupBlocked[key]
	if !ok {
		return
	}
	delete(c.cleanupBlocked, key)
	if e.elem != nil && c.cleanupBlockedList != nil {
		c.cleanupBlockedList.Remove(e.elem)
		e.elem = nil
	}
}

func (c *PrefixCache) hasActiveAccountConvLocked(cleanupKeyValue string) bool {
	accID, convID, ok := strings.Cut(cleanupKeyValue, "\x00")
	if !ok {
		return false
	}
	entries := c.byAccountConv[accID]
	if entries == nil {
		return false
	}
	e, exists := entries[convID]
	return exists && e != nil && e.alive
}

func (c *PrefixCache) pruneCleanupMetadataLocked(now time.Time) {
	ttl := c.cleanupBlockExpiry()
	limit := c.cleanupBlockLimit()
	if c.cleanupBlockedList != nil {
		for elem := c.cleanupBlockedList.Back(); elem != nil; {
			prev := elem.Prev()
			e := elem.Value.(*cleanupBlockEntry)
			if now.Sub(e.blockedAt) >= ttl {
				c.removeCleanupBlockedLocked(e.key)
				if c.cleanupPending[e.key].ConversationID == "" && !c.hasActiveAccountConvLocked(e.key) {
					delete(c.cleanupGenerations, e.key)
					delete(c.convEpochs, e.key)
				}
			} else {
				break
			}
			elem = prev
		}
		for len(c.cleanupBlocked) > limit {
			back := c.cleanupBlockedList.Back()
			if back == nil {
				break
			}
			e := back.Value.(*cleanupBlockEntry)
			c.removeCleanupBlockedLocked(e.key)
			if c.cleanupPending[e.key].ConversationID == "" && !c.hasActiveAccountConvLocked(e.key) {
				delete(c.cleanupGenerations, e.key)
				delete(c.convEpochs, e.key)
			}
		}
	}
	metaLimit := limit * 2
	if len(c.cleanupGenerations) > metaLimit {
		for k := range c.cleanupGenerations {
			if len(c.cleanupGenerations) <= limit {
				break
			}
			if c.cleanupPending[k].ConversationID == "" && c.cleanupBlocked[k] == nil && !c.hasActiveAccountConvLocked(k) {
				delete(c.cleanupGenerations, k)
			}
		}
	}
	if len(c.convEpochs) > metaLimit {
		for k := range c.convEpochs {
			if len(c.convEpochs) <= limit {
				break
			}
			if c.cleanupPending[k].ConversationID == "" && c.cleanupBlocked[k] == nil && !c.hasActiveAccountConvLocked(k) {
				delete(c.convEpochs, k)
			}
		}
	}
}

func (c *PrefixCache) isCleanupBlockedLocked(key string, now time.Time) bool {
	e, ok := c.cleanupBlocked[key]
	if !ok {
		return false
	}
	if now.Sub(e.blockedAt) >= c.cleanupBlockExpiry() {
		c.removeCleanupBlockedLocked(key)
		if c.cleanupPending[key].ConversationID == "" && !c.hasActiveAccountConvLocked(key) {
			delete(c.cleanupGenerations, key)
			delete(c.convEpochs, key)
		}
		return false
	}
	return true
}

func (c *PrefixCache) markCleanupBlockedLocked(key string, now time.Time) {
	if c.cleanupBlocked == nil {
		c.cleanupBlocked = make(map[string]*cleanupBlockEntry)
	}
	if c.cleanupBlockedList == nil {
		c.cleanupBlockedList = list.New()
	}
	if e, ok := c.cleanupBlocked[key]; ok {
		e.blockedAt = now
		c.cleanupBlockedList.MoveToFront(e.elem)
	} else {
		e := &cleanupBlockEntry{key: key, blockedAt: now}
		e.elem = c.cleanupBlockedList.PushFront(e)
		c.cleanupBlocked[key] = e
	}
	c.pruneCleanupMetadataLocked(now)
}

func (c *PrefixCache) cleanupProtectedLocked(accountID, conversationID string) bool {
	key := cleanupKey(accountID, conversationID)
	now := c.now()
	if c.cleanupPending[key].ConversationID != "" || c.isCleanupBlockedLocked(key, now) {
		return true
	}
	entry, ok := c.byAccountConv[accountID][conversationID]
	if !ok || entry == nil || !entry.alive {
		return false
	}
	return entry.leased || !c.isExpiredLocked(entry, now)
}

// InspectCleanupProtection returns a metadata-only snapshot for one
// AccountID+ConversationID. The lock is held briefly and no entry is mutated.
func (c *PrefixCache) InspectCleanupProtection(accountID, conversationID string) CleanupProtection {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := cleanupKey(accountID, conversationID)
	now := c.now()
	pending := c.cleanupPending[key].ConversationID != "" || c.isCleanupBlockedLocked(key, now)
	generation := c.cleanupGenerations[key]
	entries := c.byAccountConv[accountID]
	if entries == nil {
		return CleanupProtection{CleanupPending: pending, Generation: generation}
	}
	entry, ok := entries[conversationID]
	if !ok || entry == nil {
		return CleanupProtection{CleanupPending: pending, Generation: generation}
	}
	if !entry.alive {
		return CleanupProtection{CleanupPending: pending, Generation: generation}
	}
	leased := entry.leased
	return CleanupProtection{
		Leased:         leased,
		UsableCursor:   !leased && !c.isExpiredLocked(entry, now),
		Committing:     leased && !entry.alive,
		CleanupPending: pending,
		Generation:     generation,
	}
}

// AcquireCleanup atomically sets cleanup_pending for one account-bound
// conversation. It rejects active leases, usable cursors and concurrent
// cleanup permits, and makes lease/seed/commit fail closed until released.
func (c *PrefixCache) AcquireCleanup(permit CleanupPermit) (CleanupPermit, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if permit.AccountID == "" || permit.ConversationID == "" || permit.ListingVersion == "" {
		return CleanupPermit{}, false
	}
	if c.cleanupProtectedLocked(permit.AccountID, permit.ConversationID) {
		return CleanupPermit{}, false
	}
	key := cleanupKey(permit.AccountID, permit.ConversationID)
	generation := c.cleanupGenerations[key] + 1
	c.cleanupGenerations[key] = generation
	permit.Generation = generation
	c.cleanupPending[key] = permit
	return permit, true
}

// ConfirmCleanup is called only after an authoritative confirmed or
// already-absent result. It invalidates the account-bound cursor, advances the
// generation and epoch, and keeps the conversation protected so a late lease
// commit cannot resurrect it.
func (c *PrefixCache) ConfirmCleanup(permit CleanupPermit) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := cleanupKey(permit.AccountID, permit.ConversationID)
	held, ok := c.cleanupPending[key]
	if !ok || held.Generation != permit.Generation {
		return false
	}
	c.genEvictLocked(permit.AccountID, permit.ConversationID, true)
	c.cleanupGenerations[key]++
	c.convEpochs[key]++
	delete(c.cleanupPending, key)
	c.markCleanupBlockedLocked(key, c.now())
	return true
}

// ReleaseCleanup drops a cleanup permission. keepProtected is used for
// dispatched-but-unknown operations so late cursor writes and new cleanup stay
// blocked until an authoritative result is obtained.
func (c *PrefixCache) ReleaseCleanup(permit CleanupPermit, keepProtected bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := cleanupKey(permit.AccountID, permit.ConversationID)
	held, ok := c.cleanupPending[key]
	if !ok || held.Generation != permit.Generation {
		return false
	}
	delete(c.cleanupPending, key)
	if keepProtected {
		c.cleanupGenerations[key]++
		c.convEpochs[key]++
		c.markCleanupBlockedLocked(key, c.now())
	} else {
		c.pruneCleanupMetadataLocked(c.now())
	}
	return true
}

// SaveTurnCursorForAccount 在账号隔离的前缀键和会话维度写入游标，并用该
// (AccountID, ConversationID) 的清理许可/阻断状态做失败关闭校验。
func (c *PrefixCache) SaveTurnCursorForAccount(owner, partition, accountID, convID, nextPrefixHash string, contBytes []byte, g Guard) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.guardValidLocked(g, owner, accountID) {
		return false
	}
	if owner == "" || accountID == "" || convID == "" || nextPrefixHash == "" || !validHandle(convID, contBytes) {
		return false
	}
	cleanupKeyValue := cleanupKey(accountID, convID)
	now := c.now()
	if c.cleanupPending[cleanupKeyValue].ConversationID != "" || c.isCleanupBlockedLocked(cleanupKeyValue, now) {
		return false
	}
	key := c.scopedKey(accountID, owner, partition, convID+"\x00"+nextPrefixHash)
	if prev, ok := c.byKey[key]; ok {
		if prev.leased {
			return false
		}
		c.deleteEntryLocked(prev, false)
	}
	c.purgeExpiredLocked(now)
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
	if c.byAccountConv[accountID] == nil {
		c.byAccountConv[accountID] = make(map[string]*cursorEntry)
	}
	c.byAccountConv[accountID][convID] = e
	c.ownerCounts[owner]++
	c.seeds++
	return true
}

// AllowCleanupForTest clears the conservative post-confirm protection for a
// synthetic test that explicitly wants to exercise a new lifecycle.
func (c *PrefixCache) AllowCleanupForTest(accountID, conversationID string) {
	c.mu.Lock()
	c.removeCleanupBlockedLocked(cleanupKey(accountID, conversationID))
	c.mu.Unlock()
}

func (c *PrefixCache) genEvictLocked(accountID, conversationID string, countEviction bool) {
	for _, entries := range c.byKey {
		if entries.accountID == accountID && entries.convID == conversationID {
			c.deleteEntryLocked(entries, countEviction)
		}
	}
	if entries, ok := c.byAccountConv[accountID]; ok {
		if entry, exists := entries[conversationID]; exists {
			c.deleteEntryLocked(entry, countEviction)
		}
	}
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
	return c.acquireLease("", owner, partition, "", prefixHash, allowedAccounts)
}

// AcquireLeaseForKey 按账号隔离的前缀键获取租约；同一前缀键在多个账号下
// 互不覆盖、互不串号。
func (c *PrefixCache) AcquireLeaseForKey(owner, partition, accountID, prefixHash string) *Lease {
	if accountID == "" {
		return nil
	}
	return c.acquireLease(accountID, owner, partition, "", prefixHash, nil)
}

// AcquireLeaseForAccount 按账号隔离的前缀键和会话 ID 获取租约。
func (c *PrefixCache) AcquireLeaseForAccount(owner, partition, accountID, convID, prefixHash string) *Lease {
	if accountID == "" || convID == "" {
		return nil
	}
	return c.acquireLease(accountID, owner, partition, convID, prefixHash, nil)
}

func (c *PrefixCache) acquireLease(accountID, owner, partition, convID, prefixHash string, allowedAccounts map[string]bool) *Lease {
	c.mu.Lock()
	defer c.mu.Unlock()
	if owner == "" || prefixHash == "" {
		c.misses++
		return nil
	}
	now := c.now()
	c.purgeExpiredLocked(now)
	var e *cursorEntry
	if accountID != "" {
		if entries := c.byAccountConv[accountID]; entries != nil {
			if convID != "" {
				e = entries[convID]
				if e != nil {
					expectedScoped := c.scopedKey(accountID, owner, partition, convID+"\x00"+prefixHash)
					expectedLegacy := c.hmacKey(owner, partition, prefixHash)
					if e.owner != owner || e.partition != partition || (e.key != expectedScoped && e.key != expectedLegacy) {
						e = nil
					}
				}
			} else {
				expectedLegacy := c.hmacKey(owner, partition, prefixHash)
				for _, candidate := range entries {
					if candidate == nil || candidate.accountID != accountID || !candidate.alive || c.isExpiredLocked(candidate, now) {
						continue
					}
					if candidate.owner != owner || candidate.partition != partition {
						continue
					}
					expectedScoped := c.scopedKey(accountID, owner, partition, candidate.convID+"\x00"+prefixHash)
					if candidate.key == expectedLegacy || candidate.key == expectedScoped {
						e = candidate
						break
					}
				}
			}
		}
		if e == nil {
			c.notFoundMisses++
			c.misses++
			return nil
		}
	} else {
		key := c.hmacKey(owner, partition, prefixHash)
		var ok bool
		e, ok = c.byKey[key]
		if !ok {
			c.notFoundMisses++
			c.misses++
			return nil
		}
	}
	if e.leased {
		c.busyMisses++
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
	if c.cleanupPending[cleanupKey(e.accountID, e.convID)].ConversationID != "" || c.isCleanupBlockedLocked(cleanupKey(e.accountID, e.convID), now) {
		c.misses++
		return nil
	}
	e.leased = true
	e.generation++
	c.hits++
	return &Lease{
		AccountID:  e.accountID,
		scoped:     accountID != "",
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
	return l.CommitWithSize(nextPrefixHash, nextConvID, nextContBytes, savedWireBytes, 0)
}
func (l *Lease) CommitWithSize(nextPrefixHash, nextConvID string, nextContBytes []byte, savedWireBytes int64, promptBytes int) bool {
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
	if c.cleanupPending[cleanupKey(e.accountID, e.convID)].ConversationID != "" || c.isCleanupBlockedLocked(cleanupKey(e.accountID, e.convID), now) {
		return false
	}
	nextTurns := e.turns + 1
	e.grace = promptBytes >= CompactThreshold
	limit := c.turnLimit(e.grace)
	if now.Sub(e.createdAt) > c.maxAge || nextTurns >= limit {
		if nextTurns >= limit {
			c.turnRotations++
		} else {
			c.ageRotations++
		}
		c.deleteEntryLocked(e, true)
		if savedWireBytes > 0 {
			c.savedWireBytes += savedWireBytes
		}
		return false
	}
	nextKey := c.hmacKey(l.owner, l.partition, nextPrefixHash)
	if l.scoped {
		nextKey = c.scopedKey(e.accountID, l.owner, l.partition, e.convID+"\x00"+nextPrefixHash)
	}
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

	if c.isCleanupBlockedLocked(cleanupKey(accountID, convID), now) || c.cleanupPending[cleanupKey(accountID, convID)].ConversationID != "" {
		return false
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
	if c.byAccountConv[accountID] == nil {
		c.byAccountConv[accountID] = make(map[string]*cursorEntry)
	}
	c.byAccountConv[accountID][convID] = e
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
	c.byAccountConv = make(map[string]map[string]*cursorEntry)
	c.ownerCounts = make(map[string]int)
	for key := range c.convEpochs {
		c.convEpochs[key]++
	}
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
		BusyMisses:     c.busyMisses,
		NotFoundMisses: c.notFoundMisses,
		TurnRotations:  c.turnRotations,
		AgeRotations:   c.ageRotations,
		Hits:           c.hits,
		Misses:         c.misses,
		Seeds:          c.seeds,
		Fallbacks:      c.fallbacks,
		Bypasses:       c.bypasses,
		Evictions:      c.evictions,
		SavedWireBytes: c.savedWireBytes,
	}
}
