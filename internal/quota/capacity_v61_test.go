package quota

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestOversizeKeepsLastFile(t *testing.T) {
	s, e := OpenFileStore(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	path := s.path("acct")
	snap := Snapshot{AccountID: "acct"}
	if err := s.PutCandidate("acct", snap); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	snap.Windows = []Window{{Label: strings.Repeat("a", int(maxQuotaSnapshotBytes))}}
	err := s.PutCandidate("acct", snap)
	if err == nil {
		t.Fatal("accepted oversized file")
	}
	after, e2 := os.ReadFile(path)
	if e2 != nil || len(before) == 0 || !bytes.Equal(before, after) {
		t.Fatal("lost previous file", e2)
	}
}
