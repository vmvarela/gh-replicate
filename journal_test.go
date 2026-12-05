package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func journalPath(cacheDir, key string) string {
	return filepath.Join(cacheDir, "gh-replicate", "staged-v1",
		fmt.Sprintf("%x.json", sha256.Sum256([]byte(key))))
}

// A dry run must not adopt or remove legacy journal files, so it passes no
// aliases to openJournal.
func TestJournalAliasesSkippedOnDryRun(t *testing.T) {
	r := &replicator{}
	got := strings.Join(r.journalAliases("Owner/Repo", "owner/Repo"), ",")
	if want := "Owner/Repo,owner/repo,owner/Repo"; got != want {
		t.Fatalf("aliases %q, want %q", got, want)
	}
	r.dryRun = true
	if got := r.journalAliases("Owner/Repo", "owner/Repo"); len(got) != 0 {
		t.Fatalf("dry-run aliases %v, want none", got)
	}
}

func TestJournalStoresAndClearsEntries(t *testing.T) {
	dir := t.TempDir()
	j, err := openJournal(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := j.get(1, "binary"); ok {
		t.Fatal("new journal already has an entry")
	}
	if err := j.set(1, "binary", journalEntry{Staged: "binary.gh-replicate-00112233"}); err != nil {
		t.Fatal(err)
	}
	j.Close()

	j, err = openJournal(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := j.get(1, "binary")
	if !ok || entry.Staged != "binary.gh-replicate-00112233" {
		t.Fatalf("entry %+v present=%v, want the saved staged name", entry, ok)
	}
	if err := j.del(1, "binary"); err != nil {
		t.Fatal(err)
	}
	j.Close()

	j, err = openJournal(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, ok := j.get(1, "binary"); ok {
		t.Fatal("deleted entry came back")
	}
}

// A journal that cannot be read must stop the run: guessing which staged
// assets are ours is worse than stopping.
func TestJournalRejectsUnusableContent(t *testing.T) {
	for name, content := range map[string]string{
		"empty":          "",
		"null":           "null",
		"corrupt":        "{",
		"missing staged": `{"1/binary":{"staged":""}}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := journalPath(dir, repoIDKey(0))
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := openJournal(dir, 0); err == nil || !strings.Contains(err.Error(), "journal") {
				t.Fatalf("expected a journal error, got %v", err)
			}
		})
	}
}

// Legacy journals keyed by the typed and lowercased target are adopted into
// the canonical ID-keyed file under the journal lock: the union of both is
// saved atomically and the legacy files are removed.
func TestLegacyJournalsAreAdoptedIntoCanonicalFile(t *testing.T) {
	dir := t.TempDir()
	typed := journalPath(dir, "Owner/Repo")
	lower := journalPath(dir, "owner/repo")
	if err := os.MkdirAll(filepath.Dir(typed), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(typed, []byte(`{"1/binary":{"staged":"binary.gh-replicate-00112233"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lower, []byte(`{"2/notes":{"staged":"notes.gh-replicate-44556677"}}`), 0600); err != nil {
		t.Fatal(err)
	}

	j, err := openJournal(dir, 7, "Owner/Repo", "owner/repo", "owner/Repo")
	if err != nil {
		t.Fatal(err)
	}
	e1, ok1 := j.get(1, "binary")
	e2, ok2 := j.get(2, "notes")
	if !ok1 || e1.Staged != "binary.gh-replicate-00112233" {
		t.Fatalf("typed legacy entry not adopted: %+v present=%v", e1, ok1)
	}
	if !ok2 || e2.Staged != "notes.gh-replicate-44556677" {
		t.Fatalf("lowercased legacy entry not adopted: %+v present=%v", e2, ok2)
	}
	j.Close()

	if _, err := os.Stat(typed); !os.IsNotExist(err) {
		t.Fatalf("typed legacy journal survived adoption: %v", err)
	}
	if _, err := os.Stat(lower); !os.IsNotExist(err) {
		t.Fatalf("lowercased legacy journal survived adoption: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(typed), "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0] != journalPath(dir, repoIDKey(7)) {
		t.Fatalf("journal files = %v, want only the canonical one", files)
	}

	// A second run re-reads the same canonical file: adoption is idempotent.
	j, err = openJournal(dir, 7, "Owner/Repo", "owner/repo")
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, ok := j.get(1, "binary"); !ok {
		t.Fatal("adopted entry lost on reopen")
	}
}

// A corrupt legacy file is residue, not a reason to stop: warn, skip the
// adoption, leave the file in place, and keep the canonical entries working.
func TestCorruptLegacyJournalIsSkippedWithWarning(t *testing.T) {
	dir := t.TempDir()
	path := journalPath(dir, "Owner/Repo")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	var j *assetJournal
	var err error
	out := captureStderr(t, func() {
		j, err = openJournal(dir, 7, "Owner/Repo")
		if err != nil {
			t.Errorf("corrupt legacy journal stopped the run: %v", err)
		}
	})
	if err != nil {
		return
	}
	defer j.Close()
	if _, ok := j.get(1, "binary"); ok {
		t.Fatal("corrupt legacy journal was adopted")
	}
	if !strings.Contains(out, "Owner/Repo") || !strings.Contains(out, "legacy journal") {
		t.Fatalf("missing legacy warning in %q", out)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("corrupt legacy journal was removed: %v", err)
	}
}
