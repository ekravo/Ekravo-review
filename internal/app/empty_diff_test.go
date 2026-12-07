package app

import (
	"context"
	"strings"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
)

// An empty diff used to write verdict "skipped" with no machine block, leaving
// an agent waiting for a status that never arrived. It must now post an
// incomplete block with an explicit reason, without calling the model.
func TestReviewPREmptyDiffEmitsIncompleteBlock(t *testing.T) {
	f := newReviewFixture(t)
	f.gh.files = nil

	if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}

	creates, _, comments, merges, _ := f.snapshot()
	if len(creates) != 1 || merges != 0 || len(comments) != 0 {
		t.Fatalf("empty diff posted creates=%d comments=%d merges=%d, want 1 review only",
			len(creates), len(comments), merges)
	}
	body := creates[0].Body
	if !strings.Contains(body, `"status":"incomplete"`) {
		t.Fatalf("body has no incomplete status: %s", body)
	}
	if !strings.Contains(body, `"reason":"empty_diff"`) {
		t.Fatalf("body has no empty_diff reason: %s", body)
	}
	if creates[0].Event != "COMMENT" {
		t.Fatalf("event = %q, want COMMENT: an incomplete review must not gate the PR", creates[0].Event)
	}
	if creates[0].CommitID != testSHA {
		t.Fatalf("commit = %q, want %q", creates[0].CommitID, testSHA)
	}
	if got := f.lm.callCount(); got != 0 {
		t.Fatalf("empty diff called the model %d time(s)", got)
	}
	if r := f.latestReview(t); r.Verdict != "skipped" {
		t.Fatalf("stored verdict = %q, want skipped", r.Verdict)
	}
}

// A diff whose every file is filtered out is also incomplete, but the reason
// names the real cause instead of claiming the diff was empty.
func TestReviewPRNoReviewableFilesReason(t *testing.T) {
	f := newReviewFixture(t)
	// One file, ignored by the configured ignore patterns.
	f.app.cfg.Bot.IgnorePatterns = []string{"package-lock.json"}
	f.gh.files = []githubx.ChangedFile{{
		Filename: "package-lock.json", Status: "modified", Additions: 1,
		Patch: changedGoPatch,
	}}

	if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	creates, _, _, _, _ := f.snapshot()
	if len(creates) != 1 {
		t.Fatalf("posted %d reviews, want 1", len(creates))
	}
	if !strings.Contains(creates[0].Body, `"reason":"no_reviewable_files"`) {
		t.Fatalf("body = %s, want reason no_reviewable_files", creates[0].Body)
	}
	if !strings.Contains(creates[0].Body, `"status":"incomplete"`) {
		t.Fatalf("body = %s, want status incomplete", creates[0].Body)
	}
}

// droppedReasons feeds the machine block: it is nil when nothing was dropped
// and its counts always add up to the dropped total.
func TestDroppedReasons(t *testing.T) {
	if got := droppedReasons(nil); got != nil {
		t.Fatalf("droppedReasons(nil) = %+v, want nil", got)
	}
	dropped := []review.Dropped{
		{Reason: "file not in diff"},
		{Reason: "file not in diff"},
		{Reason: "  "},
	}
	got := droppedReasons(dropped)
	if got["file not in diff"] != 2 || got["unspecified"] != 1 {
		t.Fatalf("droppedReasons = %+v", got)
	}
	sum := 0
	for _, n := range got {
		sum += n
	}
	if sum != len(dropped) {
		t.Fatalf("reasons sum = %d, want %d", sum, len(dropped))
	}
}
