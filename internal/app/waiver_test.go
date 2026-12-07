package app

// End-to-end tests for the R5 findings lifecycle and waiver command. They drive
// the whole ReviewPR pipeline against the stubbed GitHub/LLM pair so a
// regression that drops the waiver step or the lifecycle write is caught.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

// blockingFindingResponse is the model output every test in this file uses: one
// high-severity finding anchored to the added line of changedGoPatch.
const blockingFindingResponse = `{"findings":[{"file":"changed.go","line":2,"severity":"high","category":"bug","confidence":0.9,"title":"Target dereferences nil","detail":"Callers pass nil.","fix":"Guard it."}]}`

// stubFinding is the finding that response produces.
func stubFinding() review.Finding {
	return review.Finding{
		File: "changed.go", Line: 2, Severity: review.High, Category: "bug",
		Title: "Target dereferences nil",
	}
}

// TestReviewPRHonoursStoredWaiver proves R-12 end to end: a waived finding is
// still reported and stored, but the verdict approves and auto-merge proceeds.
func TestReviewPRHonoursStoredWaiver(t *testing.T) {
	f := newReviewFixture(t)
	f.app.cfg.Bot.AutoMerge = true
	f.app.cfg.Bot.AutoApprove = true
	f.lm.responses = []string{blockingFindingResponse}

	ctx := context.Background()
	if _, err := f.app.st.WaiveFinding(ctx, testRepo, testPR,
		stubFinding().Fingerprint(), "maint", "accepted risk", testSHA); err != nil {
		t.Fatalf("WaiveFinding: %v", err)
	}

	if err := f.app.ReviewPR(ctx, testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}

	latest := f.latestReview(t)
	if latest.Verdict != "approve" {
		t.Fatalf("verdict = %q, want approve: a waived finding must not block", latest.Verdict)
	}
	creates, _, _, merges, _ := f.snapshot()
	if len(creates) != 1 {
		t.Fatalf("posted %d reviews, want 1", len(creates))
	}
	if merges != 1 {
		t.Fatalf("merges = %d, want 1: a waiver must not block auto-merge", merges)
	}

	m := machineBlockOf(t, creates[0].Body)
	if m.Status != "pass" {
		t.Fatalf("machine status = %q, want pass", m.Status)
	}
	if m.Waived != 1 || m.BlockingCount != 0 {
		t.Fatalf("waived/blocking = %d/%d, want 1/0", m.Waived, m.BlockingCount)
	}
	if !strings.Contains(creates[0].Body, "_waived") {
		t.Fatalf("summary does not mark the accepted finding:\n%s", creates[0].Body)
	}

	// The waiver must survive the round: the finding is still recorded, still
	// waived, and a later round must not clear it.
	states, err := f.app.st.FindingStates(ctx, testRepo, testPR)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 {
		t.Fatalf("lifecycle rows = %d, want 1", len(states))
	}
	if states[0].Status != store.FindingWaived || states[0].WaivedBy != "maint" {
		t.Fatalf("lifecycle state = %+v, want waived by maint", states[0])
	}
}

// TestReviewPRRecordsFindingLifecycle pins R-08's write half: a review round
// persists one lifecycle row keyed by the finding fingerprint.
func TestReviewPRRecordsFindingLifecycle(t *testing.T) {
	f := newReviewFixture(t)
	f.lm.responses = []string{blockingFindingResponse}

	ctx := context.Background()
	if err := f.app.ReviewPR(ctx, testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}

	states, err := f.app.st.FindingStates(ctx, testRepo, testPR)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 {
		t.Fatalf("lifecycle rows = %d, want 1", len(states))
	}
	st := states[0]
	if st.Fingerprint != stubFinding().Fingerprint() {
		t.Fatalf("fingerprint = %q, want %q", st.Fingerprint, stubFinding().Fingerprint())
	}
	if st.Status != store.FindingOpen || st.Rounds != 1 || st.LastSeenSHA != testSHA {
		t.Fatalf("state = %+v, want one open round at %s", st, testSHA)
	}

	events, err := f.app.st.FindingEvents(ctx, testRepo, testPR, 0)
	if err != nil {
		t.Fatalf("FindingEvents: %v", err)
	}
	if len(events) != 1 || events[0].Kind != store.EventOpened {
		t.Fatalf("events = %+v, want a single opened entry", events)
	}
}

// TestFindingStatePersistsAcrossRoundsByFingerprint drives two real review
// rounds and proves the lifecycle row follows the defect, not the line: the
// second round anchors the same finding three lines lower and still updates the
// one existing row.
func TestFindingStatePersistsAcrossRoundsByFingerprint(t *testing.T) {
	f := newReviewFixture(t)
	f.lm.responses = []string{blockingFindingResponse}

	ctx := context.Background()
	if err := f.app.ReviewPR(ctx, testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR(round 1): %v", err)
	}
	before, err := f.app.st.FindingStates(ctx, testRepo, testPR)
	if err != nil {
		t.Fatalf("FindingStates(round 1): %v", err)
	}
	if len(before) != 1 || before[0].Line != 2 {
		t.Fatalf("round 1 states = %+v", before)
	}

	// Round 2: the file grew by two lines above the finding, so the same defect
	// now anchors to line 4.
	f.gh.mu.Lock()
	f.gh.files = []githubx.ChangedFile{{
		Filename: "changed.go", Status: "modified", Additions: 3,
		Patch: "@@ -1,1 +1,4 @@\n package demo\n+// pad\n+// pad\n+func Use() { Target() }\n",
	}}
	f.gh.mu.Unlock()
	f.lm.responses = []string{`{"findings":[{"file":"changed.go","line":4,"severity":"high","category":"bug","confidence":0.9,"title":"Target dereferences nil","detail":"Callers pass nil.","fix":"Guard it."}]}`}

	if err := f.app.ReviewPR(ctx, testRepo, testPR, true); err != nil {
		t.Fatalf("ReviewPR(round 2): %v", err)
	}

	after, err := f.app.st.FindingStates(ctx, testRepo, testPR)
	if err != nil {
		t.Fatalf("FindingStates(round 2): %v", err)
	}
	if len(after) != 1 {
		t.Fatalf("lifecycle rows = %d, want 1: a line shift must not create a second row", len(after))
	}
	if after[0].ID != before[0].ID {
		t.Fatalf("finding id changed from %d to %d", before[0].ID, after[0].ID)
	}
	if after[0].Line != 4 || after[0].Rounds != 2 {
		t.Fatalf("state after round 2 = %+v, want line 4 and 2 rounds", after[0])
	}
}

// TestWaiveCommandPersistsWaiver covers `@bot waive <id>`: the display id from
// the summary resolves to the stored finding, the waiver records who and when,
// and the user gets a reply.
func TestWaiveCommandPersistsWaiver(t *testing.T) {
	f := newReviewFixture(t)
	f.lm.responses = []string{blockingFindingResponse}

	ctx := context.Background()
	if err := f.app.ReviewPR(ctx, testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	latest := f.latestReview(t)
	stored := parseFindingsJSON(t, latest.FindingsJSON)
	if len(stored) != 1 {
		t.Fatalf("stored findings = %d, want 1", len(stored))
	}

	if err := f.app.handleCommandAs(ctx, testRepo, testPR,
		"waive "+stored[0].ID()+" accepted for this PR", "maint"); err != nil {
		t.Fatalf("waive command: %v", err)
	}

	waived, err := f.app.st.WaivedFingerprints(ctx, testRepo, testPR)
	if err != nil {
		t.Fatalf("WaivedFingerprints: %v", err)
	}
	if waived[stored[0].Fingerprint()] != "maint" {
		t.Fatalf("waived map = %+v, want the finding waived by maint", waived)
	}

	states, err := f.app.st.FindingStates(ctx, testRepo, testPR)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Status != store.FindingWaived {
		t.Fatalf("states = %+v, want one waived row", states)
	}
	if states[0].WaiverReason != "accepted for this PR" {
		t.Fatalf("waiver reason = %q", states[0].WaiverReason)
	}
	if states[0].WaivedAt.IsZero() {
		t.Fatal("waiver did not record when it happened")
	}

	_, _, comments, _, _ := f.snapshot()
	if len(comments) != 1 || !strings.Contains(comments[0], "Waived") {
		t.Fatalf("waive reply = %q", comments)
	}
	if !strings.Contains(comments[0], "maint") {
		t.Fatalf("waive reply does not name who waived it: %q", comments[0])
	}

	events, err := f.app.st.FindingEvents(ctx, testRepo, testPR, 0)
	if err != nil {
		t.Fatalf("FindingEvents: %v", err)
	}
	found := false
	for _, e := range events {
		if e.Kind == store.EventWaived && e.Actor == "maint" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no waived event by maint in %+v", events)
	}
}

// TestWaiveCommandShortPrefixAcceptsUniqueId keeps the documented short-id flow
// working: the first six hex characters of the display id are unambiguous here.
func TestWaiveCommandShortPrefixAcceptsUniqueId(t *testing.T) {
	f := newReviewFixture(t)
	f.lm.responses = []string{blockingFindingResponse}

	ctx := context.Background()
	if err := f.app.ReviewPR(ctx, testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	stored := parseFindingsJSON(t, f.latestReview(t).FindingsJSON)
	if len(stored) != 1 {
		t.Fatalf("stored findings = %d, want 1", len(stored))
	}
	short := stored[0].ID()[:4]

	if err := f.app.HandleCommand(ctx, testRepo, testPR, "waive "+short); err != nil {
		t.Fatalf("waive command: %v", err)
	}
	waived, err := f.app.st.WaivedFingerprints(ctx, testRepo, testPR)
	if err != nil {
		t.Fatalf("WaivedFingerprints: %v", err)
	}
	if _, ok := waived[stored[0].Fingerprint()]; !ok {
		t.Fatalf("prefix %q did not waive the finding: %+v", short, waived)
	}
	// HandleCommand has no sender identity, so the waiver is attributed to
	// "unknown" rather than inventing a login.
	if by := waived[stored[0].Fingerprint()]; by != "unknown" {
		t.Fatalf("waived_by = %q, want unknown", by)
	}
}

// TestWaiveCommandRejectsUnknownFinding makes a typo visible instead of silently
// waiving nothing.
func TestWaiveCommandRejectsUnknownFinding(t *testing.T) {
	f := newReviewFixture(t)
	f.lm.responses = []string{blockingFindingResponse}
	ctx := context.Background()
	if err := f.app.ReviewPR(ctx, testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	before := len(f.latestReview(t).FindingsJSON)

	_, _, _, _, _ = f.snapshot()
	if err := f.app.HandleCommand(ctx, testRepo, testPR, "waive f-doesnotexist"); err != nil {
		t.Fatalf("waive command: %v", err)
	}
	_, _, comments, _, _ := f.snapshot()
	if len(comments) != 1 || !strings.Contains(comments[0], "could not find") {
		t.Fatalf("reply = %q, want a not-found message", comments)
	}
	waived, err := f.app.st.WaivedFingerprints(ctx, testRepo, testPR)
	if err != nil {
		t.Fatalf("WaivedFingerprints: %v", err)
	}
	if len(waived) != 0 {
		t.Fatalf("unknown id waived %+v", waived)
	}
	if after := len(f.latestReview(t).FindingsJSON); after != before {
		t.Fatalf("stored findings changed from %d to %d bytes", before, after)
	}
}

// TestWaiveCommandUsage covers the empty-argument and no-review paths.
func TestWaiveCommandUsage(t *testing.T) {
	f := newReviewFixture(t)
	ctx := context.Background()

	if err := f.app.HandleCommand(ctx, testRepo, testPR, "waive"); err != nil {
		t.Fatalf("waive without args: %v", err)
	}
	_, _, comments, _, _ := f.snapshot()
	if len(comments) != 1 || !strings.Contains(comments[0], "Usage:") {
		t.Fatalf("reply = %q, want usage text", comments)
	}

	if err := f.app.HandleCommand(ctx, testRepo, testPR, "waive f-abc123"); err != nil {
		t.Fatalf("waive without review: %v", err)
	}
	_, _, comments, _, _ = f.snapshot()
	if len(comments) != 2 || !strings.Contains(comments[1], "no stored review") {
		t.Fatalf("reply = %q, want a no-review message", comments)
	}
}

// TestMatchFindingResolvesIdAndFingerprint covers the matcher directly so an
// ambiguous prefix can never waive the wrong finding.
func TestMatchFindingResolvesIdAndFingerprint(t *testing.T) {
	a := review.Finding{File: "a.go", Line: 1, Category: "bug", Title: "One"}
	b := review.Finding{File: "b.go", Line: 2, Category: "bug", Title: "Two"}
	list := []review.Finding{a, b}

	if got, ok := matchFinding(list, strings.ToLower(a.ID())); !ok || got.Fingerprint() != a.Fingerprint() {
		t.Fatalf("display id did not resolve: %v %v", got, ok)
	}
	if got, ok := matchFinding(list, a.Fingerprint()); !ok || got.Fingerprint() != a.Fingerprint() {
		t.Fatalf("fingerprint did not resolve: %v %v", got, ok)
	}
	if _, ok := matchFinding(list, "f-"); ok {
		t.Fatal("an ambiguous prefix must not resolve")
	}
	if _, ok := matchFinding(list, ""); ok {
		t.Fatal("an empty id must not resolve")
	}
}

// parseFindingsJSON decodes a stored findings blob.
func parseFindingsJSON(t *testing.T, raw string) []review.Finding {
	t.Helper()
	if strings.TrimSpace(raw) == "" {
		t.Fatal("stored findings blob is empty")
	}
	var out []review.Finding
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode findings: %v", err)
	}
	return out
}
