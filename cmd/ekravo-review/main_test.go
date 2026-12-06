package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/store"
	"github.com/ekravo/Ekravo-review/v2/internal/version"
)

// clearConfigEnv removes every environment key Load reads so a developer's
// shell cannot change what these tests exercise.
func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"GITHUB_TOKEN", "GITHUB_APP_ID", "GITHUB_APP_INSTALLATION_ID",
		"GITHUB_APP_PRIVATE_KEY_PATH", "GITHUB_APP_PRIVATE_KEY",
		"GITHUB_REPO", "IGNORE_REPOS", "WEBHOOK_SECRET", "ADDR", "WEBHOOK_PORT",
		"LLM_API_KEY", "LLM_BASE_URL", "LLM_MODELS", "LLM_ALLOWED_HOSTS",
		"WORKERS", "QUEUE_SIZE", "AUTO_MERGE_METHOD", "LLM_CHUNK_CHARS",
		"CONTEXT_MODE", "CONTEXT_FETCH", "CONTEXT_MAX_CHARS", "CONTEXT_RATIO_MAX",
		"CONTEXT_TIMEOUT", "WEB_RESEARCH", "WEB_RESEARCH_MAX_QUERIES",
		"DASHBOARD_ENABLED", "DASHBOARD_TOKEN", "LOG_LEVEL", "LOG_FORMAT",
		"DB_PATH", "STATE_FILE", "POLLER_WATERMARK_FILE", "BOT_TRUSTED_LOGINS",
	} {
		t.Setenv(key, "")
	}
}

func setValidEnv(t *testing.T, dbPath, legacyPath string) {
	t.Helper()
	clearConfigEnv(t)
	t.Setenv("GITHUB_TOKEN", "test-token")
	t.Setenv("GITHUB_REPO", "o/r")
	t.Setenv("LLM_API_KEY", "test-key")
	t.Setenv("DB_PATH", dbPath)
	t.Setenv("STATE_FILE", legacyPath)
}

func TestRunVersionPrintsAndReturns(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"-version"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(-version): %v", err)
	}
	got := stdout.String()
	if !strings.Contains(got, "ekravo-review "+version.Version) {
		t.Fatalf("version output = %q, want the version package values", got)
	}
	if !strings.Contains(got, "commit "+version.Commit) || !strings.Contains(got, "built "+version.Date) {
		t.Fatalf("version output = %q, want commit and build date", got)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want empty", stderr.String())
	}
}

func TestRunCheckAcceptsValidConfig(t *testing.T) {
	setValidEnv(t, filepath.Join(t.TempDir(), "check.db"), "")

	var stdout, stderr bytes.Buffer
	if err := run([]string{"-check"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(-check): %v", err)
	}
	if !strings.Contains(stdout.String(), "configuration valid") {
		t.Fatalf("stdout = %q, want the validation log line", stdout.String())
	}
}

func TestRunCheckReturnsErrorForInvalidConfig(t *testing.T) {
	clearConfigEnv(t)

	var stdout, stderr bytes.Buffer
	err := run([]string{"-check"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("run(-check) with no credentials must return an error, not exit the process")
	}
	if !strings.Contains(err.Error(), "config error") {
		t.Fatalf("err = %v, want a config error", err)
	}
	if !strings.Contains(err.Error(), "GITHUB_TOKEN") {
		t.Fatalf("err = %v, want the missing-credential problem", err)
	}
}

func TestRunRejectsUnknownFlag(t *testing.T) {
	clearConfigEnv(t)

	var stdout, stderr bytes.Buffer
	if err := run([]string{"-not-a-flag"}, &stdout, &stderr); err == nil {
		t.Fatal("run must return a flag parse error")
	}
	if !strings.Contains(stderr.String(), "not-a-flag") {
		t.Fatalf("stderr = %q, want the flag error", stderr.String())
	}
}

func TestRunMigrateImportsLegacyState(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "migrate.db")
	legacyPath := filepath.Join(dir, "legacy.json")
	if err := os.WriteFile(legacyPath, []byte(`{"o/r":{"7":"abc123"}}`), 0o600); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}
	setValidEnv(t, dbPath, legacyPath)

	var stdout, stderr bytes.Buffer
	if err := run([]string{"-migrate"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(-migrate): %v", err)
	}
	if !strings.Contains(stdout.String(), "legacy state imported") || !strings.Contains(stdout.String(), "records=1") {
		t.Fatalf("stdout = %q, want one imported record", stdout.String())
	}

	// run's deferred Close must have released the database: reopening it is
	// the cheapest proof the file is intact and not left half-written.
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen migrated database: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close reopened database: %v", err)
	}
}

type fakeMigrateStore struct {
	imported  int
	importErr error
	closed    bool
}

func (f *fakeMigrateStore) ImportLegacy(context.Context, string) (int, error) {
	return f.imported, f.importErr
}

func (f *fakeMigrateStore) Close() error {
	f.closed = true
	return nil
}

func TestRunMigrateClosesStoreOnImportFailure(t *testing.T) {
	setValidEnv(t, filepath.Join(t.TempDir(), "migrate.db"), "legacy.json")

	original := openMigrateStore
	t.Cleanup(func() { openMigrateStore = original })

	fake := &fakeMigrateStore{importErr: errors.New("legacy import exploded")}
	openMigrateStore = func(string) (migrateStore, error) { return fake, nil }

	var stdout, stderr bytes.Buffer
	err := run([]string{"-migrate"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "legacy import exploded") {
		t.Fatalf("err = %v, want the import failure", err)
	}
	if !fake.closed {
		t.Fatal("run returned without closing the store; deferred cleanup was skipped")
	}
}

func TestRunMigrateReturnsOpenError(t *testing.T) {
	setValidEnv(t, filepath.Join(t.TempDir(), "migrate.db"), "legacy.json")

	original := openMigrateStore
	t.Cleanup(func() { openMigrateStore = original })
	openMigrateStore = func(string) (migrateStore, error) {
		return nil, errors.New("database is unavailable")
	}

	var stdout, stderr bytes.Buffer
	err := run([]string{"-migrate"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "database is unavailable") {
		t.Fatalf("err = %v, want the open failure", err)
	}
}
