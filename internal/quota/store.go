package quota

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

const maxQuotaSnapshotBytes int64 = 2 << 20

// MemoryStore 是线程安全快照存储，适用于隔离测试和无持久化依赖的嵌入场景。
type MemoryStore struct {
	mu        sync.RWMutex
	snapshots map[string]Snapshot
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{snapshots: make(map[string]Snapshot)}
}

func (s *MemoryStore) Get(accountID string) (Snapshot, bool, error) {
	if !validAccountID(accountID) {
		return Snapshot{}, false, paramError()
	}
	s.mu.RLock()
	snap, ok := s.snapshots[accountID]
	s.mu.RUnlock()
	if !ok {
		return Snapshot{}, false, nil
	}
	return cloneSnapshot(snap), true, nil
}

func (s *MemoryStore) PutCandidate(accountID string, snap Snapshot) error {
	if !validAccountID(accountID) || snap.AccountID != accountID {
		return paramError()
	}
	candidate := cloneSnapshot(snap)
	candidate.Windows = append([]Window(nil), candidate.Windows...)
	if candidate.Windows == nil {
		candidate.Windows = []Window{}
	}
	if _, err := json.Marshal(candidate); err != nil {
		return fmt.Errorf("quota: invalid snapshot candidate: %w", err)
	}
	s.mu.Lock()
	if s.snapshots == nil {
		s.snapshots = make(map[string]Snapshot)
	}
	s.snapshots[accountID] = candidate
	s.mu.Unlock()
	return nil
}

func (s *MemoryStore) Health() Health { return Health{State: "ok"} }

// FileStore 使用每账号独立文件和临时文件原子替换，避免单账号损坏影响其他快照。
type FileStore struct {
	mu              sync.Mutex
	dir             string
	health          Health
	corruptAccounts map[string]bool
}

func OpenFileStore(dir string) (*FileStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("quota: empty snapshot directory")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("quota: resolve snapshot directory: %w", err)
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, fmt.Errorf("quota: create snapshot directory: %w", err)
	}
	return &FileStore{dir: abs, health: Health{State: "ok"}, corruptAccounts: make(map[string]bool)}, nil
}

func (s *FileStore) markAccountDegradedLocked(accountID string) {
	if s.corruptAccounts == nil {
		s.corruptAccounts = make(map[string]bool)
	}
	s.corruptAccounts[accountID] = true
	s.health.State = "degraded"
}

func (s *FileStore) markAccountHealthyLocked(accountID string) {
	delete(s.corruptAccounts, accountID)
	if len(s.corruptAccounts) == 0 {
		s.health.State = "ok"
	} else {
		s.health.State = "degraded"
	}
}

func (s *FileStore) path(accountID string) string {
	digest := sha256.Sum256([]byte(accountID))
	return filepath.Join(s.dir, hex.EncodeToString(digest[:])+".json")
}

func (s *FileStore) Get(accountID string) (Snapshot, bool, error) {
	if !validAccountID(accountID) {
		return Snapshot{}, false, paramError()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := readBoundedQuotaFile(s.path(accountID), maxQuotaSnapshotBytes)
	if errors.Is(err, os.ErrNotExist) {
		s.markAccountHealthyLocked(accountID)
		return Snapshot{}, false, nil
	}
	if err != nil {
		s.markAccountDegradedLocked(accountID)
		return Snapshot{}, false, fmt.Errorf("quota: read account snapshot: %w", err)
	}
	var snap Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		s.markAccountDegradedLocked(accountID)
		return Snapshot{}, false, fmt.Errorf("quota: decode account snapshot: %w", err)
	}
	if snap.AccountID != accountID {
		s.markAccountDegradedLocked(accountID)
		return Snapshot{}, false, fmt.Errorf("quota: account snapshot identity mismatch")
	}
	s.markAccountHealthyLocked(accountID)
	return cloneSnapshot(snap), true, nil
}

func (s *FileStore) PutCandidate(accountID string, snap Snapshot) error {
	if !validAccountID(accountID) || snap.AccountID != accountID {
		return paramError()
	}
	candidate := cloneSnapshot(snap)
	if candidate.Windows == nil {
		candidate.Windows = []Window{}
	}
	raw, err := json.Marshal(candidate)
	if err != nil {
		return fmt.Errorf("quota: encode account snapshot: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if int64(len(raw)) > maxQuotaSnapshotBytes {
		s.markAccountDegradedLocked(accountID)
		return fmt.Errorf("quota: snapshot exceeds %d bytes", maxQuotaSnapshotBytes)
	}
	tmp, err := os.CreateTemp(s.dir, ".quota-*.tmp")
	if err != nil {
		s.markAccountDegradedLocked(accountID)
		return fmt.Errorf("quota: create snapshot candidate: %w", err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		_ = tmp.Close()
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			s.markAccountDegradedLocked(accountID)
			return fmt.Errorf("quota: protect snapshot candidate: %w", err)
		}
	}
	if _, err := tmp.Write(raw); err != nil {
		s.markAccountDegradedLocked(accountID)
		return fmt.Errorf("quota: write snapshot candidate: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		s.markAccountDegradedLocked(accountID)
		return fmt.Errorf("quota: sync snapshot candidate: %w", err)
	}
	if err := tmp.Close(); err != nil {
		s.markAccountDegradedLocked(accountID)
		return fmt.Errorf("quota: close snapshot candidate: %w", err)
	}
	if err := os.Rename(tmpName, s.path(accountID)); err != nil {
		s.markAccountDegradedLocked(accountID)
		return fmt.Errorf("quota: publish snapshot candidate: %w", err)
	}
	_ = syncQuotaDir(s.dir)
	committed = true
	s.markAccountHealthyLocked(accountID)
	return nil
}

func (s *FileStore) Health() Health {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.health
}

func readBoundedQuotaFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	return raw, nil
}

func syncQuotaDir(dir string) error {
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
