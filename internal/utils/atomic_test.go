package utils

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRemoveStaleAtomicTmp(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-time.Hour)
	files := map[string]bool{ // name -> should survive
		"update-status.json.0c288a6a5f7153bf.tmp": false,
		"stats.json.ae8ffd5a723df5a2.tmp":         true, // recent: a write may be in progress
		"sequences.json.tmp":                      true, // other naming, not ours
		"notes.abc.tmp":                           true,
		"update-status.json":                      true,
	}
	for name := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0644); err != nil {
			t.Fatal(err)
		}
		if name != "stats.json.ae8ffd5a723df5a2.tmp" {
			_ = os.Chtimes(p, old, old)
		}
	}
	if n := RemoveStaleAtomicTmp(dir, time.Minute); n != 1 {
		t.Fatalf("removed %d, want 1", n)
	}
	for name, keep := range files {
		_, err := os.Stat(filepath.Join(dir, name))
		if exists := err == nil; exists != keep {
			t.Fatalf("%s exists=%v, want %v", name, exists, keep)
		}
	}
}
