package store

import (
	"context"
	"path/filepath"
	"testing"
)

// findingUpdate is a small helper so the tests read as lifecycle stories rather
// than struct literals.
func findingUpdate(fp, file string, line int, severity, title string) FindingUpdate {
	return FindingUpdate{
		Fingerprint: fp, File: file, Line: line, Severity: severity,
		Category: "bug", Title: title,
	}
}

// TestMigrationCreatesFindingsLifecycleTables pins R-08's storage half: opening
// a database applies the versioned migration and records it exactly once, so a
// later upgrade knows the tables are already there.
func TestMigrationCreatesFindingsLifecycleTables(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "migrate.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()

	var applied int
	var name string
	if err := s.db.QueryRowContext(ctx,
		`SELECT version, name FROM schema_migrations WHERE version = ?`,
		findingsMigrationVersion).Scan(&applied, &name); err != nil {
		t.Fatalf("schema_migrations row: %v", err)
	}
	if applied != findingsMigrationVersion || name != "findings_lifecycle" {
		t.Fatalf("migration row = %d/%q, want %d/findings_lifecycle",
			applied, name, findingsMigrationVersion)
	}

	for _, table := range []string{"findings", "finding_events"} {
		var count int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`,
			table).Scan(&count); err != nil {
			t.Fatalf("inspect %s: %v", table, err)
		}
		if count != 1 {
			t.Fatalf("table %s missing after migration", table)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// Reopening must not re-apply the migration or lose the record.
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	var rows int
	if err := s2.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`,
		findingsMigrationVersion).Scan(&rows); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if rows != 1 {
		t.Fatalf("migration recorded %d times, want 1", rows)
	}
}

// TestFindingStatePersistsAcrossRoundsByFingerprint pins the core R-08 claim: a
// finding keeps one lifecycle row when a later round reports the same defect on
// a shifted line, because identity is the fingerprint, not the line.
func TestFindingStatePersistsAcrossRoundsByFingerprint(t *testing.T) {
	s := open(t)
	ctx := context.Background()

	first, err := s.RecordRound(ctx, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	})
	if err != nil {
		t.Fatalf("RecordRound(sha1): %v", err)
	}
	if len(first.Findings) != 1 || first.Findings[0].Status != FindingOpen {
		t.Fatalf("first round = %+v", first.Findings)
	}
	if first.Findings[0].Rounds != 1 || first.Findings[0].FirstSeenSHA != "sha1" {
		t.Fatalf("first round bookkeeping = %+v", first.Findings[0])
	}

	// A push shifted the anchor line by 3 and bumped the head SHA.
	second, err := s.RecordRound(ctx, "o/r", 7, "sha2", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 15, "high", "Nil dereference"),
	})
	if err != nil {
		t.Fatalf("RecordRound(sha2): %v", err)
	}
	if len(second.Findings) != 1 {
		t.Fatalf("second round findings = %d, want 1", len(second.Findings))
	}
	st := second.Findings[0]
	if st.ID != first.Findings[0].ID {
		t.Fatalf("finding got a new row: id %d then %d", first.Findings[0].ID, st.ID)
	}
	if st.Line != 15 || st.LastSeenSHA != "sha2" || st.FirstSeenSHA != "sha1" {
		t.Fatalf("state did not follow the round: %+v", st)
	}
	if st.Rounds != 2 {
		t.Fatalf("rounds = %d, want 2", st.Rounds)
	}
	if len(second.Resolved) != 0 {
		t.Fatalf("resolved = %+v, want none while the defect is still reported", second.Resolved)
	}

	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 {
		t.Fatalf("lifecycle rows = %d, want 1", len(states))
	}

	events, err := s.FindingEvents(ctx, "o/r", 7, 0)
	if err != nil {
		t.Fatalf("FindingEvents: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %d, want an opened and a carried entry: %+v", len(events), events)
	}
	if events[1].Kind != EventOpened || events[0].Kind != EventCarried {
		t.Fatalf("event kinds = %s/%s, want opened/carried", events[1].Kind, events[0].Kind)
	}
}

// TestRecordRoundResolvesAndReopens covers the rest of the lifecycle: a round
// that no longer reports a finding resolves it, and a later round that reports
// it again reopens the same row instead of duplicating it.
func TestRecordRoundResolvesAndReopens(t *testing.T) {
	s := open(t)
	ctx := context.Background()

	if _, err := s.RecordRound(ctx, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
		findingUpdate("fp-b", "app/other.go", 4, "medium", "Slow loop"),
	}); err != nil {
		t.Fatalf("RecordRound(sha1): %v", err)
	}

	clean, err := s.RecordRound(ctx, "o/r", 7, "sha2", []FindingUpdate{
		findingUpdate("fp-b", "app/other.go", 4, "medium", "Slow loop"),
	})
	if err != nil {
		t.Fatalf("RecordRound(sha2): %v", err)
	}
	if len(clean.Resolved) != 1 || clean.Resolved[0].Fingerprint != "fp-a" {
		t.Fatalf("resolved = %+v, want fp-a", clean.Resolved)
	}
	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	for _, st := range states {
		if st.Fingerprint == "fp-a" && st.Status != FindingResolved {
			t.Fatalf("fp-a status = %q, want resolved", st.Status)
		}
	}

	again, err := s.RecordRound(ctx, "o/r", 7, "sha3", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	})
	if err != nil {
		t.Fatalf("RecordRound(sha3): %v", err)
	}
	if again.Findings[0].Status != FindingOpen {
		t.Fatalf("reported finding status = %q, want open", again.Findings[0].Status)
	}
	states, err = s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 2 {
		t.Fatalf("lifecycle rows = %d, want 2: a reopen must reuse the row", len(states))
	}
	events, err := s.FindingEvents(ctx, "o/r", 7, 0)
	if err != nil {
		t.Fatalf("FindingEvents: %v", err)
	}
	found := false
	for _, e := range events {
		if e.Fingerprint == "fp-a" && e.Kind == EventReopened {
			found = true
		}
	}
	if !found {
		t.Fatalf("no reopened event recorded: %+v", events)
	}
}

// TestWaiveFindingPersistsWhoAndWhen pins R-12's storage half.
func TestWaiveFindingPersistsWhoAndWhen(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	if _, err := s.RecordRound(ctx, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	}); err != nil {
		t.Fatalf("RecordRound: %v", err)
	}

	state, err := s.WaiveFinding(ctx, "o/r", 7, "fp-a", "maintainer", "accepted risk for now", "sha1")
	if err != nil {
		t.Fatalf("WaiveFinding: %v", err)
	}
	if state.Status != FindingWaived || state.WaivedBy != "maintainer" {
		t.Fatalf("waived state = %+v", state)
	}
	if state.WaiverReason != "accepted risk for now" {
		t.Fatalf("waiver reason = %q", state.WaiverReason)
	}
	if state.WaivedAt.IsZero() {
		t.Fatal("WaivedAt is zero; the waiver must record when it happened")
	}

	waived, err := s.WaivedFingerprints(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("WaivedFingerprints: %v", err)
	}
	if waived["fp-a"] != "maintainer" {
		t.Fatalf("waived map = %+v, want fp-a -> maintainer", waived)
	}

	// A later round that still reports the finding must not clear the waiver.
	round, err := s.RecordRound(ctx, "o/r", 7, "sha2", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	})
	if err != nil {
		t.Fatalf("RecordRound(sha2): %v", err)
	}
	if round.Findings[0].Status != FindingWaived {
		t.Fatalf("status after a re-report = %q, want waived", round.Findings[0].Status)
	}
	if len(round.Resolved) != 0 {
		t.Fatalf("resolved = %+v, want none: a waiver is not a fix", round.Resolved)
	}

	// A round that stops reporting a waived finding must not resolve it either.
	if _, err := s.RecordRound(ctx, "o/r", 7, "sha3", nil); err != nil {
		t.Fatalf("RecordRound(sha3): %v", err)
	}
	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Status != FindingWaived {
		t.Fatalf("states after an empty round = %+v, want the waiver intact", states)
	}

	events, err := s.FindingEvents(ctx, "o/r", 7, 0)
	if err != nil {
		t.Fatalf("FindingEvents: %v", err)
	}
	var waivedEvent *FindingEvent
	for i := range events {
		if events[i].Kind == EventWaived {
			waivedEvent = &events[i]
		}
	}
	if waivedEvent == nil {
		t.Fatalf("no waived event in %+v", events)
	}
	if waivedEvent.Actor != "maintainer" || waivedEvent.Note != "accepted risk for now" {
		t.Fatalf("waived event = %+v", waivedEvent)
	}
}

// TestWaiveFindingCreatesRowForUnrecordedFingerprint covers the upgrade path: a
// database that predates the lifecycle tables can still be told to waive an old
// finding.
func TestWaiveFindingCreatesRowForUnrecordedFingerprint(t *testing.T) {
	s := open(t)
	ctx := context.Background()

	state, err := s.WaiveFinding(ctx, "o/r", 7, "fp-unknown", "maintainer", "", "")
	if err != nil {
		t.Fatalf("WaiveFinding: %v", err)
	}
	if state.Status != FindingWaived || state.WaivedBy != "maintainer" {
		t.Fatalf("state = %+v", state)
	}
	if state.Rounds != 0 {
		t.Fatalf("rounds = %d, want 0 for a waiver no review has observed", state.Rounds)
	}
}

// TestWaiveFindingValidatesInput keeps unusable waivers out of the store.
func TestWaiveFindingValidatesInput(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	cases := map[string]struct {
		repo, fp string
		pr       int
	}{
		"empty fingerprint": {"o/r", "", 7},
		"empty repo":        {"", "fp-a", 7},
		"bad pr":            {"o/r", "fp-a", 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := s.WaiveFinding(ctx, tc.repo, tc.pr, tc.fp, "who", "", ""); err == nil {
				t.Fatal("WaiveFinding accepted invalid input")
			}
		})
	}
}

// TestRecordRoundIsScopedToPullRequest proves the lifecycle record does not mix
// findings of two pull requests in one repository.
func TestRecordRoundIsScopedToPullRequest(t *testing.T) {
	s := open(t)
	ctx := context.Background()

	if _, err := s.RecordRound(ctx, "o/r", 7, "sha1", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	}); err != nil {
		t.Fatalf("RecordRound(pr 7): %v", err)
	}
	other, err := s.RecordRound(ctx, "o/r", 8, "sha9", []FindingUpdate{
		findingUpdate("fp-a", "app/main.go", 12, "high", "Nil dereference"),
	})
	if err != nil {
		t.Fatalf("RecordRound(pr 8): %v", err)
	}
	if len(other.Resolved) != 0 {
		t.Fatalf("pr 8 resolved findings from pr 7: %+v", other.Resolved)
	}
	states, err := s.FindingStates(ctx, "o/r", 7)
	if err != nil {
		t.Fatalf("FindingStates(pr 7): %v", err)
	}
	if len(states) != 1 || states[0].Status != FindingOpen {
		t.Fatalf("pr 7 states = %+v, want one open finding", states)
	}
}
