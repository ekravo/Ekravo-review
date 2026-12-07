package app

import (
	"context"
	"strings"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

// invalidReply violates the payload contract twice over: an unknown field and a
// non-positive line.
const invalidReply = `{"findings":[{"file":"changed.go","line":-1,"severity":"high",` +
	`"category":"bug","title":"Missing guard","impact":"crash"}]}`

// repairedReply is the same finding, corrected.
const repairedReply = `{"findings":[{"file":"changed.go","line":2,"severity":"high",` +
	`"category":"bug","confidence":0.9,"title":"Missing guard",` +
	`"detail":"Target is called without a nil check.","fix":"Guard the call."}]}`

// TestReviewPRRepairsSchemaRejectedReply proves the bounded repair retry: the
// first reply fails validation, the model is asked once to fix it, and the
// repaired reply is used for the review.
func TestReviewPRRepairsSchemaRejectedReply(t *testing.T) {
	f := newReviewFixture(t)
	f.lm.responses = []string{invalidReply, repairedReply}

	if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	if got := f.lm.callCount(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (rejected reply + one repair)", got)
	}

	creates, _, _, merges, _ := f.snapshot()
	if len(creates) != 1 {
		t.Fatalf("posted %d reviews, want 1", len(creates))
	}
	if len(creates[0].Comments) != 1 {
		t.Fatalf("inline comments = %d, want 1 from the repaired payload", len(creates[0].Comments))
	}
	if merges != 0 {
		t.Fatalf("a changes verdict auto-merged")
	}
	if r := f.latestReview(t); r.Verdict != "changes" {
		t.Fatalf("verdict = %q, want changes", r.Verdict)
	}
}

// TestReviewPRFailsWhenSchemaRejectionPersists proves the second failure is
// terminal: no review is posted, no partial findings survive, the failure is
// visible on the pull request, and the rejection is recorded as an event.
func TestReviewPRFailsWhenSchemaRejectionPersists(t *testing.T) {
	f := newReviewFixture(t)
	f.lm.responses = []string{invalidReply}

	err := f.app.ReviewPR(context.Background(), testRepo, testPR, false)
	if err == nil {
		t.Fatal("ReviewPR accepted a payload that never passed validation")
	}
	if !strings.Contains(err.Error(), "schema validation") {
		t.Fatalf("error = %q, want a schema validation reason", err)
	}
	if got := f.lm.callCount(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (reply + one repair, then stop)", got)
	}

	creates, _, comments, merges, _ := f.snapshot()
	if len(creates) != 0 {
		t.Fatalf("posted %d reviews, want 0 when the payload is rejected", len(creates))
	}
	if merges != 0 {
		t.Fatalf("a rejected review reached the merge gate")
	}
	found := false
	for _, c := range comments {
		if strings.Contains(c, "review failed") && strings.Contains(c, "schema validation") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no failure comment explaining the rejection: %v", comments)
	}

	latest := f.latestReview(t)
	if latest.Verdict != "error" {
		t.Fatalf("stored verdict = %q, want error", latest.Verdict)
	}
	if !strings.Contains(latest.MachineJSON, `"status":"error"`) {
		t.Fatalf("machine JSON = %q, want an error status", latest.MachineJSON)
	}

	events, err := f.app.st.ReviewEvents(context.Background(), latest.ID, 0)
	if err != nil {
		t.Fatalf("ReviewEvents: %v", err)
	}
	var rejected *store.ReviewEvent
	for i := range events {
		if events[i].Type == store.EventReviewSchemaRejected {
			rejected = &events[i]
		}
	}
	if rejected == nil {
		t.Fatalf("no %s event in %+v", store.EventReviewSchemaRejected, events)
	}
	payload := string(rejected.Payload)
	for _, want := range []string{"findings[0].line", "findings[0].impact", "attempts", "section"} {
		if !strings.Contains(payload, want) {
			t.Errorf("schema_rejected payload missing %q: %s", want, payload)
		}
	}
}
