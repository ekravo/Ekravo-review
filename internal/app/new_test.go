package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
)

// sqliteJournals returns the journal files SQLite leaves behind while a
// database is open. They are deleted when the last connection closes, so their
// absence is a direct check that a *sql.DB was actually closed rather than
// merely unreferenced.
func sqliteJournals(dbPath string) []string {
	var present []string
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(dbPath + suffix); err == nil {
			present = append(present, dbPath+suffix)
		}
	}
	return present
}

// newTestConfig is a minimal but complete Config for the New tests: no network
// is used, and the database and context cache live in a t.TempDir().
func newTestConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	return &config.Config{
		GitHub: config.GitHub{BaseURL: "https://api.github.com", Token: "test-token"},
		Bot: config.Bot{
			Handle: "owlbot", SkipDrafts: true, MaxFiles: 100, MaxLinesPerFile: 2000,
			Workers: 2, QueueSize: 4, AutoMergeMethod: "merge",
		},
		LLM: config.LLM{
			BaseURL: "https://ekravo.com/v1", APIKey: "test-key", Models: []string{"stub-model"},
			Timeout: time.Second, MaxTokens: 1024, Temperature: 0.1,
			ChunkChars: 120_000, MaxFindings: 25,
		},
		Context: config.Context{Mode: "on", CacheDir: filepath.Join(dir, "context")},
		Store:   config.Store{Path: filepath.Join(dir, "app.db")},
	}
}

// TestNewBuildsContextEngineAndClosesCleanly covers the construction path every
// other test bypasses by building the App struct literal.
func TestNewBuildsContextEngineAndClosesCleanly(t *testing.T) {
	cfg := newTestConfig(t)

	a, err := New(cfg, discardLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	switch {
	case a.gh == nil:
		t.Fatal("New did not build the GitHub client")
	case a.lm == nil:
		t.Fatal("New did not build the LLM client")
	case a.st == nil:
		t.Fatal("New did not open the store")
	case a.context == nil:
		t.Fatal("New did not build the context engine for CONTEXT_MODE=on")
	case a.pool == nil:
		t.Fatal("New did not build the worker pool")
	case a.metrics == nil:
		t.Fatal("New did not build the metrics registry")
	}
	if err := a.st.Ping(context.Background()); err != nil {
		t.Fatalf("store is not usable after New: %v", err)
	}
	if journals := sqliteJournals(cfg.Store.Path); len(journals) == 0 {
		t.Fatalf("New left no SQLite journal files: the close assertion would be vacuous")
	}

	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := a.st.Ping(context.Background()); err == nil {
		t.Fatal("Close left the store handle open")
	}
	if journals := sqliteJournals(cfg.Store.Path); len(journals) != 0 {
		t.Fatalf("Close left the database open: %v still exist", journals)
	}
	// Close must stay idempotent: Run's deferred shutdown and a later Close
	// both call it.
	if err := a.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// TestNewRollsBackStoreWhenContextEngineFails pins the rollback at
// app.go:90-93: if the context engine cannot be built the already-opened store
// must be closed before New returns, or the process leaks the handle.
func TestNewRollsBackStoreWhenContextEngineFails(t *testing.T) {
	cfg := newTestConfig(t)
	// A cache directory underneath a regular file can never be created, so
	// repocontext.OpenCache fails deterministically after the store opened.
	blocker := filepath.Join(filepath.Dir(cfg.Store.Path), "blocker")
	if err := os.WriteFile(blocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	cfg.Context.CacheDir = filepath.Join(blocker, "context")

	a, err := New(cfg, discardLogger())
	if err == nil {
		t.Fatal("New succeeded with an unusable context cache directory")
	}
	if a != nil {
		t.Fatalf("New returned an app alongside the error: %+v", a)
	}
	if !strings.Contains(err.Error(), "context cache") {
		t.Fatalf("error = %q, want the context cache failure", err)
	}
	if _, statErr := os.Stat(cfg.Store.Path); statErr != nil {
		t.Fatalf("store file was never created, so the rollback was not exercised: %v", statErr)
	}
	if journals := sqliteJournals(cfg.Store.Path); len(journals) != 0 {
		t.Fatalf("the rollback skipped st.Close(): %v still exist", journals)
	}
}
