package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestLearningsCRUDAndIsolation(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	id, err := s.AddLearning(ctx, "o/r", "internal/**", "Prefer early returns.\nUse errors.Is.", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if id == 0 {
		t.Fatal("zero id")
	}

	list, err := s.ListLearnings(ctx, "o/r", true)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if strings.Contains(list[0].Text, "\n") {
		t.Fatalf("learning text was not normalised: %q", list[0].Text)
	}
	if list[0].PathGlob != "internal/**" || !list[0].Enabled {
		t.Fatalf("learning = %+v", list[0])
	}

	texts, err := s.LearningTexts(ctx, "o/r", []string{"internal/app/app.go"})
	if err != nil || len(texts) != 1 {
		t.Fatalf("texts = %v, %v", texts, err)
	}
	if texts, _ := s.LearningTexts(ctx, "o/r", []string{"docs/readme.md"}); len(texts) != 0 {
		t.Fatalf("glob should not match: %v", texts)
	}
	if err := s.SetLearningEnabled(ctx, "o/r", id, false); err != nil {
		t.Fatal(err)
	}
	texts, _ = s.LearningTexts(ctx, "o/r", []string{"internal/app/app.go"})
	if len(texts) != 0 {
		t.Fatalf("disabled learning injected: %v", texts)
	}

	other, err := s.AddLearning(ctx, "other/r", "", "Different repo", "chat")
	if err != nil || other == id {
		t.Fatalf("other id = %d, %v", other, err)
	}
	if list, _ := s.ListLearnings(ctx, "o/r", true); len(list) != 1 {
		t.Fatalf("repo isolation failed: %+v", list)
	}

	ok, err := s.DeleteLearning(ctx, "o/r", id)
	if err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	if ok, _ := s.DeleteLearning(ctx, "o/r", other); ok {
		t.Fatal("deleted a learning from another repo")
	}
}

func TestUpdateLearningEditsFields(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	id, err := s.AddLearning(ctx, "o/r", "internal/**", "First rule.", "chat")
	if err != nil {
		t.Fatal(err)
	}

	text, glob := "Second rule.", "cmd/**"
	if ok, err := s.UpdateLearning(ctx, "o/r", id, &text, &glob, nil); err != nil || !ok {
		t.Fatalf("update = %v, %v", ok, err)
	}
	list, err := s.ListLearnings(ctx, "o/r", true)
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if list[0].Text != "Second rule." || list[0].PathGlob != "cmd/**" || !list[0].Enabled {
		t.Fatalf("learning = %+v", list[0])
	}

	disabled := false
	if ok, err := s.UpdateLearning(ctx, "o/r", id, nil, nil, &disabled); err != nil || !ok {
		t.Fatalf("disable = %v, %v", ok, err)
	}
	if list, _ := s.ListLearnings(ctx, "o/r", true); list[0].Enabled {
		t.Fatal("learning was not disabled")
	}

	if ok, _ := s.UpdateLearning(ctx, "other/r", id, &text, nil, nil); ok {
		t.Fatal("updated a learning from another repo")
	}
	blank := "   "
	if _, err := s.UpdateLearning(ctx, "o/r", id, &blank, nil, nil); err == nil {
		t.Fatal("blank text accepted")
	}
	if _, err := s.UpdateLearning(ctx, "o/r", id, nil, nil, nil); err == nil {
		t.Fatal("empty update accepted")
	}
}

func TestAddLearningRejectsEmpty(t *testing.T) {
	if _, err := openTestStore(t).AddLearning(context.Background(), "o/r", "", "  ", "chat"); err == nil {
		t.Fatal("empty learning accepted")
	}
}

// TestMatchGlobDoubleStar covers the R7 acceptance criterion that "**" matches
// nested paths.
func TestMatchGlobDoubleStar(t *testing.T) {
	cases := []struct {
		glob string
		path string
		want bool
	}{
		{"internal/**", "internal/a/b.go", true},
		{"internal/**", "internal/app.go", true},
		{"**/README.md", "README.md", true},
		{"**/README.md", "docs/x/README.md", true},
		{"a/**/b.go", "a/b.go", true},
		{"a/**/b.go", "a/x/y/b.go", true},
		{"**", "anything/at/all.go", true},
		{"*.go", "a/b.go", false},
		{"internal/*.go", "internal/a/b.go", false},
		{"internal/*.go", "internal/app.go", true},
	}
	for _, c := range cases {
		if got := matchGlob(c.glob, c.path); got != c.want {
			t.Errorf("matchGlob(%q, %q) = %v, want %v", c.glob, c.path, got, c.want)
		}
	}

	if !matchesAnyGlob("**/README.md", []string{"docs/guide/README.md"}) {
		t.Error("matchesAnyGlob did not match a nested path")
	}
	if matchesAnyGlob("cmd/**", []string{"internal/app.go"}) {
		t.Error("matchesAnyGlob matched an unrelated path")
	}
}

// TestAddLearningDedupesDuplicateText covers the R7 acceptance criterion that
// duplicate learning text is stored once, including when only whitespace
// differs.
func TestAddLearningDedupesDuplicateText(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	first, err := s.AddLearning(ctx, "o/r", "", "Prefer early returns.", "chat")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.AddLearning(ctx, "o/r", "", "  Prefer   early returns. ", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("duplicate returned id %d, want the existing id %d", second, first)
	}

	list, err := s.ListLearnings(ctx, "o/r", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("stored %d learnings, want 1: %+v", len(list), list)
	}

	// A different glob is a distinct rule even when the text matches.
	third, err := s.AddLearning(ctx, "o/r", "internal/**", "Prefer early returns.", "chat")
	if err != nil {
		t.Fatal(err)
	}
	if third == first {
		t.Fatal("different path glob reused the existing row")
	}
}

// TestAddLearningConcurrentDedupe exercises the unique-index dedupe path so two
// concurrent inserts cannot both store the same rule (the old SELECT-then-INSERT
// TOCTOU).
func TestAddLearningConcurrentDedupe(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)

	const workers = 8
	ids := make([]int64, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ids[i], errs[i] = s.AddLearning(ctx, "o/r", "", "Same rule.", "chat")
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
	for i := 1; i < workers; i++ {
		if ids[i] != ids[0] {
			t.Fatalf("worker ids differ: %v", ids)
		}
	}

	list, err := s.ListLearnings(ctx, "o/r", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("concurrent adds stored %d rows, want 1", len(list))
	}
}

// TestLearningsSchemaDedupesLegacyRows ensures the unique index can be added to
// a database that predates it and already contains duplicate rows.
func TestLearningsSchemaDedupesLegacyRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
CREATE TABLE learnings (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	repo       TEXT NOT NULL,
	path_glob  TEXT NOT NULL DEFAULT '',
	text       TEXT NOT NULL,
	source     TEXT NOT NULL DEFAULT 'chat',
	enabled    INTEGER NOT NULL DEFAULT 1,
	hits       INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
INSERT INTO learnings (repo, path_glob, text, created_at) VALUES
	('o/r', '', 'Dup rule.', '2024-01-01T00:00:00Z'),
	('o/r', '', 'Dup rule.', '2024-01-02T00:00:00Z');
`); err != nil {
		raw.Close()
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	list, err := s.ListLearnings(context.Background(), "o/r", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("legacy duplicates were not collapsed: %+v", list)
	}
}
