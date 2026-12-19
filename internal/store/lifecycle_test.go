package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// saveReviewForLifecycle stores one review row and returns it with its id.
func saveReviewForLifecycle(t *testing.T, s *Store, repo string, pr int, sha string) *Review {
	t.Helper()
	rv := &Review{Repo: repo, PR: pr, HeadSHA: sha, Verdict: "changes"}
	if err := s.SaveReview(context.Background(), rv); err != nil {
		t.Fatalf("SaveReview(%s): %v", sha, err)
	}
	if rv.ID <= 0 {
		t.Fatalf("SaveReview did not populate the review id")
	}
	return rv
}

// TestSaveReviewFindingsKeepsOtherFindingsWhenOneFails pins R8a's central
// guarantee: findings are written independently, so one rejected row cannot
// discard the rest of the round.
func TestSaveReviewFindingsKeepsOtherFindingsWhenOneFails(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	rv := saveReviewForLifecycle(t, s, "o/r", 7, "sha1")

	bad := findingUpdate(strings.Repeat("x", 300), "app/bad.go", 1, "high", "Too long")
	res, err := s.SaveReviewFindings(ctx, rv.ID, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-good-1", "app/a.go", 10, "high", "First"),
		bad,
		findingUpdate("fp-good-2", "app/b.go", 20, "medium", "Second"),
	})
	if err == nil {
		t.Fatal("SaveReviewFindings accepted a finding the schema rejects")
	}
	if res == nil || len(res.Findings) != 2 {
		t.Fatalf("round result = %+v, want the two usable findings", res)
	}

	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 2 {
		t.Fatalf("persisted findings = %d, want 2: one bad row must not drop the rest", len(states))
	}
	for _, st := range states {
		if st.Fingerprint == bad.Fingerprint {
			t.Fatalf("the rejected finding was persisted: %+v", st)
		}
	}
}

// TestSaveReviewFindingsIsIdempotentOnRetry proves a webhook retry of the same
// review does not duplicate rows, rounds, or events.
func TestSaveReviewFindingsIsIdempotentOnRetry(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	rv := saveReviewForLifecycle(t, s, "o/r", 7, "sha1")
	updates := []FindingUpdate{findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference")}

	for i := 0; i < 2; i++ {
		if _, err := s.SaveReviewFindings(ctx, rv.ID, "o/r", 7, "sha1", updates); err != nil {
			t.Fatalf("SaveReviewFindings attempt %d: %v", i+1, err)
		}
	}

	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Rounds != 1 {
		t.Fatalf("states after a retry = %+v, want one row with one round", states)
	}
	events, err := s.ReviewEvents(ctx, rv.ID, 0)
	if err != nil {
		t.Fatalf("ReviewEvents: %v", err)
	}
	if len(events) != 1 || events[0].Type != EventReviewFindingCreated {
		t.Fatalf("events after a retry = %+v, want one finding_created", events)
	}
	legacy, err := s.FindingEvents(ctx, "o/r", 7, 0)
	if err != nil {
		t.Fatalf("FindingEvents: %v", err)
	}
	if len(legacy) != 1 {
		t.Fatalf("legacy finding events = %d, want 1", len(legacy))
	}
}

// TestSaveReviewFindingsUpdatesRepeatedFingerprint pins carry-forward: the same
// fingerprint in a later review updates the row instead of creating a second.
func TestSaveReviewFindingsUpdatesRepeatedFingerprint(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	first := saveReviewForLifecycle(t, s, "o/r", 7, "sha1")
	if _, err := s.SaveReviewFindings(ctx, first.ID, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	}); err != nil {
		t.Fatalf("SaveReviewFindings(first): %v", err)
	}

	second := saveReviewForLifecycle(t, s, "o/r", 7, "sha2")
	if _, err := s.SaveReviewFindings(ctx, second.ID, "o/r", 7, "sha2", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 15, "high", "Nil dereference"),
	}); err != nil {
		t.Fatalf("SaveReviewFindings(second): %v", err)
	}

	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 {
		t.Fatalf("rows = %d, want 1: a repeated fingerprint must update, not duplicate", len(states))
	}
	st := states[0]
	if st.Line != 15 || st.Rounds != 2 {
		t.Fatalf("state = %+v, want line 15 after 2 rounds", st)
	}
	if st.FirstSeenReviewID != first.ID || st.LastSeenReviewID != second.ID {
		t.Fatalf("review links = %d/%d, want %d/%d",
			st.FirstSeenReviewID, st.LastSeenReviewID, first.ID, second.ID)
	}

	events, err := s.ReviewEvents(ctx, second.ID, 0)
	if err != nil {
		t.Fatalf("ReviewEvents: %v", err)
	}
	if len(events) != 1 || events[0].Type != EventReviewFindingUpdated {
		t.Fatalf("second review events = %+v, want one finding_updated", events)
	}
}

// TestSaveReviewFindingsResolvesDisappearedFingerprint proves a finding absent
// from the next review for the same PR becomes resolved.
func TestSaveReviewFindingsResolvesDisappearedFingerprint(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	first := saveReviewForLifecycle(t, s, "o/r", 7, "sha1")
	if _, err := s.SaveReviewFindings(ctx, first.ID, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	}); err != nil {
		t.Fatalf("SaveReviewFindings(first): %v", err)
	}

	second := saveReviewForLifecycle(t, s, "o/r", 7, "sha2")
	res, err := s.SaveReviewFindings(ctx, second.ID, "o/r", 7, "sha2", nil)
	if err != nil {
		t.Fatalf("SaveReviewFindings(second): %v", err)
	}
	if len(res.Resolved) != 1 || res.Resolved[0].Fingerprint != "fp-a" {
		t.Fatalf("resolved = %+v, want fp-a", res.Resolved)
	}

	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Status != FindingResolved {
		t.Fatalf("states = %+v, want one resolved row", states)
	}
	if states[0].ResolvedReviewID != second.ID {
		t.Fatalf("resolved_review_id = %d, want %d", states[0].ResolvedReviewID, second.ID)
	}
	events, err := s.ReviewEvents(ctx, second.ID, 0)
	if err != nil {
		t.Fatalf("ReviewEvents: %v", err)
	}
	if len(events) != 1 || events[0].Type != EventReviewFindingResolved {
		t.Fatalf("events = %+v, want one finding_resolved", events)
	}
}

// TestSaveReviewFindingsDoesNotResolveFromASupersededReview keeps an old review
// retry from rewriting a newer round's lifecycle.
func TestSaveReviewFindingsDoesNotResolveFromASupersededReview(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	first := saveReviewForLifecycle(t, s, "o/r", 7, "sha1")
	if _, err := s.SaveReviewFindings(ctx, first.ID, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	}); err != nil {
		t.Fatalf("SaveReviewFindings(first): %v", err)
	}
	saveReviewForLifecycle(t, s, "o/r", 7, "sha2")

	// Retry the first review after a newer one exists: it must not resolve the
	// finding the newer review still reports.
	if _, err := s.SaveReviewFindings(ctx, first.ID, "o/r", 7, "sha1", nil); err != nil {
		t.Fatalf("SaveReviewFindings(retry): %v", err)
	}
	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Status != FindingOpen {
		t.Fatalf("states = %+v, want the finding left open", states)
	}
}

// TestActiveWaiverMarksFindingWaived proves a waiver is stored on the finding
// and exposed to the verdict.
func TestActiveWaiverMarksFindingWaived(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	rv := saveReviewForLifecycle(t, s, "o/r", 7, "sha1")
	if _, err := s.SaveReviewFindings(ctx, rv.ID, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	}); err != nil {
		t.Fatalf("SaveReviewFindings: %v", err)
	}

	if _, err := s.CreateWaiver(ctx, Waiver{
		Fingerprint: "fp-a", Reason: "accepted risk", CreatedBy: "maint",
	}); err != nil {
		t.Fatalf("CreateWaiver: %v", err)
	}

	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Status != FindingWaived || states[0].WaivedBy != "maint" {
		t.Fatalf("states = %+v, want one waived row", states)
	}
	waived, err := s.WaivedFingerprints(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("WaivedFingerprints: %v", err)
	}
	if waived["fp-a"] != "maint" {
		t.Fatalf("waived = %+v, want fp-a", waived)
	}
}

// TestExpiredWaiverDoesNotApply proves an expired waiver is ignored: the
// finding stays open and the verdict still sees it as blocking.
func TestExpiredWaiverDoesNotApply(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	rv := saveReviewForLifecycle(t, s, "o/r", 7, "sha1")
	if _, err := s.SaveReviewFindings(ctx, rv.ID, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	}); err != nil {
		t.Fatalf("SaveReviewFindings: %v", err)
	}

	past := time.Now().UTC().Add(-time.Hour)
	if _, err := s.CreateWaiver(ctx, Waiver{
		Fingerprint: "fp-a", Reason: "stale", CreatedBy: "maint", ExpiresAt: &past,
	}); err != nil {
		t.Fatalf("CreateWaiver: %v", err)
	}

	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Status != FindingOpen {
		t.Fatalf("states = %+v, want the finding left open by an expired waiver", states)
	}
	waived, err := s.WaivedFingerprints(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("WaivedFingerprints: %v", err)
	}
	if len(waived) != 0 {
		t.Fatalf("expired waiver still applied: %+v", waived)
	}
	active, err := s.ActiveWaiverFingerprints(ctx)
	if err != nil {
		t.Fatalf("ActiveWaiverFingerprints: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("active waivers = %+v, want none", active)
	}
}

// TestDeleteWaiverReopensFinding proves removing a waiver makes the defect
// blocking again.
func TestDeleteWaiverReopensFinding(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	rv := saveReviewForLifecycle(t, s, "o/r", 7, "sha1")
	if _, err := s.SaveReviewFindings(ctx, rv.ID, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	}); err != nil {
		t.Fatalf("SaveReviewFindings: %v", err)
	}
	if _, err := s.CreateWaiver(ctx, Waiver{Fingerprint: "fp-a", CreatedBy: "maint"}); err != nil {
		t.Fatalf("CreateWaiver: %v", err)
	}
	ok, err := s.DeleteWaiver(ctx, "fp-a")
	if err != nil || !ok {
		t.Fatalf("DeleteWaiver = %v, %v", ok, err)
	}
	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Status != FindingOpen {
		t.Fatalf("states = %+v, want the finding reopened", states)
	}
	if ok, err := s.DeleteWaiver(ctx, "fp-missing"); err != nil || ok {
		t.Fatalf("DeleteWaiver(unknown) = %v, %v, want false, nil", ok, err)
	}
}

// TestFindingsByReviewFiltersByStatus covers the dashboard query behind
// GET /api/reviews/{id}/findings.
func TestFindingsByReviewFiltersByStatus(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	first := saveReviewForLifecycle(t, s, "o/r", 7, "sha1")
	if _, err := s.SaveReviewFindings(ctx, first.ID, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/a.go", 1, "high", "First"),
		findingUpdate("fp-b", "app/b.go", 2, "medium", "Second"),
	}); err != nil {
		t.Fatalf("SaveReviewFindings: %v", err)
	}
	if _, err := s.CreateWaiver(ctx, Waiver{Fingerprint: "fp-b", CreatedBy: "maint"}); err != nil {
		t.Fatalf("CreateWaiver: %v", err)
	}

	all, err := s.FindingsByReview(ctx, first.ID, "")
	if err != nil {
		t.Fatalf("FindingsByReview(all): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("all findings = %d, want 2", len(all))
	}
	waived, err := s.FindingsByReview(ctx, first.ID, "waived")
	if err != nil {
		t.Fatalf("FindingsByReview(waived): %v", err)
	}
	if len(waived) != 1 || waived[0].Fingerprint != "fp-b" {
		t.Fatalf("waived findings = %+v, want fp-b", waived)
	}
	if _, err := s.FindingsByReview(ctx, first.ID, "bogus"); !errors.Is(err, ErrInvalidFindingStatus) {
		t.Fatalf("FindingsByReview(bogus) error = %v, want ErrInvalidFindingStatus", err)
	}
	counts, err := s.FindingCountsByReview(ctx, first.ID)
	if err != nil {
		t.Fatalf("FindingCountsByReview: %v", err)
	}
	if counts["open"] != 1 || counts["waived"] != 1 {
		t.Fatalf("counts = %+v, want one open and one waived", counts)
	}
}

// TestMigrationUpgradesExistingDatabaseInPlace builds a database that only
// carries the R5 schema, then opens it through the store and proves the R8a
// columns and tables were added without losing the existing finding.
func TestMigrationUpgradesExistingDatabaseInPlace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	legacyDDL := `
CREATE TABLE reviews (
	id INTEGER PRIMARY KEY AUTOINCREMENT, repo TEXT NOT NULL, pr INTEGER NOT NULL,
	title TEXT NOT NULL DEFAULT '', url TEXT NOT NULL DEFAULT '', head_sha TEXT NOT NULL,
	review_id INTEGER NOT NULL DEFAULT 0, verdict TEXT NOT NULL DEFAULT '',
	findings INTEGER NOT NULL DEFAULT 0, findings_json TEXT NOT NULL DEFAULT '',
	max_severity TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '',
	duration_ms INTEGER NOT NULL DEFAULT 0, files INTEGER NOT NULL DEFAULT 0,
	additions INTEGER NOT NULL DEFAULT 0, deletions INTEGER NOT NULL DEFAULT 0,
	merged INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL DEFAULT '',
	machine_json TEXT NOT NULL DEFAULT '', prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0, context_files INTEGER NOT NULL DEFAULT 0,
	context_chars INTEGER NOT NULL DEFAULT 0, context_ms INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL, UNIQUE(repo, pr, head_sha)
);
CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL);
` + findingsDDL + `
INSERT INTO schema_migrations (version, name, applied_at) VALUES (1, 'findings_lifecycle', '2026-01-01T00:00:00Z');
INSERT INTO findings (fingerprint, repo, pr, file, line, severity, category, title, status,
	first_seen_sha, last_seen_sha, first_seen_at, last_seen_at, rounds)
VALUES ('fp-old', 'o/r', 7, 'app/main.go', 12, 'high', 'bug', 'Old defect', 'open',
	'sha0', 'sha0', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 1);
`
	if _, err := raw.Exec(legacyDDL); err != nil {
		raw.Close()
		t.Fatalf("build legacy database: %v", err)
	}
	_ = raw.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open upgraded database: %v", err)
	}
	defer s.Close()
	ctx := context.Background()

	var version int
	if err := s.db.QueryRowContext(ctx,
		`SELECT version FROM schema_migrations WHERE version = ?`,
		reviewLifecycleMigrationVersion).Scan(&version); err != nil {
		t.Fatalf("R8a migration not recorded: %v", err)
	}
	for _, table := range []string{"review_events", "waivers"} {
		var count int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatalf("inspect %s: %v", table, err)
		}
		if count != 1 {
			t.Fatalf("table %s missing after upgrade", table)
		}
	}

	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Fingerprint != "fp-old" {
		t.Fatalf("legacy finding lost in upgrade: %+v", states)
	}
	if states[0].Path != "app/main.go" {
		t.Fatalf("path backfill = %q, want app/main.go", states[0].Path)
	}
}

// TestSaveReviewFindingsResolvesAcrossAnEmptyRound covers a review row that
// records no findings. A schema-rejected review saves a Verdict: "error" row and
// an empty diff a Verdict: "skipped" row, so the round after such a row must
// still resolve what the round before it last saw instead of orphaning it open.
func TestSaveReviewFindingsResolvesAcrossAnEmptyRound(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	first := saveReviewForLifecycle(t, s, "o/r", 7, "sha1")
	if _, err := s.SaveReviewFindings(ctx, first.ID, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	}); err != nil {
		t.Fatalf("SaveReviewFindings(first): %v", err)
	}

	// The middle round exists but records nothing: it is neither the round that
	// saw the finding nor the one that reports it gone.
	saveReviewForLifecycle(t, s, "o/r", 7, "sha2")

	third := saveReviewForLifecycle(t, s, "o/r", 7, "sha3")
	res, err := s.SaveReviewFindings(ctx, third.ID, "o/r", 7, "sha3", nil)
	if err != nil {
		t.Fatalf("SaveReviewFindings(third): %v", err)
	}
	if len(res.Resolved) != 1 || res.Resolved[0].Fingerprint != "fp-a" {
		t.Fatalf("resolved = %+v, want fp-a", res.Resolved)
	}

	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Status != FindingResolved {
		t.Fatalf("states = %+v, want one resolved row", states)
	}
	if states[0].ResolvedReviewID != third.ID {
		t.Fatalf("resolved_review_id = %d, want %d", states[0].ResolvedReviewID, third.ID)
	}
}
