package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
)

// Never unlink the lock file: all users must lock the same file.
func lockCache(path string) (*os.File, error) {
	f, err := openCacheLock(path)
	if err != nil {
		return nil, fmt.Errorf("cannot lock destination %s (another replication may be running): %w", path, err)
	}
	return f, nil
}

// destinationLockPath is the per-destination lock file, keyed by repository ID
// so every spelling of the destination name lands on the same lock.
func destinationLockPath(cacheDir string, targetID int64) string {
	return filepath.Join(cacheDir, "gh-replicate", "git-v1",
		fmt.Sprintf("%x.lock", sha256.Sum256([]byte(repoIDKey(targetID)))))
}
