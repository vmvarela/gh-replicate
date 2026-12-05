package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The journal records a staged asset name before uploading it, so a later run
// can prove an asset with that name came from this tool. Content alone cannot
// prove ownership: a user can upload identical bytes under the same name.
type journalEntry struct {
	Staged string `json:"staged"`
}

type assetJournal struct {
	path    string
	entries map[string]journalEntry
	lock    *os.File
}

// repoIDKey is the canonical journal key for a destination repository ID. The
// destination lock hashes the same string, so every spelling of the target
// name shares one journal and one lock.
func repoIDKey(targetID int64) string {
	return fmt.Sprintf("repo-id:%d", targetID)
}

// openJournal opens the journal for a destination repository ID and adopts
// legacy name-keyed journal files whose keys can be computed from legacy.
func openJournal(cacheDir string, targetID int64, legacy ...string) (*assetJournal, error) {
	if cacheDir == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			return nil, fmt.Errorf("locate cache directory: %w", err)
		}
		cacheDir = dir
	}
	dir := filepath.Join(cacheDir, "gh-replicate", "staged-v1")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create journal directory: %w", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(repoIDKey(targetID)))))
	lock, err := openCacheLock(path + ".lock")
	if err != nil {
		return nil, fmt.Errorf("cannot lock journal %s (another replication may be running): %w", path, err)
	}
	j := &assetJournal{path: path, entries: map[string]journalEntry{}, lock: lock}
	data, err := os.ReadFile(path) // #nosec G304 -- cacheDir comes from the caller or os.UserCacheDir; the file name is a SHA-256 hex of repoIDKey, so target cannot add path segments
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		lock.Close() // #nosec G104 -- cleanup on error path; the original error is returned
		return nil, fmt.Errorf("read journal: %w", err)
	default:
		// Only a missing file means "no entries yet"; anything unreadable must
		// stop the run rather than silently forget which assets are ours.
		if err := json.Unmarshal(data, &j.entries); err != nil {
			lock.Close() // #nosec G104 -- cleanup on error path; the original error is returned
			return nil, fmt.Errorf("parse journal %s: %w (remove it to start over)", path, err)
		}
		if j.entries == nil {
			lock.Close() // #nosec G104 -- cleanup on error path; the original error is returned
			return nil, fmt.Errorf("parse journal %s: no entries object (remove it to start over)", path)
		}
		for k, e := range j.entries {
			if k == "" || e.Staged == "" {
				lock.Close() // #nosec G104 -- cleanup on error path; the original error is returned
				return nil, fmt.Errorf("parse journal %s: entry %q has no staged name (remove it to start over)", path, k)
			}
		}
	}
	if err := j.adoptLegacy(dir, legacy); err != nil {
		lock.Close() // #nosec G104 -- cleanup on error path; the original error is returned
		return nil, err
	}
	return j, nil
}

// adoptLegacy merges the legacy name-keyed journal files whose keys the caller
// can compute into the canonical file, under the journal lock already held by
// the caller. A legacy file that cannot be read or parsed is reported and left
// in place: never adopt half-understood ownership proofs, and never fatal for
// residue. Only the given spellings are tried — never a directory scan — so
// legacy keys that cannot be computed remain accepted residue.
func (j *assetJournal) adoptLegacy(dir string, aliases []string) error {
	seen := map[string]bool{}
	found := 0
	for _, alias := range aliases {
		if alias == "" || seen[alias] {
			continue
		}
		seen[alias] = true
		lp := filepath.Join(dir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(alias))))
		if lp == j.path {
			continue
		}
		data, err := os.ReadFile(lp) // #nosec G304 -- the file name is a SHA-256 hex of the alias, so the alias cannot add path segments
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		found++
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: legacy journal %q could not be read; leaving it in place: %v\n", alias, err)
			continue
		}
		var entries map[string]journalEntry
		if err := json.Unmarshal(data, &entries); err != nil || entries == nil {
			fmt.Fprintf(os.Stderr, "Warning: legacy journal %q could not be parsed; leaving it in place: %v\n", alias, err)
			continue
		}
		unusable := false
		for k, e := range entries {
			if k == "" || e.Staged == "" {
				unusable = true
				fmt.Fprintf(os.Stderr, "Warning: legacy journal %q has an entry with no staged name; leaving it in place\n", alias)
				break
			}
		}
		if unusable {
			continue
		}
		// Union-merge: entries already in the canonical file win, because they
		// were written by the current format under this same lock.
		changed := false
		for k, e := range entries {
			if _, ok := j.entries[k]; !ok {
				j.entries[k] = e
				changed = true
			}
		}
		if changed {
			// Save before removing: a crash in between re-adopts idempotently
			// on the next run, because the merge then changes nothing.
			if err := j.save(); err != nil {
				return fmt.Errorf("migrate legacy journal %q: %w", alias, err)
			}
		}
		if err := os.Remove(lp); err != nil && !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "Warning: legacy journal %q could not be removed: %v\n", alias, err)
		}
	}
	if found > 0 {
		fmt.Fprintf(os.Stderr, "Warning: legacy journal files this run cannot identify may remain in %s; they are left untouched\n", dir)
	}
	return nil
}

// prune drops entries whose release no longer exists in the destination.
// Keys that cannot be parsed are kept: never delete an entry we cannot read.
func (j *assetJournal) prune(live map[int64]bool) error {
	dead := false
	for k := range j.entries {
		idText, _, ok := strings.Cut(k, "/")
		if !ok {
			continue
		}
		id, err := strconv.ParseInt(idText, 10, 64)
		if err != nil {
			continue
		}
		if !live[id] {
			delete(j.entries, k)
			dead = true
		}
	}
	if !dead {
		return nil
	}
	return j.save()
}

func (j *assetJournal) Close() error { return j.lock.Close() }

func journalKey(releaseID int64, name string) string {
	return fmt.Sprintf("%d/%s", releaseID, name)
}

func (j *assetJournal) get(releaseID int64, name string) (journalEntry, bool) {
	e, ok := j.entries[journalKey(releaseID, name)]
	return e, ok
}

// provenStaged reports whether any entry records this staged name as ours.
func (j *assetJournal) provenStaged(name string) bool {
	for _, e := range j.entries {
		if e.Staged == name {
			return true
		}
	}
	return false
}

func (j *assetJournal) set(releaseID int64, name string, e journalEntry) error {
	j.entries[journalKey(releaseID, name)] = e
	return j.save()
}

func (j *assetJournal) del(releaseID int64, name string) error {
	if _, ok := j.entries[journalKey(releaseID, name)]; !ok {
		return nil
	}
	delete(j.entries, journalKey(releaseID, name))
	return j.save()
}

// save replaces the journal atomically, so a crash cannot leave it half-written.
func (j *assetJournal) save() error {
	data, err := json.Marshal(j.entries)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(j.path), ".journal-*")
	if err != nil {
		return fmt.Errorf("write journal: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close() // #nosec G104 -- cleanup on error path; the write/sync error is returned
		return fmt.Errorf("write journal: %w", err)
	}
	// Sync before the rename: the entry must survive a crash after the upload
	// it authorises, or the staged copy becomes unprovable.
	if err := tmp.Sync(); err != nil {
		tmp.Close() // #nosec G104 -- cleanup on error path; the write/sync error is returned
		return fmt.Errorf("write journal: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write journal: %w", err)
	}
	if err := os.Rename(tmp.Name(), j.path); err != nil {
		return fmt.Errorf("write journal: %w", err)
	}
	if dir, err := os.Open(filepath.Dir(j.path)); err == nil {
		dir.Sync()  // #nosec G104 -- best-effort directory fsync after a successful rename; unsupported on some platforms
		dir.Close() // #nosec G104 -- closes the read-only directory handle opened for the best-effort fsync; no data is written through it
	}
	return nil
}
