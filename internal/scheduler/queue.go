package scheduler

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"
)

const (
	DefaultMaxQueuedBytes = 24 * 1024 * 1024
	DefaultMaxSockets     = 128
)

// QueueError 表示准入队列返回的结构化错误，包含 HTTP 状态码与可选重试间隔。
type QueueError struct {
	Code       string
	Status     int
	RetryAfter int
}

func (e *QueueError) Error() string { return e.Code }

// Grant 表示已获取的全局并发与单账号执行许可。
type Grant struct {
	Reservation *Reservation
	QueueWaitMs int64
	releaseFn   func()
	once        sync.Once
}

// Release 释放账号与全局并发槽位并尝试唤醒队列中的等待请求。
func (g *Grant) Release() {
	if g == nil {
		return
	}
	g.once.Do(func() {
		if g.releaseFn != nil {
			g.releaseFn()
		}
	})
}

// QueueSnapshot 暴露准入队列的实时运行指标。
type QueueSnapshot struct {
	Active                    int   `json:"active"`
	MaxConcurrent             int   `json:"max_concurrent"`
	Queued                    int   `json:"queued"`
	QueuedBytes               int64 `json:"queued_bytes"`
	MaxPending                int   `json:"max_pending"`
	QueueWaitMs               int   `json:"queue_wait_ms"`
	TotalQueued               int64 `json:"total_queued"`
	TotalTimedOut             int64 `json:"total_timed_out"`
	TotalRejectedFull         int64 `json:"total_rejected_full"`
	TotalCancelledWhileQueued int64 `json:"total_cancelled_while_queued"`
}

type waiter struct {
	model      string
	hint       string
	rawBytes   int64
	enqueuedAt time.Time
	resCh      chan waiterResult
	settled    bool
	elem       *list.Element
}

type waiterResult struct {
	grant *Grant
	err   error
}

// AdmissionQueue 统一控制全局最大并发与单账号容量，支持按模型避免队头阻塞及客户端断开取消。
type AdmissionQueue struct {
	mu          sync.Mutex
	pool        *AccountPool
	getConfig   func() (maxConcurrent int, queueWaitMs int, maxPending int)
	active      int
	queuedBytes int64
	waiters     *list.List
	closed      bool

	totalQueued       int64
	totalTimedOut     int64
	totalRejectedFull int64
	totalCancelled    int64
}

// NewAdmissionQueue 创建基于账号池容量的请求准入队列。
func NewAdmissionQueue(pool *AccountPool, getConfig func() (maxConcurrent int, queueWaitMs int, maxPending int)) *AdmissionQueue {
	q := &AdmissionQueue{
		pool:      pool,
		getConfig: getConfig,
		waiters:   list.New(),
	}
	pool.SetCapacityCallback(q.Pump)
	return q
}

// Acquire 尝试立即获取执行许可，若暂时繁忙则在 queueWaitMs 时间内排队等待。
func (q *AdmissionQueue) Acquire(ctx context.Context, model, preferredAccountID string, rawBytes int64) (*Grant, error) {
	if rawBytes < 0 {
		rawBytes = 0
	}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil, &QueueError{Code: "ROBIN_SHUTDOWN", Status: 503, RetryAfter: 2}
	}
	if ctx.Err() != nil {
		q.mu.Unlock()
		return nil, &QueueError{Code: "ROBIN_CLIENT_ABORTED", Status: 499}
	}
	if !q.pool.HasEligibleAccount(model) {
		q.mu.Unlock()
		return nil, &QueueError{Code: "ROBIN_POOL_EMPTY", Status: 503}
	}

	maxConc, waitMs, maxPending := q.configLocked()
	// 先推进已有可满足的等待者，保证队列顺序公平。
	q.pumpLocked(maxConc)

	if grant := q.tryDispatchLocked(model, preferredAccountID, maxConc, 0); grant != nil {
		q.mu.Unlock()
		return grant, nil
	}

	if waitMs <= 0 {
		q.mu.Unlock()
		return nil, &QueueError{Code: "ROBIN_POOL_BUSY", Status: 429}
	}
	if q.waiters.Len() >= maxPending || q.active+q.waiters.Len() >= DefaultMaxSockets || q.queuedBytes+rawBytes > DefaultMaxQueuedBytes {
		q.totalRejectedFull++
		q.mu.Unlock()
		return nil, &QueueError{Code: "ROBIN_QUEUE_FULL", Status: 429}
	}

	w := &waiter{
		model:      model,
		hint:       preferredAccountID,
		rawBytes:   rawBytes,
		enqueuedAt: time.Now(),
		resCh:      make(chan waiterResult, 1),
	}
	w.elem = q.waiters.PushBack(w)
	q.queuedBytes += rawBytes
	q.totalQueued++
	q.mu.Unlock()

	timer := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
	defer timer.Stop()

	select {
	case res := <-w.resCh:
		return res.grant, res.err
	case <-ctx.Done():
		q.cancelWaiter(w, true)
		// 防止在取消瞬间刚好收到已分发的许可，及时归还避免槽位泄漏。
		select {
		case res := <-w.resCh:
			if res.grant != nil {
				res.grant.Release()
			}
		default:
		}
		return nil, &QueueError{Code: "ROBIN_CLIENT_ABORTED", Status: 499}
	case <-timer.C:
		if q.cancelWaiter(w, false) {
			return nil, &QueueError{Code: "ROBIN_QUEUE_TIMEOUT", Status: 429}
		}
		select {
		case res := <-w.resCh:
			return res.grant, res.err
		case <-ctx.Done():
			select {
			case res := <-w.resCh:
				if res.grant != nil {
					res.grant.Release()
				}
			default:
			}
			return nil, &QueueError{Code: "ROBIN_CLIENT_ABORTED", Status: 499}
		}
	}
}

func (q *AdmissionQueue) cancelWaiter(w *waiter, byClient bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if w.settled {
		return false
	}
	w.settled = true
	if w.elem != nil {
		q.waiters.Remove(w.elem)
		w.elem = nil
	}
	q.queuedBytes = max(0, q.queuedBytes-w.rawBytes)
	if byClient {
		q.totalCancelled++
	} else {
		q.totalTimedOut++
	}
	return true
}

func (q *AdmissionQueue) configLocked() (int, int, int) {
	maxConc, waitMs, maxPending := q.getConfig()
	if maxConc < 1 {
		maxConc = 12
	}
	if maxPending < 1 {
		maxPending = 16
	}
	if waitMs < 0 {
		waitMs = 0
	}
	return maxConc, waitMs, maxPending
}

func (q *AdmissionQueue) tryDispatchLocked(model, hint string, maxConc int, waitedMs int64) *Grant {
	if q.closed || q.active >= maxConc {
		return nil
	}
	res := q.pool.TryReserve(model, hint, nil)
	if res == nil {
		return nil
	}
	q.active++
	return &Grant{
		Reservation: res,
		QueueWaitMs: waitedMs,
		releaseFn: func() {
			res.Release()
			q.mu.Lock()
			if q.active > 0 {
				q.active--
			}
			mc, _, _ := q.configLocked()
			q.pumpLocked(mc)
			q.mu.Unlock()
		},
	}
}

// Pump 扫描等待队列，为已有可用容量的模型分发执行许可。
func (q *AdmissionQueue) Pump() {
	q.mu.Lock()
	defer q.mu.Unlock()
	maxConc, _, _ := q.configLocked()
	q.pumpLocked(maxConc)
}

func (q *AdmissionQueue) pumpLocked(maxConc int) {
	if q.closed || q.waiters.Len() == 0 {
		return
	}
	for elem := q.waiters.Front(); elem != nil; {
		next := elem.Next()
		w := elem.Value.(*waiter)
		if w.settled {
			elem = next
			continue
		}
		if !q.pool.HasEligibleAccount(w.model) {
			w.settled = true
			q.waiters.Remove(elem)
			w.elem = nil
			q.queuedBytes = max(0, q.queuedBytes-w.rawBytes)
			w.resCh <- waiterResult{err: &QueueError{Code: "ROBIN_POOL_EMPTY", Status: 503}}
			elem = next
			continue
		}
		if q.active >= maxConc {
			break
		}
		waited := time.Since(w.enqueuedAt).Milliseconds()
		grant := q.tryDispatchLocked(w.model, w.hint, maxConc, waited)
		if grant == nil {
			// 目标模型暂满时跳过当前条目，允许后方目标模型空闲的请求先行通过。
			elem = next
			continue
		}
		w.settled = true
		q.waiters.Remove(elem)
		w.elem = nil
		q.queuedBytes = max(0, q.queuedBytes-w.rawBytes)
		w.resCh <- waiterResult{grant: grant}
		elem = next
	}
}

// Close 关闭准入队列并向全部等待中的请求返回 503 停机错误。
func (q *AdmissionQueue) Close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	q.closed = true
	for elem := q.waiters.Front(); elem != nil; {
		next := elem.Next()
		w := elem.Value.(*waiter)
		if !w.settled {
			w.settled = true
			w.resCh <- waiterResult{err: &QueueError{Code: "ROBIN_SHUTDOWN", Status: 503, RetryAfter: 2}}
		}
		q.waiters.Remove(elem)
		elem = next
	}
	q.queuedBytes = 0
}

// Snapshot 返回供管理台展示的队列指标快照。
func (q *AdmissionQueue) Snapshot() QueueSnapshot {
	q.mu.Lock()
	defer q.mu.Unlock()
	maxConc, waitMs, maxPending := q.configLocked()
	return QueueSnapshot{
		Active:                    q.active,
		MaxConcurrent:             maxConc,
		Queued:                    q.waiters.Len(),
		QueuedBytes:               q.queuedBytes,
		MaxPending:                maxPending,
		QueueWaitMs:               waitMs,
		TotalQueued:               q.totalQueued,
		TotalTimedOut:             q.totalTimedOut,
		TotalRejectedFull:         q.totalRejectedFull,
		TotalCancelledWhileQueued: q.totalCancelled,
	}
}

// IsQueueError 判断并解包 *QueueError。
func IsQueueError(err error) (*QueueError, bool) {
	var qe *QueueError
	if errors.As(err, &qe) {
		return qe, true
	}
	return nil, false
}
