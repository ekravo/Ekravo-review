package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// TestListReviewsOmitsFindingsBlob proves the dashboard list reads summary
// columns only. The list rows must carry no findings payload while the
// single-review path still returns it, and the precomputed severity must
// survive the projection so the API can rank reviews.
func TestListReviewsOmitsFindingsBlob(t *testing.T) {
	if strings.Contains(reviewSummaryColumns, "findings_json") {
		t.Fatalf("reviewSummaryColumns still selects findings_json: %s", reviewSummaryColumns)
	}

	s := open(t)
	ctx := context.Background()
	blob := `[{"file":"a.go","line":3,"severity":"high","title":"boom","body":"detail"}]`
	saved := &Review{
		Repo: "o/r", PR: 5, Title: "List projection", HeadSHA: "s5",
		Verdict: "changes", Findings: 1, FindingsJSON: blob, State: "open",
	}
	if err := s.SaveReview(ctx, saved); err != nil {
		t.Fatalf("SaveReview: %v", err)
	}
	if saved.MaxSeverity != "high" {
		t.Fatalf("SaveReview severity = %q, want high", saved.MaxSeverity)
	}

	list, total, err := s.ListReviews(ctx, ReviewFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListReviews: %v", err)
	}
	if total != 1 || len(list) != 1 {
		t.Fatalf("list = %+v total=%d", list, total)
	}
	got := list[0]
	if got.FindingsJSON != "" {
		t.Fatalf("list row carries the findings blob: %q", got.FindingsJSON)
	}
	if got.MaxSeverity != "high" {
		t.Fatalf("list row severity = %q, want high", got.MaxSeverity)
	}
	// The summary projection must still fill every column the dashboard renders.
	if got.Title != "List projection" || got.PR != 5 || got.Repo != "o/r" ||
		got.Verdict != "changes" || got.Findings != 1 || got.State != "open" || got.CreatedAt.IsZero() {
		t.Fatalf("summary row lost columns: %+v", got)
	}

	detail, found, err := s.ReviewByID(ctx, got.ID)
	if err != nil || !found {
		t.Fatalf("ReviewByID = %v, %v", found, err)
	}
	if detail.FindingsJSON != blob {
		t.Fatalf("detail findings = %q, want the stored blob", detail.FindingsJSON)
	}
	if detail.MaxSeverity != "high" {
		t.Fatalf("detail severity = %q, want high", detail.MaxSeverity)
	}
}

// TestMigrationBackfillsMaxSeverity covers upgrades: an older database has
// findings blobs but no severity column, and the dashboard must still rank its
// reviews without reading those blobs again.
func TestMigrationBackfillsMaxSeverity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")

	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
CREATE TABLE reviews (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	repo          TEXT NOT NULL,
	pr            INTEGER NOT NULL,
	head_sha      TEXT NOT NULL,
	review_id     INTEGER NOT NULL DEFAULT 0,
	verdict       TEXT NOT NULL DEFAULT '',
	findings      INTEGER NOT NULL DEFAULT 0,
	findings_json TEXT NOT NULL DEFAULT '',
	model         TEXT NOT NULL DEFAULT '',
	created_at    TEXT NOT NULL
);
INSERT INTO reviews (repo, pr, head_sha, verdict, findings, findings_json, created_at) VALUES
	('o/r', 1, 's1', 'changes', 1, '[{"severity":"critical","title":"t"}]', '2024-01-01T00:00:00Z'),
	('o/r', 2, 's2', 'approve', 0, '', '2024-01-02T00:00:00Z');
`); err != nil {
		raw.Close()
		t.Fatalf("seed old schema: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	list, total, err := s.ListReviews(context.Background(), ReviewFilter{Limit: 10})
	if err != nil {
		t.Fatalf("ListReviews: %v", err)
	}
	if total != 2 || len(list) != 2 {
		t.Fatalf("list = %+v total=%d", list, total)
	}
	byPR := map[int]Review{}
	for _, rv := range list {
		byPR[rv.PR] = rv
	}
	if byPR[1].MaxSeverity != "critical" {
		t.Fatalf("backfilled severity = %q, want critical", byPR[1].MaxSeverity)
	}
	if byPR[2].MaxSeverity != "" {
		t.Fatalf("severity without findings = %q, want empty", byPR[2].MaxSeverity)
	}
}
