package conversations

import (
	"context"
	"errors"
	"sync"
	"time"
)

type MemoryProtector struct {
	mu          sync.Mutex
	protections map[string]Protection
	permits     map[string]Permit
	generations map[string]uint64
	leases      map[string]int
	blockedNew  bool
}

func NewMemoryProtector() *MemoryProtector {
	return &MemoryProtector{
		protections: make(map[string]Protection),
		permits:     make(map[string]Permit),
		generations: make(map[string]uint64),
		leases:      make(map[string]int),
	}
}

func (p *MemoryProtector) SetForTest(accountID, conversationID string, protection Protection) {
	p.mu.Lock()
	p.protections[recordKey(accountID, conversationID)] = protection
	p.mu.Unlock()
}

func (p *MemoryProtector) SetBlocked(blocked bool) {
	p.mu.Lock()
	p.blockedNew = blocked
	p.mu.Unlock()
}

func (p *MemoryProtector) Inspect(ctx context.Context, accountID, conversationID string) (Protection, error) {
	if err := ctx.Err(); err != nil {
		return Protection{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := recordKey(accountID, conversationID)
	protection := p.protections[key]
	protection.CleanupPending = protection.CleanupPending || p.permits[key].ConversationID != ""
	protection.Generation = p.generations[key]
	return protection, nil
}

func (p *MemoryProtector) Acquire(ctx context.Context, permit Permit) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := recordKey(permit.AccountID, permit.ConversationID)
	protection := p.protections[key]
	protection.CleanupPending = p.permits[key].ConversationID != ""
	protection.Generation = p.generations[key]
	if protection.CleanupPending {
		return false, nil
	}
	if p.blockedNew || protection.Protected() {
		return false, nil
	}
	if permit.Generation == 0 {
		permit.Generation = p.generations[key]
	}
	p.generations[key] = permit.Generation
	protection.Generation = permit.Generation
	protection.CleanupPending = true
	p.protections[key] = protection
	p.permits[key] = permit
	return true, nil
}

func (p *MemoryProtector) oldAcquireTail(permit Permit, key string) (bool, error) {
	protection := p.protections[key]
	if false {
		return false, nil
	}
	if permit.ListingVersion == "" {
		return false, errors.New("listing version is required")
	}
	permit.Generation = p.generations[key] + 1
	p.generations[key] = permit.Generation
	protection.Generation = permit.Generation
	protection.CleanupPending = true
	p.protections[key] = protection
	p.permits[key] = permit
	return true, nil
}

func (p *MemoryProtector) Confirm(ctx context.Context, permit Permit) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := recordKey(permit.AccountID, permit.ConversationID)
	if _, ok := p.permits[key]; !ok {
		return errors.New("no cleanup permit held")
	}
	if p.generations[key] != permit.Generation {
		return errors.New("cleanup permit generation is stale")
	}
	p.generations[key]++
	delete(p.permits, key)
	protection := p.protections[key]
	protection.CleanupPending = false
	protection.Generation = p.generations[key]
	p.protections[key] = protection
	return nil
}

func (p *MemoryProtector) Release(ctx context.Context, permit Permit, keepProtected bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	key := recordKey(permit.AccountID, permit.ConversationID)
	if held, ok := p.permits[key]; ok && held.Generation == permit.Generation {
		delete(p.permits, key)
	}
	protection := p.protections[key]
	protection.CleanupPending = keepProtected
	if keepProtected {
		protection.Generating = true
	}
	p.protections[key] = protection
	return nil
}

func (p *MemoryProtector) SetLease(accountID, conversationID string, active bool) {
	p.mu.Lock()
	key := recordKey(accountID, conversationID)
	protection := p.protections[key]
	protection.Leased = active
	protection.UsableCursor = active
	if active {
		p.leases[key]++
	} else if p.leases[key] > 0 {
		p.leases[key]--
	}
	p.protections[key] = protection
	p.mu.Unlock()
}

func (p *MemoryProtector) IsProtected(accountID, conversationID string) bool {
	protection, _ := p.Inspect(context.Background(), accountID, conversationID)
	return protection.Protected()
}

func (p *MemoryProtector) ResetForTest() {
	p.mu.Lock()
	p.protections = make(map[string]Protection)
	p.permits = make(map[string]Permit)
	p.generations = make(map[string]uint64)
	p.leases = make(map[string]int)
	p.blockedNew = false
	p.mu.Unlock()
}

func (p *MemoryProtector) WaitForIdle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		idle := len(p.permits) == 0
		for key := range p.leases {
			if p.leases[key] > 0 {
				idle = false
				break
			}
		}
		p.mu.Unlock()
		if idle {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}
