package conversations

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestOversizeKeepsLastFile(t *testing.T) {
	path := t.TempDir() + "/conversations.json"
	r, e := NewFileRepository(path)
	if e != nil {
		t.Fatal(e)
	}
	state := newState(time.Now())
	if err := r.Save(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	state.TrackingHealth = strings.Repeat("a", int(maxConversationsFileBytes))
	err := r.Save(context.Background(), state)
	if err == nil {
		t.Fatal("accepted oversized file")
	}
	after, e2 := os.ReadFile(path)
	if e2 != nil || len(before) == 0 || !bytes.Equal(before, after) {
		t.Fatal("lost previous file", e2)
	}
}
