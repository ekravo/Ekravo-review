package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestReviewLifecycle(t *testing.T) {
	s := open(t)
	ctx := context.Background()

	ok, err := s.IsReviewed(ctx, "o/r", 1, "sha1")
	if err != nil || ok {
		t.Fatalf("IsReviewed before save = %v, %v", ok, err)
	}

	if err := s.SaveReview(ctx, &Review{
		Repo: "o/r", PR: 1, HeadSHA: "sha1", ReviewID: 22,
		Verdict: "changes", Findings: 2, Model: "m",
	}); err != nil {
		t.Fatalf("SaveReview: %v", err)
	}

	ok, err = s.IsReviewed(ctx, "o/r", 1, "sha1")
	if err != nil || !ok {
		t.Fatalf("IsReviewed after save = %v, %v", ok, err)
	}

	latest, found, err := s.LatestReview(ctx, "o/r", 1)
	if err != nil || !found {
		t.Fatalf("LatestReview = %v, %v", found, err)
	}
	if latest.ReviewID != 22 || latest.Verdict != "changes" || latest.Findings != 2 {
		t.Fatalf("latest = %+v", latest)
	}
}

func TestSaveReviewIsIdempotentPerCommit(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for _, id := range []int64{1, 2} {
		if err := s.SaveReview(ctx, &Review{Repo: "o/r", PR: 1, HeadSHA: "sha", ReviewID: id}); err != nil {
			t.Fatal(err)
		}
	}
	latest, _, err := s.LatestReview(ctx, "o/r", 1)
	if err != nil {
		t.Fatal(err)
	}
	if latest.ReviewID != 2 {
		t.Fatalf("review id = %d, want 2", latest.ReviewID)
	}
}

func TestImportLegacy(t *testing.T) {
	s := open(t)
	path := filepath.Join(t.TempDir(), ".processed_prs.json")
	data := `{"o/r":{"1":"abc","2":"def"},"o/old":[5,6]}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	n, err := s.ImportLegacy(context.Background(), path)
	if err != nil {
		t.Fatalf("ImportLegacy: %v", err)
	}
	if n != 4 {
		t.Fatalf("imported = %d, want 4", n)
	}

	ok, err := s.IsReviewed(context.Background(), "o/r", 1, "abc")
	if err != nil || !ok {
		t.Fatalf("legacy sha not imported: %v, %v", ok, err)
	}
}

// TestImportLegacyRerunPreservesHistory covers the R7 acceptance criterion that
// re-running the legacy migration (e.g. `-migrate` twice) keeps review history.
func TestImportLegacyRerunPreservesHistory(t *testing.T) {
	s := open(t)
	ctx := context.Background()

	// A genuine review already recorded for the same (repo, pr, head_sha) that
	// the legacy file also mentions.
	if err := s.SaveReview(ctx, &Review{
		Repo: "o/r", PR: 1, HeadSHA: "abc", ReviewID: 42,
		Verdict: "changes", Findings: 3, State: "open",
	}); err != nil {
		t.Fatalf("SaveReview: %v", err)
	}

	path := filepath.Join(t.TempDir(), ".processed_prs.json")
	data := `{"o/r":{"1":"abc","2":"def"},"o/old":[5,6]}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}

	// First run inserts only the rows that are genuinely new: PR 2 plus the two
	// list-shaped entries. The existing PR 1 review is left alone.
	if n, err := s.ImportLegacy(ctx, path); err != nil || n != 3 {
		t.Fatalf("first import = %d, %v; want 3", n, err)
	}
	// Second run is a no-op.
	if n, err := s.ImportLegacy(ctx, path); err != nil || n != 0 {
		t.Fatalf("second import = %d, %v; want 0", n, err)
	}

	latest, found, err := s.LatestReview(ctx, "o/r", 1)
	if err != nil || !found {
		t.Fatalf("LatestReview = %v, %v", found, err)
	}
	if latest.ReviewID != 42 || latest.Verdict != "changes" || latest.Findings != 3 {
		t.Fatalf("legacy import overwrote history: %+v", latest)
	}

	var prRows int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM reviews WHERE repo = ? AND pr = ?`, "o/r", 1).Scan(&prRows); err != nil {
		t.Fatal(err)
	}
	if prRows != 1 {
		t.Fatalf("PR 1 has %d rows, want 1 (no legacy placeholder)", prRows)
	}

	for _, want := range []struct {
		repo string
		pr   int
		sha  string
	}{{"o/r", 2, "def"}, {"o/old", 5, ""}, {"o/old", 6, ""}} {
		ok, err := s.IsReviewed(ctx, want.repo, want.pr, want.sha)
		if err != nil || !ok {
			t.Fatalf("legacy row %s#%d@%q missing: %v, %v", want.repo, want.pr, want.sha, ok, err)
		}
	}
}

// TestSetPRStateEmptyIsNoOp covers the R7 acceptance criterion that an empty
// state update cannot wipe a live PR state.
func TestSetPRStateEmptyIsNoOp(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if err := s.SaveReview(ctx, &Review{
		Repo: "o/r", PR: 7, HeadSHA: "sha", Verdict: "approve", State: "open",
	}); err != nil {
		t.Fatalf("SaveReview: %v", err)
	}

	for _, state := range []string{"", "   ", "\t\n"} {
		if err := s.SetPRState(ctx, "o/r", 7, state); err != nil {
			t.Fatalf("SetPRState(%q): %v", state, err)
		}
	}
	if err := s.SetPRState(ctx, "o/r", 7, "bogus"); err == nil {
		t.Fatal("invalid state accepted")
	}

	latest, found, err := s.LatestReview(ctx, "o/r", 7)
	if err != nil || !found {
		t.Fatalf("LatestReview = %v, %v", found, err)
	}
	if latest.State != "open" {
		t.Fatalf("state = %q, want open (empty update must be a no-op)", latest.State)
	}
}

// TestFailedMigrationRollsBack covers the R7 acceptance criterion that a failed
// migration leaves the database unchanged. The pre-existing schema declares an
// uppercase STATE column, so the migration's lowercase ALTER for "state" fails
// after several other columns have already been added inside the transaction;
// the rollback must remove them again.
func TestFailedMigrationRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")

	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`
CREATE TABLE reviews (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	repo       TEXT NOT NULL,
	pr         INTEGER NOT NULL,
	head_sha   TEXT NOT NULL,
	review_id  INTEGER NOT NULL DEFAULT 0,
	verdict    TEXT NOT NULL DEFAULT '',
	findings   INTEGER NOT NULL DEFAULT 0,
	model      TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	STATE      TEXT NOT NULL DEFAULT ''
);
INSERT INTO reviews (repo, pr, head_sha, created_at)
VALUES ('o/r', 1, 's1', '2024-01-01T00:00:00Z');
`); err != nil {
		raw.Close()
		t.Fatalf("seed old schema: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = Open(path)
	if err == nil {
		t.Fatal("Open succeeded on a schema that cannot migrate")
	}
	// The failure must happen on the later "state" ALTER, after earlier columns
	// were already added inside the transaction, so the rollback is meaningful.
	if !strings.Contains(err.Error(), "add column state") {
		t.Fatalf("Open failed for the wrong reason: %v", err)
	}

	raw, err = sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	cols := map[string]bool{}
	rows, err := raw.Query(`PRAGMA table_info(reviews)`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()

	// These are added before the colliding "state" ALTER and must be rolled back.
	for _, name := range []string{"title", "url", "findings_json", "duration_ms", "merged"} {
		if cols[name] {
			t.Fatalf("column %q survived a rolled-back migration", name)
		}
	}

	var count int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM reviews`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("rows = %d, want 1 (seed row must be untouched)", count)
	}
}

// TestLatestReviewForHeadIgnoresRewrittenHistory covers R-11: after a
// force-push the newest row belongs to the discarded branch, so a PR-only
// query returns a review that must not be used as the base for an incremental
// review. The ancestry-aware lookup picks the review whose head is actually an
// ancestor of the new head.
func TestLatestReviewForHeadIgnoresRewrittenHistory(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for _, r := range []*Review{
		{Repo: "o/r", PR: 1, HeadSHA: "base-sha", ReviewID: 1, Verdict: "approve"},
		{Repo: "o/r", PR: 1, HeadSHA: "discarded-head", ReviewID: 2, Verdict: "changes"},
	} {
		if err := s.SaveReview(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	// The force-pushed head descends from base-sha, not from the discarded
	// branch head that is newest by id.
	ancestors := map[string]bool{"base-sha": true, "discarded-head": false}
	got, found, err := s.LatestReviewForHead(ctx, "o/r", 1, "new-head",
		func(sha string) bool { return ancestors[sha] })
	if err != nil || !found {
		t.Fatalf("LatestReviewForHead = %+v, %v, %v", got, found, err)
	}
	if got.HeadSHA != "base-sha" || got.ReviewID != 1 {
		t.Fatalf("force-push selected %+v, want base-sha review", got)
	}

	// An exact head match wins over any older ancestor: this is the forced
	// recheck path for the same commit.
	got, found, err = s.LatestReviewForHead(ctx, "o/r", 1, "discarded-head",
		func(string) bool { return true })
	if err != nil || !found || got.HeadSHA != "discarded-head" {
		t.Fatalf("exact head match = %+v, %v, %v", got, found, err)
	}

	// Without an ancestry oracle only an exact match is trusted, so an
	// unknown head falls back to a full review instead of the newest row.
	if _, found, err := s.LatestReviewForHead(ctx, "o/r", 1, "new-head", nil); err != nil || found {
		t.Fatalf("nil ancestry lookup = found %v, err %v; want no prior", found, err)
	}

	// An empty head keeps the legacy PR-only behaviour.
	got, found, err = s.LatestReviewForHead(ctx, "o/r", 1, "", nil)
	if err != nil || !found || got.HeadSHA != "discarded-head" {
		t.Fatalf("empty head = %+v, %v, %v", got, found, err)
	}
}

// TestReviewMachineJSONRoundTrip keeps the dashboard's status/coverage/machine
// fields backed by what was actually posted, on both list and detail paths.
func TestReviewMachineJSONRoundTrip(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	const machine = `{"schema":1,"pr":4,"repo":"o/r","head_sha":"sha4","status":"incomplete","verdict":"changes","coverage":{"complete":false,"truncated":true,"sections_total":2,"sections_failed":1,"incremental":false,"dropped":0,"inline_posted":0},"findings":[]}`
	if err := s.SaveReview(ctx, &Review{
		Repo: "o/r", PR: 4, HeadSHA: "sha4", Verdict: "changes", MachineJSON: machine,
	}); err != nil {
		t.Fatal(err)
	}

	list, _, err := s.ListReviews(ctx, ReviewFilter{Limit: 10})
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if list[0].MachineJSON != machine {
		t.Fatalf("list machine JSON = %q", list[0].MachineJSON)
	}

	detail, found, err := s.ReviewByID(ctx, list[0].ID)
	if err != nil || !found {
		t.Fatalf("ReviewByID = %v, %v", found, err)
	}
	if detail.MachineJSON != machine {
		t.Fatalf("detail machine JSON = %q", detail.MachineJSON)
	}
}
