package store

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestOversizeKeepsLastFile(t *testing.T) {
	path := t.TempDir() + "/state.json"
	s := &Store{filePath: path}
	if err := s.saveStateLocked(&PersistedState{Version: 1}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	err := s.saveStateLocked(&PersistedState{Version: 1, Accounts: map[string]*AccountRecord{"a": {AccessToken: strings.Repeat("a", int(maxStateFileBytes))}}})
	if err == nil {
		t.Fatal("accepted oversized file")
	}
	after, e2 := os.ReadFile(path)
	if e2 != nil || len(before) == 0 || !bytes.Equal(before, after) {
		t.Fatal("lost previous file", e2)
	}
}
