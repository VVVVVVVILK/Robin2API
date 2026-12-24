package usage

import (
	"bytes"
	"os"
	"testing"
)

func TestOversizeKeepsLastFile(t *testing.T) {
	before := []byte("old")
	path := t.TempDir() + "/usage.json"
	if err := writeFileAtomic(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	err := writeFileAtomic(path, make([]byte, maxUsageFileBytes+1))
	if err == nil {
		t.Fatal("accepted oversized file")
	}
	after, e2 := os.ReadFile(path)
	if e2 != nil || len(before) == 0 || !bytes.Equal(before, after) {
		t.Fatal("lost previous file", e2)
	}
}
