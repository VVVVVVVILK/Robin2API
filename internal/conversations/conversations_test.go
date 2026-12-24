package conversations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/geminihistory"
)

const idemKeyA = "idem-key-0000000000000000000a"

var (
	directAlignedUTC = time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	directJST        = time.FixedZone("JST", 9*3600)
	directAdmin      = Principal{AdminID: "admin_demo_session"}
	directOther      = Principal{AdminID: "admin_other_session"}
)

// ---------------------------------------------------------------------------
// 测试基础设施：可控时钟、手写 Protector、可保存仓库、脚本化网关
// ---------------------------------------------------------------------------

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(t time.Time) *testClock { return &testClock{now: t.UTC()} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type testProtector struct {
	mu          sync.Mutex
	protections map[string]Protection
	permits     map[string]Permit
	generations map[string]uint64
	onInspect   func(accountID, conversationID string)
	acquireHook func(permit Permit) bool
	inspectErr  func(accountID, conversationID string) error
	acquireErr  func(permit Permit) error
	confirmErr  func(permit Permit) error
	releaseErr  func(permit Permit, keep bool) error
	calls       struct {
		inspect, acquire, confirm, release int
	}
	acquired       []Permit
	released       []testRelease
	confirmed      []Permit
	keepProtected  []bool
	acquireBacked  bool
	confirmWithGap bool
}

type testRelease struct {
	permit Permit
	keep   bool
}

func newTestProtector() *testProtector {
	return &testProtector{
		protections: make(map[string]Protection),
		permits:     make(map[string]Permit),
		generations: make(map[string]uint64),
	}
}

func (p *testProtector) set(accountID, conversationID string, protection Protection) {
	p.mu.Lock()
	p.protections[recordKey(accountID, conversationID)] = protection
	p.mu.Unlock()
}

func (p *testProtector) setInspectHook(fn func(accountID, conversationID string)) {
	p.mu.Lock()
	p.onInspect = fn
	p.mu.Unlock()
}

func (p *testProtector) setAcquireHook(fn func(permit Permit) bool) {
	p.mu.Lock()
	p.acquireHook = fn
	p.mu.Unlock()
}

func (p *testProtector) snapshot() (inspect, acquire, confirm, release int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls.inspect, p.calls.acquire, p.calls.confirm, p.calls.release
}

func (p *testProtector) heldPermits() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.permits)
}

func (p *testProtector) isPending(accountID, conversationID string) bool {
	prot, _ := p.Inspect(context.Background(), accountID, conversationID)
	return prot.CleanupPending
}

func (p *testProtector) Inspect(ctx context.Context, accountID, conversationID string) (Protection, error) {
	if err := ctx.Err(); err != nil {
		return Protection{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls.inspect++
	hook := p.onInspect
	errFn := p.inspectErr
	key := recordKey(accountID, conversationID)
	protection := p.protections[key]
	if _, held := p.permits[key]; held {
		protection.CleanupPending = true
	}
	protection.Generation = p.generations[key]
	p.mu.Unlock()
	if hook != nil {
		hook(accountID, conversationID)
	}
	if errFn != nil {
		if err := errFn(accountID, conversationID); err != nil {
			return Protection{}, err
		}
	}
	p.mu.Lock()
	return protection, nil
}

func (p *testProtector) Acquire(ctx context.Context, permit Permit) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	p.mu.Lock()
	p.calls.acquire++
	hook := p.acquireHook
	errFn := p.acquireErr
	p.mu.Unlock()
	if hook != nil {
		if !hook(permit) {
			return false, nil
		}
	}
	if errFn != nil {
		if err := errFn(permit); err != nil {
			return false, err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := recordKey(permit.AccountID, permit.ConversationID)
	if _, held := p.permits[key]; held {
		return false, nil
	}
	protection := p.protections[key]
	if protection.Protected() {
		return false, nil
	}
	if permit.ListingVersion == "" {
		return false, errors.New("listing version is required")
	}
	if permit.Generation == 0 {
		permit.Generation = p.generations[key]
	}
	p.generations[key] = permit.Generation
	p.permits[key] = permit
	p.acquired = append(p.acquired, permit)
	return true, nil
}

func (p *testProtector) Confirm(ctx context.Context, permit Permit) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls.confirm++
	if errFn := p.confirmErr; errFn != nil {
		if err := errFn(permit); err != nil {
			return err
		}
	}
	if !p.confirmWithGap {
		key := recordKey(permit.AccountID, permit.ConversationID)
		if held, ok := p.permits[key]; ok {
			if p.generations[key] != held.Generation {
				return errors.New("permission generation stale")
			}
		}
		held := p.permits[key]
		if held.AccountID == "" || held.Generation != permit.Generation {
			return errors.New("no matching cleanup permit")
		}
		delete(p.permits, key)
	}
	key := recordKey(permit.AccountID, permit.ConversationID)
	p.generations[key]++
	protection := p.protections[key]
	protection.CleanupPending = true
	protection.Generation = p.generations[key]
	p.protections[key] = protection
	p.confirmed = append(p.confirmed, permit)
	return nil
}

func (p *testProtector) Release(ctx context.Context, permit Permit, keepProtected bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls.release++
	p.released = append(p.released, testRelease{permit: permit, keep: keepProtected})
	if errFn := p.releaseErr; errFn != nil {
		if err := errFn(permit, keepProtected); err != nil {
			return err
		}
	}
	key := recordKey(permit.AccountID, permit.ConversationID)
	if held, ok := p.permits[key]; ok && held.Generation == permit.Generation {
		delete(p.permits, key)
	}
	protection := p.protections[key]
	protection.CleanupPending = keepProtected
	if keepProtected {
		protection.Generating = true
	} else {
		protection.Generating = false
	}
	p.protections[key] = protection
	return nil
}

// directRepository 是可注入失败/延迟的仓库替身，仅用于模拟持久化故障与 Windows Rename 竞争。
type directRepository struct {
	mu       sync.Mutex
	state    State
	saveGate chan struct{}
	saveHook func(State)
	saveErr  func(State) error
	loadErr  func() error
	failOnce atomic.Bool
	saves    int
	loads    int
}

func newDirectRepository(initial State) *directRepository {
	return &directRepository{state: initial}
}

func (r *directRepository) Load(ctx context.Context) (State, error) {
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.loads++
	if hook := r.loadErr; hook != nil {
		if err := hook(); err != nil {
			return State{}, err
		}
	}
	return r.state.Clone()
}

func (r *directRepository) Save(ctx context.Context, state State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	saves := r.saves
	r.saves++
	gate := r.saveGate
	hook := r.saveHook
	errFn := r.saveErr
	shouldFail := r.failOnce.CompareAndSwap(true, false)
	r.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if hook != nil {
		hook(state)
	}
	if shouldFail {
		return errors.New("synthetic transient persistence failure")
	}
	if errFn != nil {
		if err := errFn(state); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if saves < r.saves {
		// 模拟并发保存乱序覆盖
	}
	cloned, err := state.Clone()
	if err != nil {
		return ErrPersistenceUnhealthy
	}
	r.state = cloned
	return nil
}

func (r *directRepository) snapshot() State {
	r.mu.Lock()
	defer r.mu.Unlock()
	cloned, _ := r.state.Clone()
	return cloned
}

type gwyDeleteCall struct {
	req DeleteRequest
}

type gwyRecheckCall struct {
	req RecheckRequest
}

type scriptedGateway struct {
	mu       sync.Mutex
	deletes  map[string][]gwyResponse
	rechecks map[string][]gwyResponse
	calls    []gwyDeleteCall
	rcalls   []gwyRecheckCall
	onDelete func(ctx context.Context, req DeleteRequest) (DeleteResult, error, bool)
}

type gwyResponse struct {
	result DeleteResult
	err    error
}

func newScriptedGateway() *scriptedGateway {
	return &scriptedGateway{
		deletes:  make(map[string][]gwyResponse),
		rechecks: make(map[string][]gwyResponse),
	}
}

func (g *scriptedGateway) queue(accountID, subject, conversationID string, responses ...gwyResponse) {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := accountID + "|" + subject + "|" + conversationID
	g.deletes[key] = append(g.deletes[key], responses...)
}

func (g *scriptedGateway) DeleteKnown(ctx context.Context, req DeleteRequest) (DeleteResult, error) {
	g.mu.Lock()
	g.calls = append(g.calls, gwyDeleteCall{req: req})
	hook := g.onDelete
	key := req.AccountID + "|" + req.ExpectedSubject + "|" + req.ConversationID
	var response gwyResponse
	ok := false
	if queue := g.deletes[key]; len(queue) > 0 {
		response = queue[0]
		g.deletes[key] = queue[1:]
		ok = true
	}
	g.mu.Unlock()
	if hook != nil {
		if res, err, handled := hook(ctx, req); handled {
			return res, err
		}
	}
	if !ok {
		return DeleteResult{}, NewAdapterError(ErrContractViolation, "no scripted delete response", 0)
	}
	return response.result, response.err
}

func (g *scriptedGateway) Recheck(ctx context.Context, req RecheckRequest) (RecheckResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rcalls = append(g.rcalls, gwyRecheckCall{req: req})
	return RecheckResult{}, NewAdapterError(ErrUnsupported, "recheck is unsupported in this adapter", 0)
}

func (g *scriptedGateway) deleteReqCalls() []DeleteRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]DeleteRequest, len(g.calls))
	for i, call := range g.calls {
		out[i] = call.req
	}
	return out
}

func (g *scriptedGateway) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.calls)
}

func (g *scriptedGateway) resetCalls() {
	g.mu.Lock()
	g.calls = nil
	g.mu.Unlock()
}

func confirmedResult(req DeleteRequest) DeleteResult {
	return DeleteResult{
		AccountID:       req.AccountID,
		ExpectedSubject: req.ExpectedSubject,
		ConversationID:  req.ConversationID,
		Status:          DeleteConfirmed,
		Receipt:         "synthetic-rcpt",
		ObservedAt:      directAlignedUTC,
	}
}

func absentResult(req DeleteRequest) DeleteResult {
	return DeleteResult{
		AccountID:       req.AccountID,
		ExpectedSubject: req.ExpectedSubject,
		ConversationID:  req.ConversationID,
		Status:          DeleteAlreadyAbsent,
		Receipt:         "synthetic-rcpt-absent",
		ObservedAt:      directAlignedUTC,
	}
}

func acceptedResult(req DeleteRequest) DeleteResult {
	return DeleteResult{
		AccountID:       req.AccountID,
		ExpectedSubject: req.ExpectedSubject,
		ConversationID:  req.ConversationID,
		Status:          DeleteAccepted,
		Receipt:         "synthetic-receipt-" + req.ConversationID,
		ObservedAt:      directAlignedUTC,
	}
}

func unknownResult(req DeleteRequest) DeleteResult {
	return DeleteResult{
		AccountID:       req.AccountID,
		ExpectedSubject: req.ExpectedSubject,
		ConversationID:  req.ConversationID,
		Status:          DeleteUnknown,
		ObservedAt:      directAlignedUTC,
	}
}

func requireAPIError(t *testing.T, err error, status int, code string) *APIError {
	t.Helper()
	if err == nil {
		t.Fatalf("期望 APIError %d/%s，实际得到 nil", status, code)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("期望 APIError %d/%s，实际得到 %T: %v", status, code, err, err)
	}
	if apiErr.Status != status || apiErr.Code != code {
		t.Fatalf("错误不匹配: 实际=%d/%s，期望=%d/%s（message=%q）",
			apiErr.Status, apiErr.Code, status, code, apiErr.Message)
	}
	return apiErr
}

func waitForJob(t *testing.T, svc *Service, p Principal, id string, predicate func(Job) bool, timeout time.Duration) Job {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last Job
	var lastErr error
	for time.Now().Before(deadline) {
		job, err := svc.Job(context.Background(), p, id)
		if err == nil {
			last = job
			lastErr = nil
			if predicate(job) {
				return job
			}
		} else {
			lastErr = err
		}
		time.Sleep(3 * time.Millisecond)
	}
	t.Fatalf("等待任务 %s 超时: state=%s items=%+v lastErr=%v", id, last.State, last.Items, lastErr)
	return Job{}
}

func waitUntilTerminal(t *testing.T, svc *Service, p Principal, id string, timeout time.Duration) Job {
	t.Helper()
	return waitForJob(t, svc, p, id, func(job Job) bool { return job.State.Terminal() }, timeout)
}

func waitJobResolved(t *testing.T, svc *Service, p Principal, id string, timeout time.Duration) Job {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last Job
	var lastErr error
	for time.Now().Before(deadline) {
		job, err := svc.Job(context.Background(), p, id)
		if err == nil {
			last = job
			lastErr = nil
			allResolved := len(job.Items) > 0
			for _, item := range job.Items {
				if item.Result == "" {
					allResolved = false
					break
				}
			}
			if allResolved {
				return job
			}
		} else {
			lastErr = err
		}
		time.Sleep(3 * time.Millisecond)
	}
	t.Fatalf("等待任务 %s 全部项完成超时: state=%s items=%+v lastErr=%v", id, last.State, last.Items, lastErr)
	return Job{}
}

func waitNoDispatch(t *testing.T, gateway *scriptedGateway, expected int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if gateway.count() >= expected {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("等待派发数达到 %d 超时，当前 %d", expected, gateway.count())
}

func baseConfig() Config {
	cfg := Config{
		Enabled:         true,
		SettingsVersion: "settings-v1",
		QueueSize:       16,
		MaxWorkers:      2,
		RequestTimeout:  2 * time.Second,
		RecheckTimeout:  time.Second,
		RetryBaseDelay:  time.Nanosecond,
		RetryMaxDelay:   2 * time.Millisecond,
		AuditRetention:  30 * 24 * time.Hour,
	}
	return cfg
}

type testEnv struct {
	t         *testing.T
	svc       *Service
	repo      Repository
	protector *testProtector
	gateway   *scriptedGateway
	clock     *testClock
	cfg       Config
}

func newEnvAt(t *testing.T, now time.Time, repo Repository, protector *testProtector, gateway *scriptedGateway, cfg Config) *testEnv {
	t.Helper()
	clock := newTestClock(now)
	svc := NewService(repo, protector, gateway, cfg, clock)
	return &testEnv{t: t, svc: svc, repo: repo, protector: protector, gateway: gateway, clock: clock, cfg: cfg}
}

func (env *testEnv) ensureHandlers() {
	_ = NewHandler(env.svc)
}

func seedAccounts(t *testing.T, svc *Service, clock *testClock, pairs ...[2]string) {
	t.Helper()
	for _, pair := range pairs {
		if err := svc.SetAccount(context.Background(), Account{
			AccountID:        pair[0],
			Subject:          pair[1],
			IdentityVerified: true,
			TrackingSince:    clock.Now().Add(-24 * time.Hour),
		}); err != nil {
			t.Fatalf("SetAccount %s: %v", pair[0], err)
		}
	}
}

func track(t *testing.T, svc *Service, accountID, subject, conversationID string, at time.Time) {
	t.Helper()
	if err := svc.TrackGatewayCreated(context.Background(), accountID, subject, conversationID, at); err != nil {
		t.Fatalf("TrackGatewayCreated %s/%s: %v", accountID, conversationID, err)
	}
}

func gatewayRange() *PreviewRequest {
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, directJST)
	to := time.Date(2026, 12, 31, 0, 0, 0, 0, directJST)
	return &PreviewRequest{
		Mode:       ModeGateway,
		AccountIDs: []string{"acc_demo_a", "acc_demo_b"},
		From:       &from,
		To:         &to,
	}
}

func previewRequestFromFixture(fx contractFixture) (PreviewRequest, error) {
	from, err := time.Parse(time.RFC3339, fx.Preview.From)
	if err != nil {
		return PreviewRequest{}, err
	}
	to, err := time.Parse(time.RFC3339, fx.Preview.To)
	if err != nil {
		return PreviewRequest{}, err
	}
	return PreviewRequest{
		Mode:       fx.Preview.Mode,
		AccountIDs: append([]string(nil), fx.Preview.AccountIDs...),
		From:       &from,
		To:         &to,
	}, nil
}

func previewCandidateKeys(p Preview) map[string]PreviewCandidate {
	out := make(map[string]PreviewCandidate, len(p.Candidates))
	for _, c := range p.Candidates {
		out[c.AccountID+"/"+c.ConversationID] = c
	}
	return out
}

func previewItemKeys(items []PreviewItem) map[string]PreviewItem {
	out := make(map[string]PreviewItem, len(items))
	for _, item := range items {
		out[item.AccountID+"/"+item.ConversationID] = item
	}
	return out
}

func confirmFor(p Preview) Confirm {
	return Confirm{
		Mode:           p.Mode,
		CandidateCount: len(p.Candidates),
		AccountIDs:     append([]string(nil), p.Filters.AccountIDs...),
		Acknowledge:    DeleteAcknowledge,
	}
}

func jobItemsKeyed(job Job) map[string]JobItem {
	out := make(map[string]JobItem, len(job.Items))
	for _, item := range job.Items {
		out[item.AccountID+"/"+item.ConversationID] = item
	}
	return out
}

// ---------------------------------------------------------------------------
// fixture 定义与读取
// ---------------------------------------------------------------------------

type fixtureProtection struct {
	Generating     bool `json:"generating"`
	Leased         bool `json:"leased"`
	UsableCursor   bool `json:"usable_cursor"`
	Committing     bool `json:"committing"`
	CleanupPending bool `json:"cleanup_pending"`
}

type fixtureItem struct {
	AccountID      string            `json:"account_id"`
	ConversationID string            `json:"conversation_id"`
	Origin         string            `json:"origin"`
	Evidence       string            `json:"evidence"`
	LastActivityAt *string           `json:"last_activity_at"`
	Protection     fixtureProtection `json:"protection"`
	ExpectedClass  string            `json:"expected_class"`
}

type contractFixture struct {
	Synthetic     bool   `json:"synthetic"`
	Name          string `json:"name"`
	TrackingSince string `json:"tracking_since"`
	Accounts      []struct {
		AccountID string `json:"account_id"`
		Subject   string `json:"subject"`
	} `json:"accounts"`
	Preview struct {
		PreviewID    string   `json:"preview_id"`
		Mode         string   `json:"mode"`
		AccountIDs   []string `json:"account_ids"`
		From         string   `json:"from"`
		To           string   `json:"to"`
		Timezone     string   `json:"timezone"`
		Complete     bool     `json:"complete"`
		DeleteCalls  int      `json:"delete_calls"`
		ListingValue string   `json:"listing_version"`
	} `json:"preview"`
	Items          []fixtureItem  `json:"items"`
	ExpectedCounts map[string]int `json:"expected_counts"`
	PostPreview    struct {
		AccountID          string `json:"account_id"`
		ConversationID     string `json:"conversation_id"`
		Origin             string `json:"origin"`
		Evidence           string `json:"evidence"`
		LastActivityAt     string `json:"last_activity_at"`
		ExpectedInOldBatch bool   `json:"expected_in_old_batch"`
	} `json:"post_preview_item"`
	AllMode struct {
		Enabled      bool     `json:"enabled"`
		ReasonCode   string   `json:"reason_code"`
		ServerStatus int      `json:"server_status"`
		UIDisabled   bool     `json:"ui_disabled"`
		OfficialURLs []string `json:"official_urls"`
	} `json:"all_mode"`
}

func loadContractFixture(t *testing.T) contractFixture {
	t.Helper()
	path := filepath.Join("..", "..", "docs", "contracts", "fixtures", "conversations-mixed-active-cache.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 fixture 失败 %s: %v", path, err)
	}
	var fx contractFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatalf("解析 fixture 失败: %v", err)
	}
	if !fx.Synthetic {
		t.Fatal("fixture 必须标记 synthetic=true")
	}
	return fx
}

// seedFixtureEnvironment 读取 fixture 并逐项按 expected_class 驱动 TrackGatewayCreated/Observe。
func seedFixtureEnvironment(t *testing.T) (*testEnv, PreviewRequest, contractFixture) {
	t.Helper()
	fx := loadContractFixture(t)
	req, err := previewRequestFromFixture(fx)
	if err != nil {
		t.Fatalf("解析 fixture 时间失败: %v", err)
	}
	now := directAlignedUTC
	env := newEnvAt(t, now, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
	for _, account := range fx.Accounts {
		seedAccounts(t, env.svc, env.clock, [2]string{account.AccountID, account.Subject})
	}
	subjects := map[string]string{}
	for _, account := range fx.Accounts {
		subjects[account.AccountID] = account.Subject
	}
	for _, item := range fx.Items {
		subject := subjects[item.AccountID]
		var at time.Time
		var haveAt bool
		if item.LastActivityAt != nil {
			parsed, err := time.Parse(time.RFC3339, *item.LastActivityAt)
			if err != nil {
				t.Fatalf("fixture 时间解析失败 %s: %v", *item.LastActivityAt, err)
			}
			at = parsed
			haveAt = true
		}
		switch {
		case item.Origin == "gateway" && item.Evidence == "gateway_created":
			if !haveAt {
				// 网关创建但缺少活动时间的记录：按 Observe 持久化 NULL，避免 Track 写入观察时间。
				obs := Observation{
					AccountID:       item.AccountID,
					ExpectedSubject: subject,
					ConversationID:  item.ConversationID,
					Origin:          OriginGateway,
					Evidence:        EvidenceGatewayCreated,
					ObservedAt:      now,
					LastActivityAt:  nil,
				}
				if err := env.svc.Observe(context.Background(), obs); err != nil {
					t.Fatalf("Observe %s/%s: %v", item.AccountID, item.ConversationID, err)
				}
			} else {
				track(t, env.svc, item.AccountID, subject, item.ConversationID, at)
			}
		case item.Origin == "gateway":
			t.Fatalf("fixture 网关项缺少 gateway_created 证据: %s", item.ConversationID)
		default:
			obs := Observation{
				AccountID:       item.AccountID,
				ExpectedSubject: subject,
				ConversationID:  item.ConversationID,
				Origin:          Origin(item.Origin),
				ObservedAt:      now,
				LastActivityAt:  timePointerOrNil(at, haveAt),
			}
			if err := env.svc.Observe(context.Background(), obs); err != nil {
				t.Fatalf("Observe %s/%s: %v", item.AccountID, item.ConversationID, err)
			}
		}
		env.protector.set(item.AccountID, item.ConversationID, Protection{
			Generating:     item.Protection.Generating,
			Leased:         item.Protection.Leased,
			UsableCursor:   item.Protection.UsableCursor,
			Committing:     item.Protection.Committing,
			CleanupPending: item.Protection.CleanupPending,
		})
	}
	return env, req, fx
}

func timePointerOrNil(at time.Time, have bool) *time.Time {
	if !have {
		return nil
	}
	copied := at.UTC()
	return &copied
}

// ---------------------------------------------------------------------------
// 1) fixture 驱动的归属台账、左闭右开过滤、跨账号同 ID、预览冻结
// ---------------------------------------------------------------------------

func TestFixtureTrackingOriginEvidenceAndPreview(t *testing.T) {
	env, req, fx := seedFixtureEnvironment(t)
	ctx := context.Background()
	state, err := env.repo.Load(ctx)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, item := range fx.Items {
		record, ok := state.Records[recordKey(item.AccountID, item.ConversationID)]
		if !ok {
			t.Fatalf("fixture 项未入台账: %s/%s", item.AccountID, item.ConversationID)
		}
		if record.ExpectedSubject == "" {
			t.Fatalf("台账缺少 ExpectedSubject: %s/%s", item.AccountID, item.ConversationID)
		}
		if record.Origin != Origin(item.Origin) {
			t.Errorf("%s/%s origin=%s want %s", item.AccountID, item.ConversationID, record.Origin, item.Origin)
		}
		if item.Origin == "gateway" && record.Evidence != EvidenceGatewayCreated {
			t.Errorf("%s/%s 缺少 gateway_created 证据: %s", item.AccountID, item.ConversationID, record.Evidence)
		}
		if item.Origin != "gateway" && record.Evidence != EvidenceNone {
			t.Errorf("%s/%s 非网关证据应为 none，实际 %s", item.AccountID, item.ConversationID, record.Evidence)
		}
		if item.LastActivityAt == nil && record.LastActivityAt != nil {
			t.Errorf("%s/%s 的 time_unknown 记录不应有活动时间", item.AccountID, item.ConversationID)
		}
		if item.ExpectedClass == "time_unknown" && record.ExpectedSubject == "" {
			t.Errorf("time_unknown 记录缺少 subject")
		}
	}
	if len(state.Accounts) != 2 {
		t.Fatalf("fixture 账号数=%d，期望 2", len(state.Accounts))
	}
	preview, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if preview.Mode != ModeGateway || !preview.Complete {
		t.Fatalf("预览 mode/complete 不符合期望: %+v", preview)
	}
	if preview.PreviewID == "" || !strings.HasPrefix(preview.PreviewID, "prev_") {
		t.Errorf("preview_id 未冻结/不合格式: %q", preview.PreviewID)
	}
	if preview.PrincipalID != directAdmin.AdminID {
		t.Errorf("principal_id=%s want %s", preview.PrincipalID, directAdmin.AdminID)
	}
	if !strings.HasPrefix(preview.FiltersHash, "sha256:") || !strings.HasPrefix(preview.ListingVersion, "sha256:") {
		t.Errorf("哈希字段格式错误: filters=%q listing=%q", preview.FiltersHash, preview.ListingVersion)
	}
	if !preview.ExpiresAt.Equal(preview.CreatedAt.Add(PreviewTTL)) {
		t.Errorf("expiry=%v，期望 %v", preview.ExpiresAt, preview.CreatedAt.Add(PreviewTTL))
	}
	if preview.DeleteCalls != 0 || preview.Counts["delete_calls"] != 0 || env.gateway.count() != 0 {
		t.Errorf("Preview 不应调用删除: delete_calls=%d counts=%d upstream=%d",
			preview.DeleteCalls, preview.Counts["delete_calls"], env.gateway.count())
	}
	if preview.Counts["candidates"] != fx.ExpectedCounts["candidates"] ||
		preview.Counts["protected"] != fx.ExpectedCounts["protected"] ||
		preview.Counts["excluded_origin"] != fx.ExpectedCounts["excluded_origin"] ||
		preview.Counts["excluded_time_unknown"] != fx.ExpectedCounts["excluded_time_unknown"] {
		t.Errorf("预览计数=%v，期望=%v", preview.Counts, fx.ExpectedCounts)
	}
	candidates := previewCandidateKeys(preview)
	wantCandidate := map[string]string{
		"acc_demo_a/conv_gateway_idle": "sub_demo_a",
		"acc_demo_a/conv_same":         "sub_demo_a",
		"acc_demo_b/conv_same":         "sub_demo_b",
	}
	if len(candidates) != len(wantCandidate) {
		t.Fatalf("候选数=%d，期望=%d: %+v", len(candidates), len(wantCandidate), preview.Candidates)
	}
	for key, subject := range wantCandidate {
		candidate, ok := candidates[key]
		if !ok {
			t.Errorf("缺少候选 %s", key)
			continue
		}
		if candidate.ExpectedSubject != subject || candidate.Origin != OriginGateway || candidate.Evidence != EvidenceGatewayCreated {
			t.Errorf("候选证据错误 %s: %+v", key, candidate)
		}
	}
	if _, ok := candidates["acc_demo_b/conv_same"]; !ok {
		t.Error("跨账号同 ID 的 acc_demo_b/conv_same 被错误去重")
	}
	protected := previewItemKeys(preview.Protected)
	for _, key := range []string{
		"acc_demo_a/conv_gateway_leased",
		"acc_demo_a/conv_gateway_cursor",
		"acc_demo_a/conv_gateway_committing",
		"acc_demo_a/conv_gateway_generating",
	} {
		item, ok := protected[key]
		if !ok {
			t.Errorf("保护项缺失 %s", key)
			continue
		}
		if item.Protection == nil || !item.Protection.Protected() {
			t.Errorf("保护项缺少保护元数据 %s: %+v", key, item)
		}
		if item.Reason != "active_or_cached" {
			t.Errorf("保护项原因=%q want active_or_cached", item.Reason)
		}
	}
	excluded := previewItemKeys(preview.Excluded)
	for _, key := range []string{"acc_demo_a/conv_manual", "acc_demo_a/conv_unknown"} {
		item, ok := excluded[key]
		if !ok || item.Reason != "origin_not_gateway" {
			t.Errorf("排除项 %s 原因错误: %+v", key, item)
		}
	}
	unknownTime, ok := excluded["acc_demo_b/conv_unknown_time"]
	if !ok || unknownTime.Reason != "time_unknown" {
		t.Errorf("time_unknown 排除项错误: %+v", unknownTime)
	}
}

func TestPreviewTimeRangeLeftClosedRightOpen(t *testing.T) {
	fx := loadContractFixture(t)
	baseReq, err := previewRequestFromFixture(fx)
	if err != nil {
		t.Fatalf("解析 fixture 时间失败: %v", err)
	}
	env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
	seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"})
	from := baseReq.From.UTC()
	to := baseReq.To.UTC()
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_at_from", from)
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_just_after_from", from.Add(time.Nanosecond))
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_just_before_to", to.Add(-time.Nanosecond))
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_at_to", to)
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_before_from", from.Add(-time.Hour))
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_after_to", to.Add(time.Hour))
	obsErr := env.svc.Observe(context.Background(), Observation{
		AccountID:       "acc_demo_a",
		ExpectedSubject: "sub_demo_a",
		ConversationID:  "conv_no_time",
		Origin:          OriginGateway,
		Evidence:        EvidenceGatewayCreated,
		ObservedAt:      directAlignedUTC,
	})
	if obsErr != nil {
		t.Fatalf("Observe: %v", obsErr)
	}
	preview, err := env.svc.Preview(context.Background(), directAdmin, baseReq)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	candidates := previewCandidateKeys(preview)
	for _, key := range []string{"acc_demo_a/conv_at_from", "acc_demo_a/conv_just_after_from", "acc_demo_a/conv_just_before_to"} {
		if _, ok := candidates[key]; !ok {
			t.Errorf("左闭右开区间内候选缺失: %s", key)
		}
	}
	for _, key := range []string{"acc_demo_a/conv_at_to", "acc_demo_a/conv_before_from", "acc_demo_a/conv_after_to"} {
		if _, ok := candidates[key]; ok {
			t.Errorf("区间外记录不应进入候选: %s", key)
		}
	}
	if item, ok := previewItemKeys(preview.Excluded)["acc_demo_a/conv_no_time"]; !ok || item.Reason != "time_unknown" {
		t.Errorf("无时间记录必须归入 time_unknown: %+v", item)
	}
	if preview.Counts["excluded_time_unknown"] != 1 {
		t.Errorf("excluded_time_unknown=%d want 1", preview.Counts["excluded_time_unknown"])
	}
	all, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}})
	if err != nil {
		t.Fatalf("无时间范围 Preview: %v", err)
	}
	if _, ok := previewCandidateKeys(all)["acc_demo_a/conv_no_time"]; !ok {
		t.Error("忽略时间范围时候选应包含无时间记录之外的 gateway 记录")
	}
	if len(all.Candidates) != 7 {
		t.Errorf("无时间范围候选数=%d want 7", len(all.Candidates))
	}
	onlyBefore, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{
		Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}, To: &from,
	})
	if err == nil {
		_ = onlyBefore
		t.Fatal("只给 to 不给 from 必须返回 400")
	}
	requireAPIError(t, err, http.StatusBadRequest, "ROBIN_PARAM_INVALID")
}

func TestPostPreviewNewConversationNotInOldListing(t *testing.T) {
	env, req, fx := seedFixtureEnvironment(t)
	ctx := context.Background()
	preview, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	originalKeys := previewCandidateKeys(preview)
	originalVersion := preview.ListingVersion
	postAt, err := time.Parse(time.RFC3339, fx.PostPreview.LastActivityAt)
	if err != nil {
		t.Fatalf("解析 post_preview 时间: %v", err)
	}
	subject := "sub_demo_a"
	if fx.PostPreview.AccountID == "acc_demo_b" {
		subject = "sub_demo_b"
	}
	track(t, env.svc, fx.PostPreview.AccountID, subject, fx.PostPreview.ConversationID, postAt)
	if _, ok := originalKeys[fx.PostPreview.AccountID+"/"+fx.PostPreview.ConversationID]; ok {
		t.Fatal("预览后新对话不应进入旧预览清单")
	}
	if fx.PostPreview.ExpectedInOldBatch {
		t.Fatal("fixture 期望与契约矛盾")
	}
	if _, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA); err == nil {
		t.Fatal("追踪清单变化后旧预览不应可创建任务")
	} else {
		requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_PREVIEW_CONFLICT")
	}
	refreshed, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("刷新 Preview: %v", err)
	}
	if refreshed.ListingVersion == originalVersion {
		t.Error("新对话加入后台账清单版本必须变化")
	}
	if _, ok := previewCandidateKeys(refreshed)[fx.PostPreview.AccountID+"/"+fx.PostPreview.ConversationID]; !ok {
		t.Error("新预览应包含新对话")
	}
	if env.gateway.count() != 0 {
		t.Errorf("预览阶段删除调用数=%d want 0", env.gateway.count())
	}
}

func TestCrossAccountSameConversationIDNotDeduplicated(t *testing.T) {
	env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
	seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"}, [2]string{"acc_demo_b", "sub_demo_b"})
	at := directAlignedUTC.Add(-time.Hour)
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_same", at)
	track(t, env.svc, "acc_demo_b", "sub_demo_b", "conv_same", at.Add(time.Minute))
	first, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a", "acc_demo_b"}})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if len(first.Candidates) != 2 {
		t.Fatalf("跨账号同 ID 候选数=%d want 2", len(first.Candidates))
	}
	for _, candidate := range first.Candidates {
		if candidate.AccountID == "acc_demo_a" && candidate.ExpectedSubject != "sub_demo_a" {
			t.Errorf("acc_demo_a 候选串号: %+v", candidate)
		}
		if candidate.AccountID == "acc_demo_b" && candidate.ExpectedSubject != "sub_demo_b" {
			t.Errorf("acc_demo_b 候选串号: %+v", candidate)
		}
	}
	for _, candidate := range first.Candidates {
		dreq := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
		env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID, gwyResponse{result: confirmedResult(dreq)})
	}
	job, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
		PreviewID: first.PreviewID, Confirm: confirmFor(first),
	}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	job = waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 3*time.Second)
	if len(job.Items) != 2 {
		t.Fatalf("任务项=%d want 2", len(job.Items))
	}
	items := jobItemsKeyed(job)
	for key, subject := range map[string]string{"acc_demo_a/conv_same": "sub_demo_a", "acc_demo_b/conv_same": "sub_demo_b"} {
		if items[key].ExpectedSubject != subject {
			t.Errorf("任务项 %s subject=%q want %q", key, items[key].ExpectedSubject, subject)
		}
	}
}

func TestAccountIdentityChangeStopsAccountAndInvalidatesPreview(t *testing.T) {
	env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
	seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"})
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_idle", directAlignedUTC.Add(-time.Hour))
	preview, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	err = env.svc.SetAccount(context.Background(), Account{
		AccountID: "acc_demo_a", Subject: "sub_revealed", IdentityVerified: true, TrackingSince: directAlignedUTC,
	})
	if err == nil {
		t.Fatal("同一账号绑定不同 subject 必须失败")
	}
	// 实现细节：SetAccount 身份变化返回内部错误 errIdentityChanged（未映射为 APIError），
	// 但副作用（TrackingComplete=false、记录失效）必须生效；此处先断言副作用再保留错误文本检查。
	if !strings.Contains(err.Error(), "identity_mismatch") {
		t.Errorf("身份变化错误文本=%q，期望包含 identity_mismatch", err.Error())
	}
	if _, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA); err == nil {
		t.Fatal("身份变化后旧预览必须失效")
	} else {
		// 身份变化必须先造成台账不完整，因此 CreateJob 拒绝为预览冲突/不完整台账，而非可执行。
		apiErr := asAPIError(err)
		if apiErr == nil || apiErr.Status != http.StatusConflict {
			t.Fatalf("身份变化后 CreateJob 应返回 409: %v", err)
		}
		if apiErr.Code != "ROBIN_CONVERSATION_PREVIEW_CONFLICT" && apiErr.Code != "ROBIN_CONVERSATION_INCOMPLETE_LEDGER" &&
			apiErr.Code != "ROBIN_CONVERSATION_JOB_STATE_CONFLICT" {
			t.Errorf("身份变化后 CreateJob 错误码=%s", apiErr.Code)
		}
	}
	state, err := env.repo.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if state.TrackingComplete {
		t.Error("身份变化后 TrackingComplete 必须置 false")
	}
	if state.TrackingHealth != "tracking_incomplete" {
		t.Errorf("身份变化后 TrackingHealth=%q want tracking_incomplete", state.TrackingHealth)
	}
	if state.Accounts["acc_demo_a"].Subject != "sub_revealed" {
		t.Errorf("身份变化后账号 subject=%q，期望记录新 subject 且标记失效", state.Accounts["acc_demo_a"].Subject)
	}
	if account := state.Accounts["acc_demo_a"]; account.TrackingComplete {
		t.Errorf("身份变化后账号追踪必须标记不完整: %+v", account)
	}
	if record := state.Records[recordKey("acc_demo_a", "conv_idle")]; record.TrackingComplete {
		t.Errorf("身份变化后旧记录必须失效: %+v", record)
	}
	retried, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}})
	if err != nil {
		// 允许实现直接拒绝不完整台账；若返回预览则必须 complete=false 且不得含候选
		apiErr := asAPIError(err)
		if apiErr == nil || apiErr.Code != "ROBIN_CONVERSATION_INCOMPLETE_LEDGER" {
			t.Fatalf("身份变化后 Preview 错误异常: %v", err)
		}
	}
	if err == nil {
		if retried.Complete {
			t.Error("台账不完整时 Preview.complete 必须 false")
		}
		if _, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
			PreviewID: retried.PreviewID, Confirm: confirmFor(retried),
		}, "idem-key-0000000000000000000b"); err == nil {
			t.Fatal("TrackingComplete=false 时必须拒绝创建任务")
		} else {
			apiErr := asAPIError(err)
			if apiErr == nil || apiErr.Status != http.StatusConflict {
				t.Fatalf("不完整台账 CreateJob 应返回 409: %v", err)
			}
		}
	}
	if env.gateway.count() != 0 {
		t.Errorf("身份变化/不完整台账不应调用删除: %d", env.gateway.count())
	}
}

func TestIdentityMismatchResultStopsAccountAndNeedsReview(t *testing.T) {
	env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
	seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"})
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_stop", directAlignedUTC.Add(-time.Hour))
	response := confirmedResult(DeleteRequest{AccountID: "acc_demo_a", ExpectedSubject: "sub_demo_a", ConversationID: "conv_stop"})
	response.ExpectedSubject = "sub_mismatch"
	env.gateway.queue("acc_demo_a", "sub_demo_a", "conv_stop", gwyResponse{result: response})
	preview, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	job, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	job = waitForJob(t, env.svc, directAdmin, job.JobID, func(job Job) bool { return job.State == JobNeedsReview }, 3*time.Second)
	if !job.ReviewRequired || job.ErrorClass != "identity_mismatch" {
		t.Errorf("身份不匹配后复核状态错误: %+v", job)
	}
	item := job.Items[0]
	if item.Result != ResultUnknown || item.ErrorClass != "identity_mismatch" {
		t.Errorf("身份不匹配项分类=%s/%s", item.Result, item.ErrorClass)
	}
	if env.gateway.count() != 1 {
		t.Errorf("身份不匹配后不应继续派发，调用数=%d", env.gateway.count())
	}
	if !env.protector.isPending("acc_demo_a", "conv_stop") {
		t.Error("未知结果必须以 keepProtected 保留保护")
	}
	if len(env.protector.confirmed) != 0 {
		t.Errorf("身份不匹配不得 Confirm: %d", len(env.protector.confirmed))
	}
	events, err := env.svc.AuditEvents(context.Background())
	if err != nil {
		t.Fatalf("AuditEvents: %v", err)
	}
	found := false
	for _, event := range events {
		if event.Action == "delete_item" {
			found = true
			if event.Result != ResultUnknown || event.ErrorClass != "identity_mismatch" {
				t.Errorf("审计项=%+v", event)
			}
		}
	}
	if !found {
		t.Error("缺少 delete_item 审计事件")
	}
}

// ---------------------------------------------------------------------------
// 3) CreateJob 冻结校验、Idempotency 与 400/403/409 覆盖
// ---------------------------------------------------------------------------

func TestCreateJobFreezeAndValidation(t *testing.T) {
	env, req, _ := seedFixtureEnvironment(t)
	ctx := context.Background()
	preview, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	peek, err := env.repo.Load(ctx)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	frozen, ok := peek.Previews[preview.PreviewID]
	if !ok {
		t.Fatal("Preview 未持久化")
	}
	if frozen.PrincipalID != directAdmin.AdminID || len(frozen.Candidates) != len(preview.Candidates) ||
		frozen.FiltersHash != preview.FiltersHash || frozen.ListingVersion != preview.ListingVersion ||
		!frozen.ExpiresAt.Equal(frozen.CreatedAt.Add(PreviewTTL)) {
		t.Errorf("冻结内容不完整: %+v", frozen)
	}
	for _, account := range frozen.Accounts {
		stored, ok := peek.Accounts[account.AccountID]
		if !ok || account.Subject != stored.Subject || !account.IdentityVerified {
			t.Errorf("冻结账号 subject/identity 错误: %+v", account)
		}
	}

	valid := CreateJobRequest{PreviewID: preview.PreviewID, Confirm: confirmFor(preview)}
	cases := []struct {
		name   string
		p      Principal
		req    CreateJobRequest
		key    string
		status int
		code   string
	}{
		{"empty preview id", directAdmin, CreateJobRequest{Confirm: confirmFor(preview)}, idemKeyA, 400, "ROBIN_PARAM_INVALID"},
		{"missing ack", directAdmin, CreateJobRequest{PreviewID: preview.PreviewID, Confirm: Confirm{
			Mode: ModeGateway, CandidateCount: len(preview.Candidates), AccountIDs: preview.Filters.AccountIDs}}, idemKeyA, 400, "ROBIN_PARAM_INVALID"},
		{"wrong ack", directAdmin, CreateJobRequest{PreviewID: preview.PreviewID, Confirm: Confirm{
			Mode: ModeGateway, CandidateCount: len(preview.Candidates), AccountIDs: preview.Filters.AccountIDs, Acknowledge: "delete"}}, idemKeyA, 400, "ROBIN_PARAM_INVALID"},
		{"missing candidate count", directAdmin, CreateJobRequest{PreviewID: preview.PreviewID, Confirm: Confirm{
			Mode: ModeGateway, AccountIDs: preview.Filters.AccountIDs, Acknowledge: DeleteAcknowledge}}, idemKeyA, 409, "ROBIN_CONVERSATION_PREVIEW_CONFLICT"},
		{"wrong candidate count", directAdmin, CreateJobRequest{PreviewID: preview.PreviewID, Confirm: Confirm{
			Mode: ModeGateway, CandidateCount: 99, AccountIDs: preview.Filters.AccountIDs, Acknowledge: DeleteAcknowledge}}, idemKeyA, 409, "ROBIN_CONVERSATION_PREVIEW_CONFLICT"},
		{"missing account ids", directAdmin, CreateJobRequest{PreviewID: preview.PreviewID, Confirm: Confirm{
			Mode: ModeGateway, CandidateCount: len(preview.Candidates), Acknowledge: DeleteAcknowledge}}, idemKeyA, 409, "ROBIN_CONVERSATION_PREVIEW_CONFLICT"},
		{"expanded account ids", directAdmin, CreateJobRequest{PreviewID: preview.PreviewID, Confirm: Confirm{
			Mode: ModeGateway, CandidateCount: len(preview.Candidates), AccountIDs: []string{"acc_demo_a"}, Acknowledge: DeleteAcknowledge}}, idemKeyA, 409, "ROBIN_CONVERSATION_PREVIEW_CONFLICT"},
		{"wrong mode", directAdmin, CreateJobRequest{PreviewID: preview.PreviewID, Confirm: Confirm{
			Mode: "other", CandidateCount: len(preview.Candidates), AccountIDs: preview.Filters.AccountIDs, Acknowledge: DeleteAcknowledge}}, idemKeyA, 400, "ROBIN_PARAM_INVALID"},
		{"short idempotency key", directAdmin, valid, "short", 400, "ROBIN_PARAM_INVALID"},
		{"non ascii key", directAdmin, valid, "idem-key-0000000000000000000中", 400, "ROBIN_PARAM_INVALID"},
		{"empty admin principal", Principal{}, valid, idemKeyA, 403, "ROBIN_CONSOLE_AUTH_REQUIRED"},
		{"other admin", directOther, valid, idemKeyA, 403, "ROBIN_SCOPE_FORBIDDEN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := env.svc.CreateJob(ctx, tc.p, tc.req, tc.key)
			requireAPIError(t, err, tc.status, tc.code)
		})
	}
	if env.gateway.count() != 0 {
		t.Fatalf("非法 CreateJob 不得进入执行器: %d", env.gateway.count())
	}
	// 使用独立 key 验证不存在的 preview 返回 404；idemKeyA 将被合法请求占用。
	_, err = env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
		PreviewID: "prev_missing", Confirm: confirmFor(preview),
	}, "idem-key-0000000000000000000c")
	requireAPIError(t, err, http.StatusNotFound, "ROBIN_CONVERSATION_PREVIEW_NOT_FOUND")
	for _, candidate := range preview.Candidates {
		dreq := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
		env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID, gwyResponse{result: confirmedResult(dreq)})
	}

	first, err := env.svc.CreateJob(ctx, directAdmin, valid, idemKeyA)
	if err != nil {
		t.Fatalf("合法 CreateJob: %v", err)
	}
	if first.PrincipalID != directAdmin.AdminID || first.PreviewID != preview.PreviewID ||
		first.ListingVersion != preview.ListingVersion || first.FiltersHash != preview.FiltersHash {
		t.Errorf("任务未绑定冻结预览: %+v", first)
	}
	again, err := env.svc.CreateJob(ctx, directAdmin, valid, idemKeyA)
	if err != nil {
		t.Fatalf("幂等重复提交: %v", err)
	}
	if again.JobID != first.JobID {
		t.Fatalf("同幂等键应返回原任务: %s != %s", again.JobID, first.JobID)
	}
	// 同 key 不同正文：使用存在的其他 preview_id 验证命中幂等映射返回 409。
	otherPreview, err := env.svc.Preview(ctx, directAdmin, PreviewRequest{
		Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}, From: req.From, To: req.To,
	})
	if err != nil {
		t.Fatalf("Preview other: %v", err)
	}
	_, err = env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
		PreviewID: otherPreview.PreviewID, Confirm: confirmFor(otherPreview),
	}, idemKeyA)
	requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_IDEMPOTENCY_CONFLICT")
	settled := waitUntilTerminal(t, env.svc, directAdmin, first.JobID, 3*time.Second)
	if settled.State != JobSucceeded {
		t.Errorf("任务终态=%s want succeeded: %+v", settled.State, settled.Items)
	}
	againAfter, err := env.svc.CreateJob(ctx, directAdmin, valid, idemKeyA)
	if err != nil || againAfter.JobID != first.JobID {
		t.Fatalf("终态后重复提交仍应返回原任务: job=%+v err=%v", againAfter, err)
	}
	for _, call := range env.gateway.deleteReqCalls() {
		if call.ListingVersion != preview.ListingVersion {
			t.Errorf("删除请求 ListingVersion 与预览不一致: %s", call.ListingVersion)
		}
	}
	if env.gateway.count() != len(preview.Candidates) {
		t.Errorf("重复提交后删除调用数=%d want %d", env.gateway.count(), len(preview.Candidates))
	}
}

func TestCreateJobIdempotencyConflictAndKeyIsolation(t *testing.T) {
	env, req, _ := seedFixtureEnvironment(t)
	ctx := context.Background()
	preview, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	valid := CreateJobRequest{PreviewID: preview.PreviewID, Confirm: confirmFor(preview)}
	job, err := env.svc.CreateJob(ctx, directAdmin, valid, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 3*time.Second)
	wrongBody := CreateJobRequest{PreviewID: "prev_other", Confirm: confirmFor(preview)}
	_, err = env.svc.CreateJob(ctx, directAdmin, wrongBody, idemKeyA)
	requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_IDEMPOTENCY_CONFLICT")

	env2, req2, _ := seedFixtureEnvironment(t)
	preview2, err := env2.svc.Preview(ctx, directAdmin, req2)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	valid2 := CreateJobRequest{PreviewID: preview2.PreviewID, Confirm: confirmFor(preview2)}
	jobOther, err := env2.svc.CreateJob(ctx, directOther, valid2, idemKeyA)
	requireAPIError(t, err, http.StatusForbidden, "ROBIN_SCOPE_FORBIDDEN")
	if jobOther.JobID != "" {
		t.Error("其他管理员尝试创建任务应失败")
	}
}

func TestCreateJobExpiryAndConflictCases(t *testing.T) {
	t.Run("expired exactly at five minutes", func(t *testing.T) {
		env, req, _ := seedFixtureEnvironment(t)
		ctx := context.Background()
		preview, err := env.svc.Preview(ctx, directAdmin, req)
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		env.clock.Advance(PreviewTTL)
		_, err = env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_PREVIEW_EXPIRED")
	})
	t.Run("just before expiry succeeds", func(t *testing.T) {
		env, req, _ := seedFixtureEnvironment(t)
		ctx := context.Background()
		preview, err := env.svc.Preview(ctx, directAdmin, req)
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		env.clock.Advance(PreviewTTL - time.Nanosecond)
		job, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		if err != nil {
			t.Fatalf("未过期应允许创建任务: %v", err)
		}
		waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 3*time.Second)
	})
	t.Run("settings version change", func(t *testing.T) {
		env, req, _ := seedFixtureEnvironment(t)
		ctx := context.Background()
		preview, err := env.svc.Preview(ctx, directAdmin, req)
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		env.svc.cfg.SettingsVersion = "settings-v2"
		_, err = env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_PREVIEW_CONFLICT")
		_ = ctx
	})
	t.Run("protection acquired between inspect and create invalidates preview", func(t *testing.T) {
		env, req, _ := seedFixtureEnvironment(t)
		ctx := context.Background()
		preview, err := env.svc.Preview(ctx, directAdmin, req)
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		env.protector.set("acc_demo_a", "conv_gateway_idle", Protection{Leased: true, UsableCursor: true})
		_, err = env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_PREVIEW_CONFLICT")
	})
	t.Run("account subject diverges from frozen", func(t *testing.T) {
		env, req, _ := seedFixtureEnvironment(t)
		ctx := context.Background()
		preview, err := env.svc.Preview(ctx, directAdmin, req)
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		state, err := env.repo.Load(ctx)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		account := state.Accounts["acc_demo_b"]
		account.Subject = "sub_replaced"
		state.Accounts["acc_demo_b"] = account
		if err := env.repo.Save(ctx, state); err != nil {
			t.Fatalf("Save: %v", err)
		}
		_, err = env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		if err == nil {
			t.Fatal("账号 subject 变化后必须拒绝")
		}
		apiErr := asAPIError(err)
		if apiErr == nil || apiErr.Status != http.StatusConflict {
			t.Fatalf("subject 分歧应返回 409: %v", err)
		}
	})
	t.Run("tracking incomplete at creation", func(t *testing.T) {
		env, req, _ := seedFixtureEnvironment(t)
		ctx := context.Background()
		preview, err := env.svc.Preview(ctx, directAdmin, req)
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		if err := env.svc.SetTrackingHealth(ctx, false, "tracking_incomplete"); err != nil {
			t.Fatalf("SetTrackingHealth: %v", err)
		}
		_, err = env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_PREVIEW_CONFLICT")
	})
	t.Run("feature disabled blocks preview and job", func(t *testing.T) {
		env, req, _ := seedFixtureEnvironment(t)
		ctx := context.Background()
		preview, err := env.svc.Preview(ctx, directAdmin, req)
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		env.svc.cfg.Enabled = false
		_, err = env.svc.Preview(ctx, directAdmin, req)
		requireAPIError(t, err, http.StatusServiceUnavailable, "ROBIN_FEATURE_DISABLED")
		_, err = env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		requireAPIError(t, err, http.StatusServiceUnavailable, "ROBIN_FEATURE_DISABLED")
	})
}

// ---------------------------------------------------------------------------
// 4) 任务执行：状态机、分类、逐账号计数、取消与重试
// ---------------------------------------------------------------------------

// singleAccountEnv 为终态分类测试准备一个账号、一个候选的稳定环境；"permission" 变体用于身份/权限停账号用例。
func singleAccountEnv(t *testing.T, accountID, subject, conversationID string) (*testEnv, Preview) {
	t.Helper()
	env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
	seedAccounts(t, env.svc, env.clock, [2]string{accountID, subject})
	track(t, env.svc, accountID, subject, conversationID, directAlignedUTC.Add(-time.Hour))
	preview, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{accountID}})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if len(preview.Candidates) != 1 {
		t.Fatalf("单账号环境候选数=%d want 1", len(preview.Candidates))
	}
	return env, preview
}

func TestJobExecutionTerminalStates(t *testing.T) {
	cases := []struct {
		name       string
		script     func(env *testEnv, candidate PreviewCandidate)
		wantState  JobState
		wantErr    string
		wantResult string
		wantReview bool
	}{
		{
			name: "all confirmed",
			script: func(env *testEnv, candidate PreviewCandidate) {
				req := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
				env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID, gwyResponse{result: confirmedResult(req)})
			},
			wantState:  JobSucceeded,
			wantResult: ResultConfirmed,
		},
		{
			name: "already absent",
			script: func(env *testEnv, candidate PreviewCandidate) {
				req := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
				env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID, gwyResponse{result: absentResult(req)})
			},
			wantState:  JobSucceeded,
			wantResult: ResultAlreadyAbsent,
		},
		{
			name: "accepted unconfirmed requires review",
			script: func(env *testEnv, candidate PreviewCandidate) {
				req := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
				env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID, gwyResponse{result: acceptedResult(req)})
			},
			wantState:  JobNeedsReview,
			wantErr:    "accepted",
			wantResult: ResultAcceptedUnconfirm,
			wantReview: true,
		},
		{
			name: "timeout unknown requires review",
			script: func(env *testEnv, candidate PreviewCandidate) {
				req := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
				env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
					gwyResponse{err: NewAdapterError(ErrTimeoutUnknown, "synthetic timeout", 0), result: unknownResult(req)})
			},
			wantState:  JobNeedsReview,
			wantErr:    "timeout_unknown",
			wantResult: ResultUnknown,
			wantReview: true,
		},
		{
			name: "permission stops account for review",
			script: func(env *testEnv, candidate PreviewCandidate) {
				env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
					gwyResponse{err: NewAdapterError(ErrPermission, "synthetic permission denied", 0)})
			},
			wantState:  JobNeedsReview,
			wantErr:    "permission_denied",
			wantResult: ResultFailedPermanent,
			wantReview: true,
		},
		{
			name: "identity mismatch stops account for review",
			script: func(env *testEnv, candidate PreviewCandidate) {
				env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
					gwyResponse{err: NewAdapterError(ErrIdentityMismatch, "synthetic identity mismatch", 0)})
			},
			wantState:  JobNeedsReview,
			wantErr:    "identity_mismatch",
			wantResult: ResultFailedPermanent,
			wantReview: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, preview := singleAccountEnv(t, "acc_demo_a", "sub_demo_a", "conv_single")
			ctx := context.Background()
			tc.script(env, preview.Candidates[0])
			job, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
				PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
			}, idemKeyA)
			if err != nil {
				t.Fatalf("CreateJob: %v", err)
			}
			job = waitForJob(t, env.svc, directAdmin, job.JobID, func(job Job) bool {
				return job.State.Terminal() || job.State == JobNeedsReview
			}, 4*time.Second)
			if job.State != tc.wantState {
				t.Fatalf("state=%s want %s: counts=%v items=%+v", job.State, tc.wantState, job.Counts, job.Items)
			}
			if job.ReviewRequired != tc.wantReview {
				t.Errorf("review_required=%v want %v", job.ReviewRequired, tc.wantReview)
			}
			item := job.Items[0]
			if item.Result != tc.wantResult {
				t.Errorf("item result=%s want %s", item.Result, tc.wantResult)
			}
			if tc.wantErr != "" && item.ErrorClass != tc.wantErr {
				t.Errorf("item error_class=%s want %s", item.ErrorClass, tc.wantErr)
			}
			if tc.wantResult == ResultAcceptedUnconfirm && item.Receipt == "" {
				t.Error("accepted_unconfirmed 缺少回执")
			}
			if item.FinishedAt == nil {
				t.Error("已完成项缺少 finished_at")
			}
			if job.Counts["candidates"] != 1 {
				t.Errorf("counts.candidates=%d want 1", job.Counts["candidates"])
			}
			switch {
			case tc.wantResult == ResultAcceptedUnconfirm || tc.wantResult == ResultUnknown:
				if job.Counts[tc.wantResult] != 1 {
					t.Errorf("counts[%s]=%d want 1", tc.wantResult, job.Counts[tc.wantResult])
				}
			case job.State == JobNeedsReview && tc.wantResult == ResultFailedPermanent:
				if job.Counts[tc.wantResult] != 1 {
					t.Errorf("needs_review counts[%s]=%d want 1", tc.wantResult, job.Counts[tc.wantResult])
				}
				found := false
				for _, progress := range job.Accounts {
					if progress.AccountID == item.AccountID {
						if progress.Counts[tc.wantResult] != 1 {
							t.Errorf("账号 %s 的 %s 计数=%d want 1", progress.AccountID, tc.wantResult, progress.Counts[tc.wantResult])
						}
						found = true
					}
				}
				if !found {
					t.Errorf("账号进度缺少 %s", item.AccountID)
				}
			default:
				if job.Counts[tc.wantResult] != 1 {
					t.Errorf("counts[%s]=%d want 1", tc.wantResult, job.Counts[tc.wantResult])
				}
			}
			events, err := env.svc.AuditEvents(ctx)
			if err != nil {
				t.Fatalf("AuditEvents: %v", err)
			}
			if len(events) < 3 {
				t.Errorf("审计事件不足: %d", len(events))
			}
		})
	}
}

func TestJobStopAccountOnTerminalUnknown(t *testing.T) {
	t.Run("permission stops remaining account items", func(t *testing.T) {
		env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
		seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"}, [2]string{"acc_demo_b", "sub_demo_b"})
		track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_a1", directAlignedUTC.Add(-time.Hour))
		track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_a2", directAlignedUTC.Add(-time.Hour))
		track(t, env.svc, "acc_demo_b", "sub_demo_b", "conv_b1", directAlignedUTC.Add(-time.Hour))
		gate := make(chan struct{})
		started := make(chan string, 4)
		env.gateway.onDelete = func(ctx context.Context, req DeleteRequest) (DeleteResult, error, bool) {
			started <- req.ConversationID
			<-gate
			if req.ConversationID == "conv_a1" {
				return DeleteResult{}, NewAdapterError(ErrPermission, "synthetic permission denied", 0), true
			}
			return confirmedResult(req), nil, true
		}
		preview, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{
			Mode: ModeGateway, AccountIDs: []string{"acc_demo_a", "acc_demo_b"},
		})
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		job, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		if err != nil {
			t.Fatalf("CreateJob: %v", err)
		}
		waitNoDispatch(t, env.gateway, 2, 2*time.Second)
		cancelling, err := env.svc.Cancel(context.Background(), directAdmin, job.JobID)
		if err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if cancelling.State != JobCancelling && cancelling.State != JobCancelled {
			t.Fatalf("运行中取消状态=%s want cancelling/cancelled", cancelling.State)
		}
		close(gate)
		job = waitJobResolved(t, env.svc, directAdmin, job.JobID, 4*time.Second)
		if job.State != JobNeedsReview {
			t.Fatalf("identity/permission 终止态=%s want needs_review: %+v", job.State, job.Items)
		}
		for _, call := range env.gateway.deleteReqCalls() {
			if call.AccountID == "acc_demo_a" && call.ConversationID == "conv_a2" {
				t.Errorf("账号 A 权限失败后不应继续派发 conv_a2: %+v", call)
			}
		}
		keyed := jobItemsKeyed(job)
		if keyed["acc_demo_a/conv_a1"].Result != ResultFailedPermanent || keyed["acc_demo_a/conv_a1"].ErrorClass != "permission_denied" {
			t.Errorf("conv_a1 分类=%+v", keyed["acc_demo_a/conv_a1"])
		}
		if _, err := env.svc.Retry(context.Background(), directAdmin, job.JobID); err == nil {
			t.Error("needs_review 且仅含 failed_permanent 时不应生成重试预览")
		} else {
			requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_JOB_STATE_CONFLICT")
		}
	})
	t.Run("identity mismatch from adapter stops account", func(t *testing.T) {
		env, preview := singleAccountEnv(t, "acc_demo_a", "sub_demo_a", "conv_stop")
		env.gateway.queue("acc_demo_a", "sub_demo_a", "conv_stop",
			gwyResponse{err: NewAdapterError(ErrIdentityMismatch, "synthetic identity mismatch", 0)})
		job, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		if err != nil {
			t.Fatalf("CreateJob: %v", err)
		}
		job = waitForJob(t, env.svc, directAdmin, job.JobID, func(job Job) bool { return job.State == JobNeedsReview }, 4*time.Second)
		if job.Items[0].ErrorClass != "identity_mismatch" || !job.ReviewRequired {
			t.Errorf("identity_mismatch 分类错误: %+v", job)
		}
		if env.gateway.count() != 1 {
			t.Errorf("identity_mismatch 不应继续派发: %d", env.gateway.count())
		}
		if env.protector.heldPermits() != 0 {
			t.Errorf("identity_mismatch 后不应持有许可: %d", env.protector.heldPermits())
		}
	})
}

func TestJobPerAccountCountsAndPartial(t *testing.T) {
	t.Run("partial with retryable exhausted", func(t *testing.T) {
		env, req, _ := seedFixtureEnvironment(t)
		ctx := context.Background()
		preview, err := env.svc.Preview(ctx, directAdmin, req)
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		for _, candidate := range preview.Candidates {
			dreq := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
			if candidate.AccountID == "acc_demo_a" && candidate.ConversationID == "conv_same" {
				for i := 0; i < MaxAttempts; i++ {
					env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
						gwyResponse{err: NewAdapterError(ErrTemporary, "synthetic retryable", 0)})
				}
			} else if candidate.ConversationID == "conv_same" {
				env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
					gwyResponse{result: absentResult(dreq)})
			} else {
				env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
					gwyResponse{result: confirmedResult(dreq)})
			}
		}
		job, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		if err != nil {
			t.Fatalf("CreateJob: %v", err)
		}
		job = waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 5*time.Second)
		if job.State != JobPartial {
			t.Fatalf("任务状态=%s want partial: %+v", job.State, job.Items)
		}
		counts := job.Counts
		if counts["candidates"] != len(preview.Candidates) || counts[ResultConfirmed] != 1 ||
			counts[ResultAlreadyAbsent] != 1 || counts[ResultFailedRetryable] != 1 {
			t.Errorf("counts=%v want candidates=%d confirmed=1 already_absent=1 failed_retryable=1", counts, len(preview.Candidates))
		}
		sum := 0
		for _, key := range []string{ResultConfirmed, ResultAlreadyAbsent, ResultAcceptedUnconfirm, ResultSkippedProtected, ResultFailedRetryable, ResultFailedPermanent, ResultUnknown} {
			if counts[key] < 0 {
				t.Errorf("counts[%s] 为负: %d", key, counts[key])
			}
			sum += counts[key]
		}
		if sum != len(preview.Candidates) {
			t.Errorf("各项计数之和=%d want %d: %v", sum, len(preview.Candidates), counts)
		}
		perAccount := map[string]map[string]int{}
		for _, progress := range job.Accounts {
			perAccount[progress.AccountID] = progress.Counts
			if progress.Subject == "" {
				t.Errorf("账号进度缺少 subject: %+v", progress)
			}
		}
		if perAccount["acc_demo_a"][ResultFailedRetryable] != 1 || perAccount["acc_demo_b"][ResultAlreadyAbsent] != 1 {
			t.Errorf("逐账号计数错误: %v", perAccount)
		}
		if perAccount["acc_demo_a"][ResultConfirmed]+perAccount["acc_demo_a"][ResultFailedRetryable] != 2 {
			t.Errorf("acc_demo_a 应包含已确认项和重试耗尽项: %v", perAccount)
		}
	})
	t.Run("permission stops account and needs review", func(t *testing.T) {
		env, req, _ := seedFixtureEnvironment(t)
		ctx := context.Background()
		for _, account := range []struct{ id, subject string }{{"acc_demo_a", "sub_demo_a"}, {"acc_demo_b", "sub_demo_b"}} {
			track(t, env.svc, account.id, account.subject, "conv_extra_"+account.id, directAlignedUTC.Add(-2*time.Hour))
		}
		preview, err := env.svc.Preview(ctx, directAdmin, req)
		if err != nil {
			t.Fatalf("Preview: %v", err)
		}
		for _, candidate := range preview.Candidates {
			dreq := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
			if candidate.AccountID == "acc_demo_a" && candidate.ConversationID == "conv_gateway_idle" {
				env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
					gwyResponse{err: NewAdapterError(ErrPermission, "synthetic permission", 0)})
			} else {
				env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
					gwyResponse{result: confirmedResult(dreq)})
			}
		}
		job, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		if err != nil {
			t.Fatalf("CreateJob: %v", err)
		}
		job = waitJobResolved(t, env.svc, directAdmin, job.JobID, 5*time.Second)
		if job.State != JobNeedsReview {
			t.Fatalf("权限失败停账号后 state=%s want needs_review: %+v", job.State, job.Items)
		}
		perAccount := map[string]map[string]int{}
		for _, progress := range job.Accounts {
			perAccount[progress.AccountID] = progress.Counts
		}
		if perAccount["acc_demo_a"][ResultFailedPermanent] != 1 {
			t.Errorf("acc_demo_a 永久失败计数=%v", perAccount["acc_demo_a"])
		}
		for _, progress := range job.Accounts {
			for _, count := range progress.Counts {
				if count < 0 {
					t.Errorf("账号 %s 计数为负: %v", progress.AccountID, progress.Counts)
				}
			}
		}
	})
}

func TestJobRetryableAttemptsSameIdempotency(t *testing.T) {
	env, req, _ := seedFixtureEnvironment(t)
	ctx := context.Background()
	preview, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	target := PreviewCandidate{}
	for _, c := range preview.Candidates {
		if c.AccountID == "acc_demo_a" && c.ConversationID == "conv_same" {
			target = c
		}
	}
	if target.ConversationID == "" {
		t.Fatal("fixture 缺少目标候选")
	}
	for _, candidate := range preview.Candidates {
		dreq := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
		if candidate.AccountID == target.AccountID && candidate.ConversationID == target.ConversationID {
			env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
				gwyResponse{err: NewAdapterError(ErrTemporary, "synthetic temporary 1", 0)},
				gwyResponse{err: NewAdapterError(ErrRateLimited, "synthetic rate limit", time.Millisecond)},
				gwyResponse{result: confirmedResult(dreq)},
			)
		} else {
			env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
				gwyResponse{result: confirmedResult(dreq)})
		}
	}
	job, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	job = waitForJob(t, env.svc, directAdmin, job.JobID, func(job Job) bool {
		return job.State.Terminal() || job.State == JobNeedsReview
	}, 5*time.Second)
	if job.State != JobSucceeded {
		t.Fatalf("重试后状态=%s want succeeded: %+v", job.State, job.Items)
	}
	var attempts []int
	var idems []string
	for _, call := range env.gateway.deleteReqCalls() {
		if call.AccountID == target.AccountID && call.ConversationID == target.ConversationID {
			idems = append(idems, call.IdempotencyKey)
		}
	}
	item := jobItemsKeyed(job)[target.AccountID+"/"+target.ConversationID]
	attempts = append(attempts, item.Attempt)
	if item.Attempt != 3 {
		t.Errorf("逻辑项尝试次数=%d want 3", item.Attempt)
	}
	if len(idems) != 3 {
		t.Fatalf("删除调用次数=%d want 3: %v", len(idems), idems)
	}
	if len(idems) != 3 || !(idems[0] != "" && idems[1] != "" && idems[2] != "") {
		t.Errorf("删除幂等键不能为空: %v", idems)
	}
	_ = attempts
	events, err := env.svc.AuditEvents(ctx)
	if err != nil {
		t.Fatalf("AuditEvents: %v", err)
	}
	attemptSeen := map[int]bool{}
	for _, event := range events {
		if event.AccountID == target.AccountID && event.ConversationID == target.ConversationID && event.Action == "delete_item" {
			attemptSeen[event.Attempt] = true
		}
	}
	for _, want := range []int{1, 2, 3} {
		if !attemptSeen[want] {
			t.Errorf("审计缺少 attempt=%d: %v", want, attemptSeen)
		}
	}
}

func TestJobMaxAttemptsExhaustedFailed(t *testing.T) {
	env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
	seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"})
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_exhaust", directAlignedUTC.Add(-time.Hour))
	for i := 0; i < MaxAttempts; i++ {
		env.gateway.queue("acc_demo_a", "sub_demo_a", "conv_exhaust",
			gwyResponse{err: NewAdapterError(ErrTemporary, "synthetic temporary", 0)})
	}
	preview, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	job, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	job = waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 4*time.Second)
	if job.State != JobFailed {
		t.Fatalf("耗尽尝试后状态=%s want failed: %+v", job.State, job.Items)
	}
	if job.Items[0].Attempt != MaxAttempts || job.Items[0].Result != ResultFailedRetryable {
		t.Errorf("项状态=%+v", job.Items[0])
	}
	if job.Counts[ResultFailedRetryable] != 1 {
		t.Errorf("failed_retryable 计数=%d want 1", job.Counts[ResultFailedRetryable])
	}
	if env.gateway.count() != MaxAttempts {
		t.Errorf("删除调用次数=%d want %d", env.gateway.count(), MaxAttempts)
	}
}

func TestJobCancelStopsDispatchAndIsIdempotent(t *testing.T) {
	env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
	seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"}, [2]string{"acc_demo_b", "sub_demo_b"})
	for _, conv := range []string{"conv_one", "conv_two", "conv_three"} {
		track(t, env.svc, "acc_demo_a", "sub_demo_a", conv, directAlignedUTC.Add(-time.Hour))
	}
	track(t, env.svc, "acc_demo_b", "sub_demo_b", "conv_b_one", directAlignedUTC.Add(-time.Hour))
	gate := make(chan struct{})
	started := make(chan struct{}, 8)
	env.gateway.onDelete = func(ctx context.Context, req DeleteRequest) (DeleteResult, error, bool) {
		started <- struct{}{}
		<-gate
		result := confirmedResult(req)
		return result, nil, true
	}
	preview, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{
		Mode: ModeGateway, AccountIDs: []string{"acc_demo_a", "acc_demo_b"},
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	job, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("任务未开始派发")
	}
	cancelling, err := env.svc.Cancel(context.Background(), directAdmin, job.JobID)
	if err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if cancelling.State != JobCancelling && cancelling.State != JobCancelled {
		t.Fatalf("运行中取消状态=%s want cancelling/cancelled", cancelling.State)
	}
	if !cancelling.Transitioned {
		t.Error("首次取消应标记 Transitioned")
	}
	live := cancellableActive(env, directAdmin, job.JobID)
	if live < 0 || live > 2 {
		t.Errorf("MaxWorkers=2 但并发派发数=%d", live)
	}
	repeatCancel, err := env.svc.Cancel(context.Background(), directAdmin, job.JobID)
	if err != nil || repeatCancel.State != JobCancelling || repeatCancel.Transitioned {
		t.Errorf("second cancel state=%s transitioned=%v err=%v", repeatCancel.State, repeatCancel.Transitioned, err)
	}
	close(gate)
	final := waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 4*time.Second)
	if final.State != JobCancelled {
		t.Fatalf("取消终态=%s want cancelled", final.State)
	}
	if final.Transitioned {
		t.Error("等待终态后的 Job 不应保留 Transitioned")
	}
	if env.gateway.count() > 2 {
		t.Errorf("取消后不应继续派发，调用数=%d", env.gateway.count())
	}
	again, err := env.svc.Cancel(context.Background(), directAdmin, job.JobID)
	if err != nil || again.State != JobCancelled || again.Transitioned {
		t.Fatalf("终态取消幂等失败: state=%s transitioned=%v err=%v", again.State, again.Transitioned, err)
	}
	if env.gateway.count() > 2 {
		t.Errorf("重复取消不应新增派发: %d", env.gateway.count())
	}
	if _, err := env.svc.Retry(context.Background(), directAdmin, job.JobID); err == nil {
		t.Error("已取消任务没有 failed_retryable，不应生成重试预览")
	} else {
		requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_JOB_STATE_CONFLICT")
	}
}

func cancellableActive(env *testEnv, p Principal, id string) int {
	job, err := env.svc.Job(context.Background(), p, id)
	if err != nil {
		return -1
	}
	count := 0
	for _, item := range job.Items {
		if item.Dispatched {
			count++
		}
	}
	return count
}

func TestCancelQueuedJobDirectlyCancelled(t *testing.T) {
	env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
	seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"})
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_q", directAlignedUTC.Add(-time.Hour))
	preview, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	frozen, err := env.repo.Load(context.Background())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	frozenPreview := frozen.Previews[preview.PreviewID]
	job := Job{
		JobID: "job_queued_manual", PreviewID: frozenPreview.PreviewID, PrincipalID: directAdmin.AdminID,
		Mode: ModeGateway, State: JobQueued, FiltersHash: frozenPreview.FiltersHash,
		ListingVersion: frozenPreview.ListingVersion, CreatedAt: env.clock.Now(), UpdatedAt: env.clock.Now(),
		Items: []JobItem{{
			AccountID: "acc_demo_a", ConversationID: "conv_q", ExpectedSubject: "sub_demo_a",
			ListingVersion: frozenPreview.ListingVersion, Attempt: 0,
		}},
		Counts:   emptyJobCounts(1),
		Accounts: []AccountProgress{{AccountID: "acc_demo_a", Subject: "sub_demo_a", Counts: emptyItemCounts()}},
	}
	frozen.Jobs[job.JobID] = job
	if err := env.repo.Save(context.Background(), frozen); err != nil {
		t.Fatalf("Save queued job: %v", err)
	}
	cancelled, err := env.svc.Cancel(context.Background(), directAdmin, job.JobID)
	if err != nil {
		t.Fatalf("Cancel queued: %v", err)
	}
	if cancelled.State != JobCancelled || !cancelled.Transitioned {
		t.Fatalf("queued 取消后状态=%s transitioned=%v want cancelled/true", cancelled.State, cancelled.Transitioned)
	}
	again, err := env.svc.Cancel(context.Background(), directAdmin, job.JobID)
	if err != nil || again.State != JobCancelled || again.Transitioned {
		t.Fatalf("queued 取消后再次取消应幂等: %+v err=%v", again, err)
	}
	if env.gateway.count() != 0 {
		t.Errorf("queued 取消后不应有删除调用: %d", env.gateway.count())
	}
	time.Sleep(25 * time.Millisecond)
	if env.gateway.count() != 0 {
		t.Errorf("已取消任务不应被自动执行: %d", env.gateway.count())
	}
}

func TestRetryGeneratesNarrowPreviewAndPreservesOriginalJob(t *testing.T) {
	env, req, _ := seedFixtureEnvironment(t)
	ctx := context.Background()
	preview, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	for _, candidate := range preview.Candidates {
		dreq := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
		if candidate.ConversationID == "conv_gateway_idle" {
			for i := 0; i < MaxAttempts; i++ {
				env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
					gwyResponse{err: NewAdapterError(ErrTemporary, "synthetic temporary", 0)})
			}
		} else {
			env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
				gwyResponse{result: confirmedResult(dreq)})
		}
	}
	job, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	job = waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 4*time.Second)
	if job.State != JobPartial {
		t.Fatalf("部分完成状态=%s want partial: %+v", job.State, job.Items)
	}
	originalAuditBefore, err := env.svc.AuditEvents(ctx)
	if err != nil {
		t.Fatalf("AuditEvents: %v", err)
	}
	deleteCountBefore := env.gateway.count()
	retryPreview, err := env.svc.Retry(ctx, directAdmin, job.JobID)
	if err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if env.gateway.count() != deleteCountBefore {
		t.Errorf("Retry 只应生成预览，不应调用删除: %d != %d", env.gateway.count(), deleteCountBefore)
	}
	if retryPreview.PreviewID == preview.PreviewID {
		t.Error("Retry 必须生成新 preview")
	}
	if retryPreview.SourceJobID != job.JobID {
		t.Errorf("Retry 预览 SourceJobID=%s want %s", retryPreview.SourceJobID, job.JobID)
	}
	if retryPreview.Mode != ModeGateway || retryPreview.DeleteCalls != 0 {
		t.Errorf("Retry 预览 mode/delete_calls 错误: %+v", retryPreview)
	}
	if !reflect.DeepEqual(retryPreview.Filters.AccountIDs, preview.Filters.AccountIDs) ||
		!retryPreview.Filters.From.Equal(*preview.Filters.From) || !retryPreview.Filters.To.Equal(*preview.Filters.To) {
		t.Errorf("Retry 预览范围扩大/变化: %+v vs %+v", retryPreview.Filters, preview.Filters)
	}
	if len(retryPreview.Candidates) != 1 || retryPreview.Candidates[0].ConversationID != "conv_gateway_idle" ||
		retryPreview.Candidates[0].AccountID != "acc_demo_a" {
		t.Fatalf("Retry 预览候选应只含原可重试失败子集: %+v", retryPreview.Candidates)
	}
	originalAfter, err := env.svc.Job(ctx, directAdmin, job.JobID)
	if err != nil {
		t.Fatalf("Job: %v", err)
	}
	if originalAfter.State != job.State || !reflect.DeepEqual(originalAfter.Counts, job.Counts) {
		t.Errorf("Retry 不得改写原任务: %+v vs %+v", originalAfter, job)
	}
	originalAuditAfter, err := env.svc.AuditEvents(ctx)
	if err != nil {
		t.Fatalf("AuditEvents: %v", err)
	}
	originalPrefix := originalAuditBefore[:len(originalAuditBefore)]
	for i := range originalPrefix {
		if !reflect.DeepEqual(originalPrefix[i], originalAuditAfter[i]) {
			t.Errorf("原有审计被改写 at %d", i)
			break
		}
	}
	if len(originalAuditAfter) <= len(originalAuditBefore) {
		t.Error("Retry 应追加 retry_preview_created 审计")
	}
	for _, candidate := range retryPreview.Candidates {
		dreq := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
		env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID, gwyResponse{result: confirmedResult(dreq)})
	}
	conflict, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
		PreviewID: retryPreview.PreviewID, Confirm: confirmFor(retryPreview),
	}, "idem-key-0000000000000000000b")
	if err != nil {
		t.Fatalf("Retry 预览需独立确认创建任务: %v", err)
	}
	conflict = waitUntilTerminal(t, env.svc, directAdmin, conflict.JobID, 4*time.Second)
	if conflict.State != JobSucceeded {
		t.Fatalf("重试预览任务状态=%s want succeeded: %+v", conflict.State, conflict.Items)
	}
	if _, err := env.svc.Retry(ctx, directAdmin, job.JobID); err != nil {
		requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_JOB_STATE_CONFLICT")
	}
}

func TestRetryRejectsNonRetryableJob(t *testing.T) {
	env, req, _ := seedFixtureEnvironment(t)
	ctx := context.Background()
	preview, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	for _, candidate := range preview.Candidates {
		dreq := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
		env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID, gwyResponse{result: confirmedResult(dreq)})
	}
	job, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	job = waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 4*time.Second)
	if job.State != JobSucceeded {
		t.Fatalf("状态=%s want succeeded", job.State)
	}
	_, err = env.svc.Retry(ctx, directAdmin, job.JobID)
	requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_JOB_STATE_CONFLICT")
}

func TestJobStateFromAdapterErrors(t *testing.T) {
	cases := []struct {
		name      string
		kind      ErrorKind
		wantState JobState
		wantRes   string
	}{
		{"permission", ErrPermission, JobNeedsReview, ResultFailedPermanent},
		{"identity mismatch", ErrIdentityMismatch, JobNeedsReview, ResultFailedPermanent},
		{"unsupported", ErrUnsupported, JobFailed, ResultFailedPermanent},
		{"contract violation", ErrContractViolation, JobFailed, ResultFailedPermanent},
		{"incomplete page", ErrIncompletePage, JobFailed, ResultFailedRetryable},
		{"invalid cursor", ErrInvalidCursor, JobFailed, ResultFailedRetryable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
			seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"})
			track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_err", directAlignedUTC.Add(-time.Hour))
			adapterErrInstance := NewAdapterError(tc.kind, "synthetic "+string(tc.kind), 0)
			if tc.kind == ErrIncompletePage || tc.kind == ErrInvalidCursor {
				for i := 0; i < MaxAttempts; i++ {
					env.gateway.queue("acc_demo_a", "sub_demo_a", "conv_err", gwyResponse{err: adapterErrInstance})
				}
			} else {
				env.gateway.queue("acc_demo_a", "sub_demo_a", "conv_err", gwyResponse{err: adapterErrInstance})
			}
			preview, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}})
			if err != nil {
				t.Fatalf("Preview: %v", err)
			}
			job, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
				PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
			}, idemKeyA)
			if err != nil {
				t.Fatalf("CreateJob: %v", err)
			}
			job = waitForJob(t, env.svc, directAdmin, job.JobID, func(job Job) bool {
				return job.State.Terminal() || job.State == JobNeedsReview
			}, 4*time.Second)
			if job.State != tc.wantState {
				t.Errorf("state=%s want %s: %+v", job.State, tc.wantState, job.Items)
			}
			if job.Items[0].Result != tc.wantRes {
				t.Errorf("result=%s want %s", job.Items[0].Result, tc.wantRes)
			}
			if tc.wantRes == ResultFailedPermanent && !job.ReviewRequired && tc.wantState == JobNeedsReview {
				t.Error("needs_review 需 ReviewRequired=true")
			}
		})
	}
}

func TestJobSkippedProtectedFromAcquireRace(t *testing.T) {
	cases := []struct {
		name      string
		mode      string
		wantState JobState
	}{
		{"all protected", "all", JobFailed},
		{"mixed", "mixed", JobPartial},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
			seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"})
			track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_race_a", directAlignedUTC.Add(-time.Hour))
			track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_race_b", directAlignedUTC.Add(-time.Hour))
			preview, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}})
			if err != nil {
				t.Fatalf("Preview: %v", err)
			}
			env.gateway.onDelete = func(ctx context.Context, req DeleteRequest) (DeleteResult, error, bool) {
				if tc.mode == "mixed" && req.ConversationID == "conv_race_b" {
					return confirmedResult(req), nil, true
				}
				return DeleteResult{}, nil, false
			}
			env.protector.mu.Lock()
			env.protector.onInspect = func(accountID, conversationID string) {
				env.protector.mu.Lock()
				defer env.protector.mu.Unlock()
				if accountID != "acc_demo_a" {
					return
				}
				if tc.mode == "mixed" && conversationID == "conv_race_b" {
					return
				}
				key := recordKey(accountID, conversationID)
				protection := env.protector.protections[key]
				protection.Leased = true
				protection.UsableCursor = true
				env.protector.protections[key] = protection
			}
			env.protector.mu.Unlock()
			job, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
				PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
			}, idemKeyA)
			if err != nil {
				t.Fatalf("CreateJob: %v", err)
			}
			job = waitForJob(t, env.svc, directAdmin, job.JobID, func(job Job) bool {
				return job.State.Terminal() || job.State == JobNeedsReview
			}, 4*time.Second)
			if job.State != tc.wantState {
				t.Fatalf("state=%s want %s: counts=%v items=%+v", job.State, tc.wantState, job.Counts, job.Items)
			}
			wantSkipped := 2
			if tc.mode == "mixed" {
				wantSkipped = 1
			}
			if job.Counts[ResultSkippedProtected] != wantSkipped {
				t.Errorf("skipped_protected=%d want %d", job.Counts[ResultSkippedProtected], wantSkipped)
			}
			for _, item := range job.Items {
				if item.Result == ResultSkippedProtected && item.ErrorClass != "protected" {
					t.Errorf("skipped_protected 项 error_class=%s want protected", item.ErrorClass)
				}
			}
			calledMixed := false
			for _, reqCall := range env.gateway.deleteReqCalls() {
				if reqCall.ConversationID == "conv_race_a" {
					t.Errorf("被 Acquire 拒绝的对话不应发起 DeleteKnown: %+v", reqCall)
				}
				if tc.mode == "mixed" && reqCall.ConversationID == "conv_race_b" && reqCall.AccountID == "acc_demo_a" {
					calledMixed = true
				}
			}
			if tc.mode == "mixed" && !calledMixed {
				t.Error("mixed 模式应允许未受保护的 conv_race_b 发起 DeleteKnown")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 5) 持久化失败/台账不完整 -> tracking_incomplete 禁止批删；重启转 needs_review
// ---------------------------------------------------------------------------

func TestPersistenceFailureMarksTrackingIncomplete(t *testing.T) {
	repo := newDirectRepository(NewStateForTest(directAlignedUTC))
	env := newEnvAt(t, directAlignedUTC, repo, newTestProtector(), newScriptedGateway(), baseConfig())
	seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"})
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_ok", directAlignedUTC.Add(-time.Hour))
	repo.failOnce.Store(true)
	err := env.svc.MarkTrackingIncomplete(context.Background(), "acc_demo_a", "ledger_write_failed")
	if err == nil {
		t.Fatal("持久化失败时 MarkTrackingIncomplete 应返回错误")
	}
	requireAPIError(t, err, http.StatusServiceUnavailable, "ROBIN_CONVERSATION_PERSISTENCE_UNHEALTHY")
	if _, ok := repo.snapshot().Records[recordKey("acc_demo_a", "conv_ok")]; !ok {
		t.Fatal("调用前已落盘的记录不应消失")
	}
	// 服务应因持久化失败进入不健康状态，后续 Preview 返回 503。
	if _, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}}); err == nil {
		t.Fatal("持久化失败后服务仍报告可用")
	} else {
		requireAPIError(t, err, http.StatusServiceUnavailable, "ROBIN_CONVERSATION_PERSISTENCE_UNHEALTHY")
	}
	// 直接通过仓库注入不完整台账，验证服务在 Preview/CreateJob 均拒绝
	state := repo.snapshot()
	account := state.Accounts["acc_demo_a"]
	account.TrackingComplete = false
	state.Accounts["acc_demo_a"] = account
	record := state.Records[recordKey("acc_demo_a", "conv_ok")]
	record.TrackingComplete = false
	record.LastErrorClass = "tracking_incomplete"
	state.Records[recordKey("acc_demo_a", "conv_ok")] = record
	state.TrackingComplete = false
	state.TrackingHealth = "tracking_incomplete"
	if err := repo.Save(context.Background(), state); err != nil {
		t.Fatalf("Save: %v", err)
	}
	env2 := newEnvAt(t, directAlignedUTC, repo, newTestProtector(), newScriptedGateway(), baseConfig())
	preview, err := env2.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}})
	if err == nil {
		if preview.Complete {
			t.Fatal("台账不完整时 Preview.complete 应为 false")
		}
		_, err = env2.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
			PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
		}, idemKeyA)
		if err == nil {
			t.Fatal("台账不完整必须禁止创建任务")
		}
		apiErr := asAPIError(err)
		if apiErr == nil || apiErr.Status != http.StatusConflict {
			t.Fatalf("不完整台账错误映射异常: %v", err)
		}
	} else {
		requireAPIError(t, err, http.StatusConflict, "ROBIN_CONVERSATION_INCOMPLETE_LEDGER")
	}
	if env2.gateway.count() != 0 {
		t.Errorf("不完整台账不得调用删除: %d", env2.gateway.count())
	}
}

func TestSetTrackingHealthIncompleteBlocksBatchDelete(t *testing.T) {
	env, req, _ := seedFixtureEnvironment(t)
	ctx := context.Background()
	if err := env.svc.SetTrackingHealth(ctx, false, "tracking_incomplete"); err != nil {
		t.Fatalf("SetTrackingHealth: %v", err)
	}
	state, err := env.repo.Load(ctx)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if state.TrackingComplete || state.TrackingHealth != "tracking_incomplete" {
		t.Errorf("台账健康标记错误: complete=%v health=%q", state.TrackingComplete, state.TrackingHealth)
	}
	for key, record := range state.Records {
		if record.TrackingComplete {
			t.Errorf("记录 %s 在台账不完整后仍为 complete", key)
		}
	}
	preview, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if preview.Complete {
		t.Error("Preview.complete 必须为 false")
	}
	if _, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA); err == nil {
		t.Fatal("台账不完整必须拒绝 CreateJob")
	} else {
		apiErr := asAPIError(err)
		if apiErr == nil || apiErr.Status != http.StatusConflict {
			t.Fatalf("台账不完整 CreateJob 应返回 409: %v", err)
		}
		if apiErr.Code != "ROBIN_CONVERSATION_PREVIEW_CONFLICT" && apiErr.Code != "ROBIN_CONVERSATION_INCOMPLETE_LEDGER" &&
			apiErr.Code != "ROBIN_CONVERSATION_JOB_STATE_CONFLICT" {
			t.Errorf("台账不完整 CreateJob 错误码=%s", apiErr.Code)
		}
	}
	if env.gateway.count() != 0 {
		t.Errorf("台账不完整不得删除: %d", env.gateway.count())
	}
}

func TestFileRepositoryTrackingIncompleteAfterCorruptedWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conversations-state.json")
	repo, err := NewFileRepository(path)
	if err != nil {
		t.Fatalf("NewFileRepository: %v", err)
	}
	env := newEnvAt(t, directAlignedUTC, repo, newTestProtector(), newScriptedGateway(), baseConfig())
	seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"})
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_file", directAlignedUTC.Add(-time.Hour))
	rawBefore, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取持久化文件: %v", err)
	}
	if err := os.WriteFile(path, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("破坏持久化文件: %v", err)
	}
	if _, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}}); err == nil {
		t.Fatal("损坏的持久化文件应返回持久化错误")
	} else {
		requireAPIError(t, err, http.StatusServiceUnavailable, "ROBIN_CONVERSATION_PERSISTENCE_UNHEALTHY")
	}
	if err := os.WriteFile(path, rawBefore, 0o600); err != nil {
		t.Fatalf("恢复文件: %v", err)
	}
	reloaded, err := repo.Load(context.Background())
	if err != nil {
		t.Fatalf("恢复后 Load: %v", err)
	}
	if _, ok := reloaded.Records[recordKey("acc_demo_a", "conv_file")]; !ok {
		t.Fatal("恢复后的原始状态丢失记录")
	}
}

func TestRestartConvertsUnfinishedJobsToNeedsReview(t *testing.T) {
	for _, state := range []JobState{JobQueued, JobRunning, JobCancelling, JobSucceeded, JobFailed} {
		t.Run(string(state), func(t *testing.T) {
			base := NewStateForTest(directAlignedUTC.Add(-time.Hour))
			base.TrackingSince = directAlignedUTC.Add(-24 * time.Hour)
			base.Accounts["acc_demo_a"] = Account{
				AccountID: "acc_demo_a", Subject: "sub_demo_a", IdentityVerified: true,
				TrackingSince: base.TrackingSince, TrackingComplete: true,
			}
			item := JobItem{
				AccountID: "acc_demo_a", ConversationID: "conv_restart", ExpectedSubject: "sub_demo_a",
				ListingVersion: "sha256:listing", Attempt: 1, Dispatched: state == JobRunning || state == JobCancelling,
			}
			if state == JobSucceeded || state == JobFailed {
				item.Result = ResultConfirmed
			}
			job := Job{
				JobID: "job_" + string(state), PreviewID: "prev_restart", PrincipalID: directAdmin.AdminID,
				Mode: ModeGateway, State: state, FiltersHash: "sha256:f", ListingVersion: "sha256:listing",
				CreatedAt: directAlignedUTC.Add(-time.Minute), UpdatedAt: directAlignedUTC.Add(-time.Minute),
				Items: []JobItem{item}, Counts: map[string]int{"candidates": 1},
				Accounts: []AccountProgress{{AccountID: "acc_demo_a", Subject: "sub_demo_a", Counts: map[string]int{}}},
			}
			base.Records[recordKey(item.AccountID, item.ConversationID)] = Record{AccountID: item.AccountID, ConversationID: item.ConversationID, ExpectedSubject: item.ExpectedSubject}
			base.Jobs[job.JobID] = job
			repo := newDirectRepository(base)
			env := newEnvAt(t, directAlignedUTC, repo, newTestProtector(), newScriptedGateway(), baseConfig())
			restarted, err := env.svc.Job(context.Background(), directAdmin, job.JobID)
			if err != nil {
				t.Fatalf("Job after restart: %v", err)
			}
			if item.Dispatched {
				rec, ok, e := env.svc.FetchRecord(context.Background(), item.AccountID, item.ConversationID)
				if e != nil || !ok || !rec.CleanupPending || rec.CleanupState != CleanupUnknown {
					t.Fatalf("lost restart guard %+v %v", rec, e)
				}
			}
			switch state {
			case JobQueued, JobRunning, JobCancelling:
				if restarted.State != JobNeedsReview {
					t.Fatalf("重启后未完成状态 %s 应转为 needs_review，实际 %s", state, restarted.State)
				}
				if !restarted.ReviewRequired || restarted.ErrorClass != "restart_unknown" {
					t.Errorf("restart 复核标记错误: %+v", restarted)
				}
				if env.gateway.count() != 0 {
					t.Errorf("重启后不得自动恢复删除: %d", env.gateway.count())
				}
				time.Sleep(25 * time.Millisecond)
				if env.gateway.count() != 0 {
					t.Errorf("重启后不得自动派发: %d", env.gateway.count())
				}
			default:
				if restarted.State != state {
					t.Errorf("终态 %s 重启后不应变化，实际 %s", state, restarted.State)
				}
			}
			if _, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{
				Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"},
			}); err != nil {
				t.Fatalf("重启后 Preview 可用: %v", err)
			}
		})
	}
}

func TestRestartRecoverCancelNeedsReviewIsExplicit(t *testing.T) {
	base := NewStateForTest(directAlignedUTC)
	base.TrackingSince = directAlignedUTC.Add(-24 * time.Hour)
	base.Jobs["job_review"] = Job{
		JobID: "job_review", PrincipalID: directAdmin.AdminID, Mode: ModeGateway, State: JobNeedsReview,
		CreatedAt: directAlignedUTC, UpdatedAt: directAlignedUTC,
		Items: []JobItem{{AccountID: "acc_demo_a", ConversationID: "conv_x", ExpectedSubject: "sub_demo_a", ListingVersion: "sha256:v"}},
	}
	base.Previews["prev_review"] = Preview{
		PreviewID: "prev_review", Mode: ModeGateway, PrincipalID: directAdmin.AdminID, Complete: true,
		CreatedAt: directAlignedUTC, ExpiresAt: directAlignedUTC.Add(PreviewTTL),
		Filters:    PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}},
		Candidates: []PreviewCandidate{{AccountID: "acc_demo_a", ConversationID: "conv_x", ExpectedSubject: "sub_demo_a", Origin: OriginGateway, Evidence: EvidenceGatewayCreated}},
	}
	repo := newDirectRepository(base)
	env := newEnvAt(t, directAlignedUTC, repo, newTestProtector(), newScriptedGateway(), baseConfig())
	before, err := env.svc.Job(context.Background(), directAdmin, "job_review")
	if err != nil {
		t.Fatalf("Job: %v", err)
	}
	if before.State != JobNeedsReview || !before.ReviewRequired {
		t.Fatalf("needs_review 重启后应保持: %+v", before)
	}
	cancelled, err := env.svc.Cancel(context.Background(), directAdmin, "job_review")
	if err != nil {
		t.Fatalf("Cancel needs_review: %v", err)
	}
	if cancelled.State != JobCancelled {
		t.Fatalf("管理员取消 needs_review 后状态=%s want cancelled", cancelled.State)
	}
	if cancelled.Items[0].Result != ResultFailedPermanent || cancelled.Items[0].ErrorClass != "cancelled" {
		t.Errorf("取消 needs_review 未完成项应标记 cancelled: %+v", cancelled.Items[0])
	}
	if env.gateway.count() != 0 {
		t.Errorf("取消复核任务不得调用删除: %d", env.gateway.count())
	}
}

// ---------------------------------------------------------------------------
// 6) C2 all 禁用、Capabilities、官方链接、HTTP 层
// ---------------------------------------------------------------------------

func TestCapabilitiesAndC2Disabled(t *testing.T) {
	env, req, fx := seedFixtureEnvironment(t)
	ctx := context.Background()
	report, err := env.svc.Capabilities(ctx)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if report.Enumeration != "unsupported" || report.FullClean != "unsupported" {
		t.Errorf("C2 能力必须 unsupported: enum=%s full=%s", report.Enumeration, report.FullClean)
	}
	if report.All.Enabled || report.All.ReasonCode != "GEMINI_WEB_HISTORY_API_UNAVAILABLE" {
		t.Errorf("all 能力错误: %+v", report.All)
	}
	if report.KnownDeleteConfirmed {
		t.Error("已知 ID 删除不得宣称 confirmed")
	}
	if report.DeleteCalls != 0 {
		t.Errorf("Capabilities 不应试删: %d", report.DeleteCalls)
	}
	wantURLs := []string{
		"https://myactivity.google.com/product/gemini",
		"https://support.google.com/gemini/answer/13278892?hl=zh-Hans",
		"https://gemini.google.com/sharing",
	}
	if !reflect.DeepEqual(fx.AllMode.OfficialURLs, wantURLs) {
		t.Errorf("fixture 官方链接=%v 与契约不一致", fx.AllMode.OfficialURLs)
	}
	gotURLs := []string{report.OfficialURLs.ManageHistory, report.OfficialURLs.Help, report.OfficialURLs.PublicLinks}
	if !reflect.DeepEqual(gotURLs, wantURLs) {
		t.Errorf("Capabilities 官方链接=%v want %v", gotURLs, wantURLs)
	}
	if report.OfficialManageURL != wantURLs[0] || report.OfficialHelpURL != wantURLs[1] || report.OfficialPublicLinksURL != wantURLs[2] {
		t.Errorf("兼容官方链接字段错误: %+v", report)
	}
	if len(report.Accounts) != 2 {
		t.Fatalf("Capabilities 账号数=%d want 2", len(report.Accounts))
	}
	for _, account := range report.Accounts {
		if !account.TrackingComplete || account.FullClean != "unsupported" {
			t.Errorf("账号能力错误: %+v", account)
		}
	}

	allReq := PreviewRequest{Mode: ModeAll, AccountIDs: []string{"acc_demo_a"}}
	_, err = env.svc.Preview(ctx, directAdmin, allReq)
	requireAPIError(t, err, http.StatusServiceUnavailable, "GEMINI_WEB_HISTORY_API_UNAVAILABLE")
	allConfirm := CreateJobRequest{
		PreviewID: "prev_any",
		Confirm:   Confirm{Mode: ModeAll, CandidateCount: 1, AccountIDs: []string{"acc_demo_a"}, Acknowledge: DeleteAcknowledge},
	}
	_, err = env.svc.CreateJob(ctx, directAdmin, allConfirm, idemKeyA)
	requireAPIError(t, err, http.StatusServiceUnavailable, "GEMINI_WEB_HISTORY_API_UNAVAILABLE")

	base, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	for _, candidate := range base.Candidates {
		dreq := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
		env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID, gwyResponse{result: confirmedResult(dreq)})
	}
	completed, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
		PreviewID: base.PreviewID, Confirm: confirmFor(base),
	}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	waitUntilTerminal(t, env.svc, directAdmin, completed.JobID, 4*time.Second)
	if _, err := env.svc.Retry(ctx, directAdmin, completed.JobID); err == nil {
		t.Fatal("Retry 不得成功")
	} else if apiErr := asAPIError(err); apiErr == nil || apiErr.Status != http.StatusConflict {
		t.Errorf("Retry 非可重试任务应返回 409，实际 %v", err)
	}
	if env.gateway.count() != len(base.Candidates) {
		t.Errorf("C2 禁用路径不得触发删除: %d", env.gateway.count())
	}
	_ = completed
}

func TestHTTPHandlerContract(t *testing.T) {
	env, req, _ := seedFixtureEnvironment(t)
	handler := NewHandler(env.svc)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/admin/conversations/capabilities", func(w http.ResponseWriter, r *http.Request) {
		handler.Capabilities(w, r)
	})
	mux.HandleFunc("POST /api/admin/conversations/preview", func(w http.ResponseWriter, r *http.Request) {
		handler.Preview(w, r, directAdmin)
	})
	mux.HandleFunc("POST /api/admin/conversations/jobs", func(w http.ResponseWriter, r *http.Request) {
		handler.CreateJob(w, r, directAdmin)
	})
	mux.HandleFunc("/api/admin/conversations/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		handler.Job(w, r, directAdmin)
	})
	mux.HandleFunc("POST /api/admin/conversations/jobs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		handler.Cancel(w, r, directAdmin)
	})
	mux.HandleFunc("POST /api/admin/conversations/jobs/{id}/retry", func(w http.ResponseWriter, r *http.Request) {
		handler.Retry(w, r, directAdmin)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	decode := func(t *testing.T, res *http.Response) map[string]any {
		t.Helper()
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("读取响应失败: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("解析响应失败: %v body=%s", err, raw)
		}
		return out
	}
	errorCode := func(t *testing.T, res *http.Response) string {
		t.Helper()
		body := decode(t, res)
		envelope, ok := body["error"].(map[string]any)
		if !ok {
			t.Fatalf("缺少 error 信封: %v", body)
		}
		code, _ := envelope["code"].(string)
		return code
	}

	t.Run("capabilities GET", func(t *testing.T) {
		res, err := http.Get(server.URL + "/api/admin/conversations/capabilities")
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		if res.StatusCode != http.StatusOK || res.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("状态/缓存头错误: %d %q", res.StatusCode, res.Header.Get("Cache-Control"))
		}
		if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("Content-Type=%q", ct)
		}
		body := decode(t, res)
		all := body["all"].(map[string]any)
		if all["enabled"] != false || all["reason_code"] != "GEMINI_WEB_HISTORY_API_UNAVAILABLE" {
			t.Errorf("capabilities.all=%v", all)
		}
		if body["delete_calls"] != float64(0) {
			t.Errorf("capabilities 不应调用删除")
		}
	})
	t.Run("preview POST and all mode 503", func(t *testing.T) {
		payload, _ := json.Marshal(req)
		res, err := http.Post(server.URL+"/api/admin/conversations/preview", "application/json", bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("POST preview: %v", err)
		}
		if res.StatusCode != http.StatusOK || res.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("preview 状态错误: %d", res.StatusCode)
		}
		body := decode(t, res)
		if body["delete_calls"] != float64(0) || body["mode"] != ModeGateway || body["complete"] != true {
			t.Errorf("preview 响应错误: %v", body)
		}
		allPayload := `{"mode":"all","account_ids":["acc_demo_a"]}`
		resAll, err := http.Post(server.URL+"/api/admin/conversations/preview", "application/json", strings.NewReader(allPayload))
		if err != nil {
			t.Fatalf("POST all preview: %v", err)
		}
		if resAll.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("all preview 状态=%d want 503", resAll.StatusCode)
		}
		if code := errorCode(t, resAll); code != "GEMINI_WEB_HISTORY_API_UNAVAILABLE" {
			t.Errorf("all preview code=%s", code)
		}
		if resAll.Header.Get("Cache-Control") != "no-store" {
			t.Error("错误响应也必须 Cache-Control: no-store")
		}
	})
	t.Run("jobs requires key and rejects extra fields", func(t *testing.T) {
		previewPayload, _ := json.Marshal(req)
		resPreview, err := http.Post(server.URL+"/api/admin/conversations/preview", "application/json", bytes.NewReader(previewPayload))
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		previewBody := decode(t, resPreview)
		previewID, _ := previewBody["preview_id"].(string)
		candidates := previewBody["candidates"].([]any)
		confirm := map[string]any{
			"mode":            ModeGateway,
			"candidate_count": len(candidates),
			"account_ids":     []string{"acc_demo_a", "acc_demo_b"},
			"acknowledge":     DeleteAcknowledge,
		}
		extra := map[string]any{"preview_id": previewID, "confirm": confirm, "conversation_ids": []string{"conv_gateway_idle"}}
		extraPayload, _ := json.Marshal(extra)
		postJob := func(payload []byte, key string) *http.Response {
			t.Helper()
			httpreq, err := http.NewRequest(http.MethodPost, server.URL+"/api/admin/conversations/jobs", bytes.NewReader(payload))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			httpreq.Header.Set("Content-Type", "application/json")
			if key != "" {
				httpreq.Header.Set("Idempotency-Key", key)
			}
			res, err := http.DefaultClient.Do(httpreq)
			if err != nil {
				t.Fatalf("POST jobs: %v", err)
			}
			return res
		}
		resExtra := postJob(extraPayload, idemKeyA)
		if resExtra.StatusCode != http.StatusBadRequest {
			t.Errorf("额外 conversation_ids 状态=%d want 400", resExtra.StatusCode)
		}
		if code := errorCode(t, resExtra); code != "ROBIN_PARAM_INVALID" {
			t.Errorf("额外 conversation_ids code=%s", code)
		}
		validPayload, _ := json.Marshal(map[string]any{"preview_id": previewID, "confirm": confirm})
		resNoKey := postJob(validPayload, "")
		if resNoKey.StatusCode != http.StatusBadRequest {
			t.Errorf("缺少 Idempotency-Key 状态=%d want 400", resNoKey.StatusCode)
		}
		if code := errorCode(t, resNoKey); code != "ROBIN_PARAM_INVALID" {
			t.Errorf("缺少 key code=%s", code)
		}
		resBadJSON := postJob([]byte("{bad"), idemKeyA)
		if resBadJSON.StatusCode != http.StatusBadRequest || errorCode(t, resBadJSON) != "ROBIN_PAYLOAD_NOT_JSON" {
			t.Errorf("malformed JSON 状态/码错误: %d", resBadJSON.StatusCode)
		}
		resOverflow := postJob(bytes.Repeat([]byte(" "), 70*1024), idemKeyA)
		if resOverflow.StatusCode != http.StatusRequestEntityTooLarge || errorCode(t, resOverflow) != "ROBIN_PAYLOAD_OVERFLOW" {
			t.Errorf("超限正文状态/码错误: %d", resOverflow.StatusCode)
		}
		allPayload, _ := json.Marshal(map[string]any{
			"preview_id": previewID,
			"confirm":    map[string]any{"mode": ModeAll, "candidate_count": len(candidates), "account_ids": []string{"acc_demo_a"}, "acknowledge": DeleteAcknowledge},
		})
		resAllJob := postJob(allPayload, idemKeyA)
		if resAllJob.StatusCode != http.StatusServiceUnavailable || errorCode(t, resAllJob) != "GEMINI_WEB_HISTORY_API_UNAVAILABLE" {
			t.Errorf("all 创建任务状态/码错误: %d", resAllJob.StatusCode)
		}
	})
}

func TestHTTPHandlerMethodAndTimeoutAndCancelFlow(t *testing.T) {
	env, req, _ := seedFixtureEnvironment(t)
	handler := NewHandler(env.svc)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/admin/conversations/capabilities", func(w http.ResponseWriter, r *http.Request) {
		handler.Capabilities(w, r)
	})
	mux.HandleFunc("/api/admin/conversations/jobs/{id}", func(w http.ResponseWriter, r *http.Request) {
		handler.Job(w, r, directAdmin)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	res, err := http.Post(server.URL+"/api/admin/conversations/capabilities", "application/json", nil)
	if err != nil {
		t.Fatalf("POST capabilities: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST capabilities 状态=%d want 405", res.StatusCode)
	}
	if allow := res.Header.Get("Allow"); allow != http.MethodGet {
		t.Errorf("Allow=%q want GET", allow)
	}
	raw, _ := io.ReadAll(res.Body)
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Error.Code != "ROBIN_METHOD_FORBIDDEN" {
		t.Errorf("405 错误码不对: %s", raw)
	}
	resMissing, err := http.Get(server.URL + "/api/admin/conversations/jobs/job_missing")
	if err != nil {
		t.Fatalf("GET missing job: %v", err)
	}
	defer resMissing.Body.Close()
	raw, _ = io.ReadAll(resMissing.Body)
	if resMissing.StatusCode != http.StatusNotFound || !strings.Contains(string(raw), "ROBIN_CONVERSATION_JOB_NOT_FOUND") {
		t.Errorf("缺失任务响应错误: %d %s", resMissing.StatusCode, raw)
	}
	preview, err := env.svc.Preview(context.Background(), directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	job, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 4*time.Second)
}

// ---------------------------------------------------------------------------
// 7) 模拟适配器契约层：缺页、身份变化、跨账号同 ID、审计脱敏
// ---------------------------------------------------------------------------

func TestSimulatedContractLayerPartialListAndIdentity(t *testing.T) {
	mock := geminihistory.NewMockAdapter()
	personal := geminihistory.AccountPersonal
	if err := mock.RegisterAccount("acc_demo_a", "sub_demo_a", personal); err != nil {
		t.Fatalf("RegisterAccount: %v", err)
	}
	identity := geminihistory.AccountIdentity{LocalAccountID: "acc_demo_a", Subject: "sub_demo_a", Kind: personal, VerifiedAt: directAlignedUTC}
	page := func(token string, ids ...string) geminihistory.ListPage {
		items := make([]geminihistory.ConversationMeta, 0, len(ids))
		for _, id := range ids {
			items = append(items, geminihistory.ConversationMeta{ID: id, Origin: geminihistory.OriginGateway, Pinned: geminihistory.TriUnknown, Shared: geminihistory.TriUnknown})
		}
		return geminihistory.ListPage{
			Account: identity, ListingID: "listing_demo", Items: items, NextPageToken: token,
			Integrity: geminihistory.IntegrityComplete, ObservedAt: directAlignedUTC,
		}
	}
	if err := mock.SetListScript("acc_demo_a", "sub_demo_a", "listing_demo",
		geminihistory.ListResponse{Page: page("", "conv_page_one")},
		geminihistory.ListResponse{Err: geminihistory.NewError(geminihistory.ErrIncompletePage, "synthetic missing page", 0)},
	); err != nil {
		t.Fatalf("SetListScript: %v", err)
	}
	first, err := mock.List(context.Background(), geminihistory.ListRequest{
		Account: geminihistory.AccountRef{LocalAccountID: "acc_demo_a", ExpectedSubject: "sub_demo_a"}, ListingID: "listing_demo",
	})
	if err != nil {
		t.Fatalf("List first page: %v", err)
	}
	if len(first.Items) != 1 || first.Items[0].ID != "conv_page_one" || first.NextPageToken == "" {
		t.Fatalf("第一页内容错误: %+v", first)
	}
	_, err = mock.List(context.Background(), geminihistory.ListRequest{
		Account: geminihistory.AccountRef{LocalAccountID: "acc_demo_a", ExpectedSubject: "sub_demo_a"}, ListingID: "listing_demo", PageToken: first.NextPageToken,
	})
	var adapterErr geminihistory.AdapterError
	if !errors.As(err, &adapterErr) || adapterErr.Kind() != geminihistory.ErrIncompletePage {
		t.Fatalf("缺页应返回 incomplete_page，实际 %v", err)
	}
	if mock.DeleteCalls() != 0 {
		t.Errorf("缺页预览不得触发删除: %d", mock.DeleteCalls())
	}

	changedIdentity := identity
	changedIdentity.Subject = "sub_changed"
	if err := mock.SetListScript("acc_demo_a", "sub_demo_a", "listing_identity",
		geminihistory.ListResponse{Page: geminihistory.ListPage{
			Account: changedIdentity, ListingID: "listing_identity",
			Items:     []geminihistory.ConversationMeta{{ID: "conv_x", Origin: geminihistory.OriginGateway, Pinned: geminihistory.TriUnknown, Shared: geminihistory.TriUnknown}},
			Integrity: geminihistory.IntegrityComplete, ObservedAt: directAlignedUTC,
		}},
	); err != nil {
		t.Fatalf("SetListScript identity: %v", err)
	}
	_, err = mock.List(context.Background(), geminihistory.ListRequest{
		Account: geminihistory.AccountRef{LocalAccountID: "acc_demo_a", ExpectedSubject: "sub_demo_a"}, ListingID: "listing_identity",
	})
	if !errors.As(err, &adapterErr) || adapterErr.Kind() != geminihistory.ErrIdentityMismatch {
		t.Fatalf("身份变化应返回 identity_mismatch，实际 %v", err)
	}
	if _, err := mock.Capabilities(context.Background(), geminihistory.AccountRef{LocalAccountID: "acc_demo_a", ExpectedSubject: "sub_demo_a"}); !errors.As(err, &adapterErr) || adapterErr.Kind() != geminihistory.ErrIdentityMismatch {
		t.Fatalf("身份不匹配后账号必须停止处理，实际 %v", err)
	}
	caps, err := mock.Capabilities(context.Background(), geminihistory.AccountRef{LocalAccountID: "acc_demo_b", ExpectedSubject: "sub_demo_b"})
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if caps.Enumerate.State != geminihistory.SupportUnsupported || caps.FullClean.State != geminihistory.SupportUnsupported {
		t.Errorf("模拟器能力不得宣称支持: %+v", caps)
	}
	if caps.OfficialManageURL != geminihistory.OfficialHistoryManageURL || caps.OfficialHelpURL != geminihistory.OfficialHistoryHelpURL || caps.OfficialPublicLinksURL != geminihistory.OfficialPublicLinksManageURL {
		t.Errorf("模拟器官方链接错误: %+v", caps)
	}
	if mock.DeleteCalls() != 0 {
		t.Errorf("模拟器契约层不得产生删除: %d", mock.DeleteCalls())
	}
}

func TestAuditEventsAreSanitized(t *testing.T) {
	env, req, _ := seedFixtureEnvironment(t)
	ctx := context.Background()
	preview, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	for _, candidate := range preview.Candidates {
		dreq := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
		env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID,
			gwyResponse{result: confirmedResult(dreq)})
	}
	job, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 4*time.Second)
	if _, err := env.svc.Cancel(ctx, directAdmin, job.JobID); err != nil {
		t.Fatalf("Cancel terminal: %v", err)
	}
	events, err := env.svc.AuditEvents(ctx)
	if err != nil {
		t.Fatalf("AuditEvents: %v", err)
	}
	if len(events) == 0 {
		t.Fatal("缺少审计事件")
	}
	allowedKeys := map[string]bool{
		"event_id": true, "job_id": true, "principal_id": true, "mode": true, "account_id": true,
		"conversation_id": true, "action": true, "attempt": true, "result": true, "error_class": true,
		"at": true, "listing_version": true,
	}
	forbiddenSubstrings := []string{
		"synthetic-secret", "refresh_token", "access_token", "ya29.", "password", "cookie", "prompt", "title",
	}
	for _, event := range events {
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatalf("Marshal audit: %v", err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatalf("Unmarshal audit: %v", err)
		}
		for key := range fields {
			if !allowedKeys[key] {
				t.Errorf("审计含非契约字段 %q: %s", key, raw)
			}
		}
		lower := strings.ToLower(string(raw))
		for _, needle := range forbiddenSubstrings {
			if strings.Contains(lower, needle) {
				t.Errorf("审计疑似包含敏感内容 %q: %s", needle, raw)
			}
		}
		if strings.Contains(lower, "@") {
			t.Errorf("审计不得包含邮箱: %s", raw)
		}
		if event.EventID == "" || event.Action == "" || event.Mode != ModeGateway || event.At.IsZero() || event.ListingVersion == "" {
			t.Errorf("审计事件字段不完整: %+v", event)
		}
	}
	actions := map[string]int{}
	for _, event := range events {
		actions[event.Action]++
	}
	for _, want := range []string{"preview_created", "job_created", "delete_item"} {
		if actions[want] == 0 {
			t.Errorf("缺少审计动作 %s: %v", want, actions)
		}
	}
	state, err := env.repo.Load(ctx)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	_, _ = json.Marshal(state)
	stateRaw, _ := json.Marshal(state)
	for _, needle := range []string{"synthetic-secret", "synthetic-password", "Bearer ", "ya29."} {
		if strings.Contains(string(stateRaw), needle) {
			t.Errorf("持久化状态包含敏感内容 %q", needle)
		}
	}
	previewJSON, _ := json.Marshal(preview)
	for _, needle := range []string{"synthetic-secret", "synthetic-password", "Bearer ", "ya29.", "@example.com"} {
		if strings.Contains(string(previewJSON), needle) {
			t.Errorf("预览响应包含敏感内容 %q", needle)
		}
	}
}

// ---------- A/G 集成补充：任务列表、generating 保护、审计查询 ----------

func TestListJobsScopedToPrincipalNewestFirstAndAuditReadable(t *testing.T) {
	env, req, _ := seedFixtureEnvironment(t)
	ctx := context.Background()
	for _, account := range []struct{ id, subject string }{{"acc_demo_a", "sub_demo_a"}, {"acc_demo_b", "sub_demo_b"}} {
		track(t, env.svc, account.id, account.subject, "conv_extra_"+account.id, directAlignedUTC.Add(-2*time.Hour))
	}
	preview, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	for _, candidate := range preview.Candidates {
		dreq := DeleteRequest{AccountID: candidate.AccountID, ExpectedSubject: candidate.ExpectedSubject, ConversationID: candidate.ConversationID}
		env.gateway.queue(candidate.AccountID, candidate.ExpectedSubject, candidate.ConversationID, gwyResponse{result: confirmedResult(dreq)})
	}
	job, err := env.svc.CreateJob(ctx, directAdmin, CreateJobRequest{PreviewID: preview.PreviewID, Confirm: confirmFor(preview)}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	job = waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 5*time.Second)
	list, err := env.svc.ListJobs(ctx, directAdmin)
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if len(list) != 1 || list[0].JobID != job.JobID {
		t.Fatalf("管理员任务列表=%+v want job %s", list, job.JobID)
	}
	if list[0].Progress.Total != len(preview.Candidates) || list[0].Progress.Done != len(preview.Candidates) {
		t.Errorf("进度错误：%+v want done/total=%d", list[0].Progress, len(preview.Candidates))
	}
	other, err := env.svc.ListJobs(ctx, directOther)
	if err != nil {
		t.Fatalf("ListJobs other: %v", err)
	}
	if len(other) != 0 {
		t.Errorf("其他管理员不应看到任务：%+v", other)
	}
	if _, err := env.svc.ListJobs(ctx, Principal{}); err == nil {
		t.Errorf("空 Principal 应被拒绝")
	}
	audits, err := env.svc.ListAudits(ctx)
	if err != nil || len(audits) == 0 {
		t.Fatalf("ListAudits=%v err=%v", audits, err)
	}
	found := false
	for _, ev := range audits {
		if ev.JobID == job.JobID && ev.Action == "job_created" {
			found = true
		}
	}
	if !found {
		t.Errorf("审计缺少 job_created: %+v", audits)
	}
}

func TestMarkGeneratingProtectsPreviewAndReleases(t *testing.T) {
	env, req, _ := seedFixtureEnvironment(t)
	ctx := context.Background()
	for _, account := range []struct{ id, subject string }{{"acc_demo_a", "sub_demo_a"}, {"acc_demo_b", "sub_demo_b"}} {
		track(t, env.svc, account.id, account.subject, "conv_extra_"+account.id, directAlignedUTC.Add(-2*time.Hour))
	}
	release := env.svc.MarkGenerating("acc_demo_a", "conv_gateway_idle")
	preview, err := env.svc.Preview(ctx, directAdmin, req)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	for _, item := range preview.Protected {
		if item.AccountID == "acc_demo_a" && item.ConversationID == "conv_gateway_idle" {
			if item.Protection == nil || !item.Protection.Generating {
				t.Errorf("生成中会话保护缺少 generating 标记: %+v", item)
			}
			release()
			release() // 幂等释放
			preview2, err := env.svc.Preview(ctx, directAdmin, req)
			if err != nil {
				t.Fatalf("Preview after release: %v", err)
			}
			for _, c := range preview2.Candidates {
				if c.AccountID == "acc_demo_a" && c.ConversationID == "conv_gateway_idle" {
					return
				}
			}
			t.Fatalf("释放后会话未恢复为候选: %+v", preview2)
		}
	}
	t.Fatalf("生成中的会话未进入 protected: %+v", preview.Protected)
}

func TestResumePausedQueue(t *testing.T) {
	enabled := make(chan struct{}, 1)
	cfg := baseConfig()
	cfg.EnabledFunc = func() bool { return len(enabled) == 0 }
	env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), cfg)
	seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"}, [2]string{"acc_demo_b", "sub_demo_b"})
	for _, conv := range []string{"conv_one", "conv_two", "conv_three"} {
		track(t, env.svc, "acc_demo_a", "sub_demo_a", conv, directAlignedUTC.Add(-time.Hour))
	}
	track(t, env.svc, "acc_demo_b", "sub_demo_b", "conv_b_one", directAlignedUTC.Add(-time.Hour))
	gate := make(chan struct{})
	started := make(chan struct{}, 8)
	env.gateway.onDelete = func(ctx context.Context, req DeleteRequest) (DeleteResult, error, bool) {
		started <- struct{}{}
		<-gate
		result := confirmedResult(req)
		return result, nil, true
	}
	preview, err := env.svc.Preview(context.Background(), directAdmin, PreviewRequest{
		Mode: ModeGateway, AccountIDs: []string{"acc_demo_a", "acc_demo_b"},
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	job, err := env.svc.CreateJob(context.Background(), directAdmin, CreateJobRequest{
		PreviewID: preview.PreviewID, Confirm: confirmFor(preview),
	}, idemKeyA)
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("任务未开始派发")
	}
	enabled <- struct{}{}
	close(gate)
	env.svc.wg.Wait()
	if env.gateway.count() > 2 {
		t.Fatal("dispatch continued after pause")
	}
	<-enabled
	env.svc.ResumeQueue()
	final := waitUntilTerminal(t, env.svc, directAdmin, job.JobID, 4*time.Second)
	if final.State != JobSucceeded || env.gateway.count() != 4 {
		t.Fatalf("resume state=%s calls=%d", final.State, env.gateway.count())
	}
}

func TestAdminConsoleCanManageSchedulerJobsAndIsolationRemains(t *testing.T) {
	ctx := context.Background()
	env := newEnvAt(t, directAlignedUTC, NewMemoryRepository(), newTestProtector(), newScriptedGateway(), baseConfig())
	seedAccounts(t, env.svc, env.clock, [2]string{"acc_demo_a", "sub_demo_a"})
	track(t, env.svc, "acc_demo_a", "sub_demo_a", "conv_sched_1", directAlignedUTC.Add(-2*time.Hour))
	env.gateway.onDelete = func(ctx context.Context, req DeleteRequest) (DeleteResult, error, bool) {
		return DeleteResult{
			AccountID: req.AccountID, ExpectedSubject: req.ExpectedSubject, ConversationID: req.ConversationID,
			Status: DeleteAccepted, Receipt: "rcpt_sched_1", ObservedAt: env.clock.Now(),
		}, nil, true
	}
	sched := Principal{AdminID: "scheduler"}
	admin := Principal{AdminID: "admin_console"}
	other := Principal{AdminID: "other_admin"}
	from, to := directAlignedUTC.Add(-24*time.Hour), directAlignedUTC.Add(-time.Hour)
	preview, err := env.svc.Preview(ctx, sched, PreviewRequest{Mode: ModeGateway, AccountIDs: []string{"acc_demo_a"}, From: &from, To: &to})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	job, err := env.svc.CreateJob(ctx, sched, CreateJobRequest{PreviewID: preview.PreviewID, Confirm: confirmFor(preview)}, "sched-admin-access-0001")
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	waitForJob(t, env.svc, admin, job.JobID, func(j Job) bool { return j.State == JobNeedsReview }, 3*time.Second)
	jobs, err := env.svc.ListJobs(ctx, admin)
	if err != nil || len(jobs) != 1 || jobs[0].JobID != job.JobID || jobs[0].PrincipalID != "scheduler" {
		t.Fatalf("admin ListJobs=%+v err=%v", jobs, err)
	}
	otherJobs, err := env.svc.ListJobs(ctx, other)
	if err != nil || len(otherJobs) != 0 {
		t.Fatalf("other admin should not see scheduler jobs: %+v err=%v", otherJobs, err)
	}
	if _, err := env.svc.Job(ctx, other, job.JobID); err == nil {
		t.Fatal("other admin should be forbidden from scheduler job")
	}
	cancelled, err := env.svc.Cancel(ctx, admin, job.JobID)
	if err != nil || cancelled.State != JobCancelled {
		t.Fatalf("admin cancel scheduler job=%+v err=%v", cancelled, err)
	}
}

func TestPruneStateBoundsPreviewsJobsAndIdempotency(t *testing.T) {
	now := directAlignedUTC
	retention := 30 * 24 * time.Hour
	st := newState(now.Add(-40 * 24 * time.Hour))
	// Active job & its referenced preview must survive pruning.
	st.Previews["prev_active"] = Preview{PreviewID: "prev_active", ExpiresAt: now.Add(-48 * time.Hour)}
	st.Jobs["job_active"] = Job{
		JobID: "job_active", PreviewID: "prev_active", PrincipalID: "scheduler",
		State: JobRunning, CreatedAt: now.Add(-40 * 24 * time.Hour), UpdatedAt: now.Add(-40 * 24 * time.Hour),
		Items: []JobItem{{AccountID: "acc_a", ConversationID: "c_run", Dispatched: true}},
	}
	st.Idempotency["scheduler|k_active"] = IdempotencyRecord{Hash: "h", JobID: "job_active"}
	// Expired unreferenced preview past grace period must be pruned.
	st.Previews["prev_old_unref"] = Preview{PreviewID: "prev_old_unref", ExpiresAt: now.Add(-2 * time.Hour)}
	// Recently expired unreferenced preview within grace period stays.
	st.Previews["prev_recent_exp"] = Preview{PreviewID: "prev_recent_exp", ExpiresAt: now.Add(-10 * time.Minute)}
	// Old finished job past retention must be pruned along with its idempotency record.
	st.Jobs["job_old_done"] = Job{
		JobID: "job_old_done", PreviewID: "prev_old_unref", PrincipalID: "scheduler",
		State: JobSucceeded, CreatedAt: now.Add(-35 * 24 * time.Hour), UpdatedAt: now.Add(-35 * 24 * time.Hour),
		Items: []JobItem{{AccountID: "acc_a", ConversationID: "c_old", Result: ResultConfirmed}},
	}
	st.Idempotency["scheduler|k_old"] = IdempotencyRecord{Hash: "h", JobID: "job_old_done"}
	// Fill over maxRetainedJobs routine accepted jobs to confirm cap.
	for i := 0; i < maxRetainedJobs+10; i++ {
		id := "job_r_" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		at := now.Add(-time.Duration(maxRetainedJobs+10-i) * time.Minute)
		st.Jobs[id] = Job{
			JobID: id, PrincipalID: "scheduler", State: JobNeedsReview, CreatedAt: at, UpdatedAt: at,
			Counts: map[string]int{ResultAcceptedUnconfirm: 1},
			Items:  []JobItem{{AccountID: "acc_a", ConversationID: id, Result: ResultAcceptedUnconfirm}},
		}
		st.Idempotency["scheduler|"+id] = IdempotencyRecord{Hash: "h", JobID: id}
	}
	pruneState(&st, now, retention)
	if _, ok := st.Jobs["job_active"]; !ok {
		t.Fatal("active job must not be pruned")
	}
	if _, ok := st.Previews["prev_active"]; !ok {
		t.Fatal("preview referenced by active job must not be pruned")
	}
	if _, ok := st.Previews["prev_old_unref"]; ok {
		t.Fatal("expired unreferenced preview past grace should be pruned")
	}
	if _, ok := st.Previews["prev_recent_exp"]; !ok {
		t.Fatal("recently expired preview within grace should remain")
	}
	if _, ok := st.Jobs["job_old_done"]; ok {
		t.Fatal("job past retention should be pruned")
	}
	if _, ok := st.Idempotency["scheduler|k_old"]; ok {
		t.Fatal("orphan idempotency record should be pruned")
	}
	if len(st.Jobs) != maxRetainedJobs {
		t.Fatalf("retained jobs=%d want %d", len(st.Jobs), maxRetainedJobs)
	}
	if len(st.Idempotency) != len(st.Jobs) {
		t.Fatalf("idempotency=%d should match surviving jobs=%d", len(st.Idempotency), len(st.Jobs))
	}
}

type countingRepo struct {
	inner Repository
	loads int
	saves int
}

func (r *countingRepo) Load(ctx context.Context) (State, error) {
	r.loads++
	return r.inner.Load(ctx)
}

func (r *countingRepo) Save(ctx context.Context, state State) error {
	r.saves++
	return r.inner.Save(ctx, state)
}

func TestObserveGatewayTurnSingleSaveAndMutateSkipsSaveOnCallbackError(t *testing.T) {
	frepo, err := NewFileRepository(filepath.Join(t.TempDir(), "conversations.json"))
	if err != nil {
		t.Fatalf("NewFileRepository: %v", err)
	}
	repo := &countingRepo{inner: frepo}
	clk := newTestClock(directAlignedUTC)
	svc := NewService(repo, newTestProtector(), &scriptedGateway{}, Config{}, clk)
	repo.loads = 0
	repo.saves = 0

	existed, tracked, err := svc.ObserveGatewayTurn(context.Background(), "acc_1", "sub_1", "conv_1", clk.Now(), "not_cached", false)
	if err != nil || existed || !tracked {
		t.Fatalf("first ObserveGatewayTurn existed=%v tracked=%v err=%v", existed, tracked, err)
	}
	if repo.loads != 1 || repo.saves != 1 {
		t.Fatalf("expected 1 load + 1 save for new turn, got loads=%d saves=%d", repo.loads, repo.saves)
	}

	// Continued unknown conversation should skip persistence without writing.
	prevSaves := repo.saves
	existed, tracked, err = svc.ObserveGatewayTurn(context.Background(), "acc_1", "sub_1", "conv_untracked", clk.Now(), "cached", true)
	if err != nil || existed || tracked {
		t.Fatalf("continued untracked existed=%v tracked=%v err=%v", existed, tracked, err)
	}
	if repo.saves != prevSaves {
		t.Fatalf("expected mutate to skip save on errNoWrite, saves went from %d to %d", prevSaves, repo.saves)
	}

	// Non-identity callback error in mutate must not trigger Save.
	prevSaves = repo.saves
	sentinel := errors.New("callback failed")
	if err := svc.mutate(context.Background(), func(state *State) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}
	if repo.saves != prevSaves {
		t.Fatalf("expected mutate not to save on ordinary callback error, saves went from %d to %d", prevSaves, repo.saves)
	}
}

func TestPruneStateCapsOldConfirmedRecordsOnly(t *testing.T) {
	now := directAlignedUTC
	retention := 30 * 24 * time.Hour
	old := now.Add(-60 * 24 * time.Hour)
	recent := now.Add(-2 * 24 * time.Hour)
	st := newState(old)
	for i := 0; i < 10005; i++ {
		cid := fmt.Sprintf("c_old_%05d", i)
		st.Records[recordKey("acc_a", cid)] = Record{
			AccountID:       "acc_a",
			ConversationID:  cid,
			FirstObservedAt: old,
			LastCleanupAt:   timePtr(old.Add(time.Duration(i) * time.Second)),
			CleanupState:    CleanupConfirmed,
		}
	}
	st.Records[recordKey("acc_a", "c_unknown")] = Record{
		AccountID: "acc_a", ConversationID: "c_unknown", FirstObservedAt: old, CleanupState: CleanupUnknown,
	}
	st.Records[recordKey("acc_a", "c_active")] = Record{
		AccountID: "acc_a", ConversationID: "c_active", FirstObservedAt: old, CleanupState: CleanupConfirmed, Active: true,
	}
	st.Records[recordKey("acc_a", "c_referenced")] = Record{
		AccountID: "acc_a", ConversationID: "c_referenced", FirstObservedAt: old, CleanupState: CleanupConfirmed,
	}
	st.Records[recordKey("acc_a", "c_recent")] = Record{
		AccountID: "acc_a", ConversationID: "c_recent", FirstObservedAt: recent, LastCleanupAt: timePtr(recent), CleanupState: CleanupConfirmed,
	}
	st.Jobs["job_ref"] = Job{
		JobID: "job_ref", PrincipalID: "admin", State: JobQueued, CreatedAt: now, UpdatedAt: now,
		Items: []JobItem{{AccountID: "acc_a", ConversationID: "c_referenced"}},
	}
	pruneState(&st, now, retention)
	if len(st.Records) != 10000 {
		t.Fatalf("expected records pruned to 10000, got %d", len(st.Records))
	}
	for _, keep := range []string{"c_unknown", "c_active", "c_referenced", "c_recent"} {
		if _, ok := st.Records[recordKey("acc_a", keep)]; !ok {
			t.Fatalf("protected record %s was unexpectedly pruned", keep)
		}
	}
}
