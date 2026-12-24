package conversations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

const maxConversationsFileBytes int64 = 32 << 20

var (
	ErrPersistenceUnhealthy = errors.New("conversation persistence unhealthy")
	ErrRepositoryNotReady   = errors.New("conversation repository not initialized")
)

type MemoryRepository struct {
	mu          sync.RWMutex
	state       State
	initialized bool
	unhealthy   bool
	failSave    func(State) error
}

func NewMemoryRepository() *MemoryRepository {
	return &MemoryRepository{}
}

func (r *MemoryRepository) SetFailureForTest(fn func(State) error) {
	r.mu.Lock()
	r.failSave = fn
	r.mu.Unlock()
}

func (r *MemoryRepository) ensureLocked(now time.Time) {
	if r.initialized {
		return
	}
	r.state = newState(now)
	r.initialized = true
}

func (r *MemoryRepository) Load(ctx context.Context) (State, error) {
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.unhealthy {
		return State{}, ErrPersistenceUnhealthy
	}
	if !r.initialized {
		return newState(time.Now().UTC()), nil
	}
	return r.state.Clone()
}

func (r *MemoryRepository) Save(ctx context.Context, state State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unhealthy {
		return ErrPersistenceUnhealthy
	}
	cloned, err := state.Clone()
	if err != nil {
		r.unhealthy = true
		return ErrPersistenceUnhealthy
	}
	if r.failSave != nil {
		if err := r.failSave(cloned); err != nil {
			return err
		}
	}
	r.state = cloned
	r.initialized = true
	return nil
}

type FileRepository struct {
	mu          sync.RWMutex
	path        string
	initialized bool
	failSave    func(State) error
}

func NewFileRepository(path string) (*FileRepository, error) {
	if path == "" {
		return nil, errors.New("conversation repository path is required")
	}
	return &FileRepository{path: path}, nil
}

func (r *FileRepository) SetFailureForTest(fn func(State) error) {
	r.mu.Lock()
	r.failSave = fn
	r.mu.Unlock()
}

func (r *FileRepository) Load(ctx context.Context) (State, error) {
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	raw, err := readBoundedConversationFile(r.path, maxConversationsFileBytes)
	if errors.Is(err, os.ErrNotExist) {
		return newState(time.Now().UTC()), nil
	}
	if err != nil {
		return State{}, ErrPersistenceUnhealthy
	}
	var state State
	if err := json.Unmarshal(raw, &state); err != nil {
		return State{}, ErrPersistenceUnhealthy
	}
	if state.SchemaVersion != 1 {
		return State{}, ErrPersistenceUnhealthy
	}
	if state.Accounts == nil {
		state.Accounts = make(map[string]Account)
	}
	if state.Records == nil {
		state.Records = make(map[string]Record)
	}
	if state.Previews == nil {
		state.Previews = make(map[string]Preview)
	}
	if state.Jobs == nil {
		state.Jobs = make(map[string]Job)
	}
	if state.Idempotency == nil {
		state.Idempotency = make(map[string]IdempotencyRecord)
	}
	if state.TrackingSince.IsZero() {
		state.TrackingComplete = false
	}
	return state, nil
}

func (r *FileRepository) Save(ctx context.Context, state State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failSave != nil {
		if err := r.failSave(state); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(state)
	if err != nil || int64(len(raw)) > maxConversationsFileBytes {
		return ErrPersistenceUnhealthy
	}
	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return ErrPersistenceUnhealthy
	}
	tmp, err := os.CreateTemp(dir, ".conversations-*.tmp")
	if err != nil {
		return ErrPersistenceUnhealthy
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			cleanup()
			return ErrPersistenceUnhealthy
		}
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return ErrPersistenceUnhealthy
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return ErrPersistenceUnhealthy
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return ErrPersistenceUnhealthy
	}
	if err := os.Rename(tmpName, r.path); err != nil {
		_ = os.Remove(tmpName)
		return ErrPersistenceUnhealthy
	}
	_ = syncConversationDir(dir)
	r.initialized = true
	return nil
}

func readBoundedConversationFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > maxBytes {
		return nil, ErrPersistenceUnhealthy
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, ErrPersistenceUnhealthy
	}
	return raw, nil
}

func syncConversationDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

type forgetfulRepository struct {
	mu    sync.Mutex
	state State
}

func NewTransientRepository(initial State) Repository {
	return &forgetfulRepository{state: initial}
}

func (r *forgetfulRepository) Load(ctx context.Context) (State, error) {
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.state.Clone()
}

func (r *forgetfulRepository) Save(ctx context.Context, state State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cloned, err := state.Clone()
	if err != nil {
		return ErrPersistenceUnhealthy
	}
	r.state = cloned
	return nil
}

func NewStateForTest(now time.Time) State {
	return newState(now)
}

func stateSummary(state State) string {
	return fmt.Sprintf("records=%d previews=%d jobs=%d", len(state.Records), len(state.Previews), len(state.Jobs))
}
