package app

// End-to-end tests for R8a: waivers with expiry and the review-scoped
// lifecycle/audit trail. They drive the real ReviewPR pipeline so a regression
// that drops the waiver step or the review-scoped write is caught.

import (
	"context"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

// TestReviewPRHonoursActiveWaiverBeforeTheRound proves a waiver created before
// the finding is observed still approves the review: the verdict consults the
// waivers table, not only the lifecycle rows.
func TestReviewPRHonoursActiveWaiverBeforeTheRound(t *testing.T) {
	f := newReviewFixture(t)
	f.lm.responses = []string{blockingFindingResponse}

	ctx := context.Background()
	if _, err := f.app.st.CreateWaiver(ctx, store.Waiver{
		Fingerprint: stubFinding().Fingerprint(),
		Reason:      "accepted risk",
		CreatedBy:   "maint",
	}); err != nil {
		t.Fatalf("CreateWaiver: %v", err)
	}

	if err := f.app.ReviewPR(ctx, testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	latest := f.latestReview(t)
	if latest.Verdict != "approve" {
		t.Fatalf("verdict = %q, want approve: an active waiver must not block", latest.Verdict)
	}

	states, err := f.app.st.FindingStates(ctx, testRepo, testPR)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Status != store.FindingWaived {
		t.Fatalf("states = %+v, want one waived row", states)
	}
	if states[0].WaivedBy != "maint" {
		t.Fatalf("waived_by = %q, want maint", states[0].WaivedBy)
	}
}

// TestReviewPRExpiredWaiverStillBlocks proves an expired waiver is ignored and
// the finding blocks the review.
func TestReviewPRExpiredWaiverStillBlocks(t *testing.T) {
	f := newReviewFixture(t)
	f.lm.responses = []string{blockingFindingResponse}

	ctx := context.Background()
	past := time.Now().UTC().Add(-time.Minute)
	if _, err := f.app.st.CreateWaiver(ctx, store.Waiver{
		Fingerprint: stubFinding().Fingerprint(),
		Reason:      "stale acceptance",
		CreatedBy:   "maint",
		ExpiresAt:   &past,
	}); err != nil {
		t.Fatalf("CreateWaiver: %v", err)
	}

	if err := f.app.ReviewPR(ctx, testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	latest := f.latestReview(t)
	if latest.Verdict != "changes" {
		t.Fatalf("verdict = %q, want changes: an expired waiver must not block the fix", latest.Verdict)
	}
	states, err := f.app.st.FindingStates(ctx, testRepo, testPR)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Status != store.FindingOpen {
		t.Fatalf("states = %+v, want the finding left open", states)
	}
}

// TestReviewPRRecordsReviewScopedEvents pins the audit trail and the per-review
// finding association the dashboard endpoints read.
func TestReviewPRRecordsReviewScopedEvents(t *testing.T) {
	f := newReviewFixture(t)
	f.lm.responses = []string{blockingFindingResponse}

	ctx := context.Background()
	if err := f.app.ReviewPR(ctx, testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	latest := f.latestReview(t)
	if latest.ID <= 0 {
		t.Fatal("stored review has no id")
	}

	events, err := f.app.st.ReviewEvents(ctx, latest.ID, 0)
	if err != nil {
		t.Fatalf("ReviewEvents: %v", err)
	}
	if len(events) != 1 || events[0].Type != store.EventReviewFindingCreated {
		t.Fatalf("events = %+v, want one finding_created", events)
	}

	findings, err := f.app.st.FindingsByReview(ctx, latest.ID, "open")
	if err != nil {
		t.Fatalf("FindingsByReview: %v", err)
	}
	if len(findings) != 1 || findings[0].LastSeenReviewID != latest.ID {
		t.Fatalf("review findings = %+v, want the one finding linked to the review", findings)
	}
	counts, err := f.app.st.FindingCountsByReview(ctx, latest.ID)
	if err != nil {
		t.Fatalf("FindingCountsByReview: %v", err)
	}
	if counts["open"] != 1 || counts["resolved"] != 0 || counts["waived"] != 0 {
		t.Fatalf("counts = %+v, want one open", counts)
	}
}
