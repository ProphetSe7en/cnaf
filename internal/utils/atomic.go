package utils

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// AtomicWriteFile writes data to path via tmp + rename so a SIGKILL / power
// loss / OOM mid-write never leaves a truncated file on disk. Matches the
// pattern already used in auth/auth.go for credentials and sessions.
//
// Uses a random tmp-file suffix so concurrent writers to the same path
// don't clobber each other's intermediate state. Without the suffix, two
// goroutines racing on (e.g.) SetContainerStatus → container_status.json
// could interleave Remove / WriteFile / Rename calls and one would get
// ENOENT on rename. Random suffix makes each write's tmp file unique;
// the last Rename wins deterministically (last-writer-wins, same as any
// concurrent save semantics).
//
// Caller is responsible for any subsequent os.Chown — rename preserves the
// inode's uid/gid from the tmp file, which is whatever umask gave us.
func AtomicWriteFile(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("atomic-write: mkdir %s: %w", dir, err)
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Errorf("atomic-write: random suffix: %w", err)
	}
	tmp := path + "." + hex.EncodeToString(suffix) + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("atomic-write: write tmp %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("atomic-write: rename %s→%s: %w", tmp, path, err)
	}
	return nil
}

// atomicTmpName matches the temp files AtomicWriteFile creates:
// <name>.<16 hex chars>.tmp.
var atomicTmpName = regexp.MustCompile(`\.[0-9a-f]{16}\.tmp$`)

// RemoveStaleAtomicTmp deletes temp files left in dir by writes that were
// interrupted (container killed, disk full). Only files matching the
// AtomicWriteFile pattern and older than minAge are removed, so a write in
// progress is never touched. Returns how many files were removed.
func RemoveStaleAtomicTmp(dir string, minAge time.Duration) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-minAge)
	n := 0
	for _, e := range entries {
		if !e.Type().IsRegular() || !atomicTmpName.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if os.Remove(filepath.Join(dir, e.Name())) == nil {
			n++
		}
	}
	return n
}
