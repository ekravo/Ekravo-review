package store

import (
	"context"
	"path/filepath"
	"testing"
)

// A "skipped" review means there was nothing to review. It is finished work,
// not an open item, so it must not inflate the dashboard's Now/Next totals.
func TestActiveReviewCountsExcludeSkipped(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "counts.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()

	rows := []Review{
		{Repo: "o/a", PR: 1, HeadSHA: "a1", Verdict: "approve", State: "open"},
		{Repo: "o/a", PR: 2, HeadSHA: "a2", Verdict: "skipped", State: "open"},
		{Repo: "o/a", PR: 3, HeadSHA: "a3", Verdict: "skipped", State: "open"},
		{Repo: "o/a", PR: 4, HeadSHA: "a4", Verdict: "changes", State: "open"},
	}
	for i := range rows {
		if err := s.SaveReview(ctx, &rows[i]); err != nil {
			t.Fatalf("SaveReview: %v", err)
		}
	}

	active, err := s.ActiveReviewCounts(ctx, "")
	if err != nil {
		t.Fatalf("ActiveReviewCounts: %v", err)
	}
	if _, ok := active["skipped"]; ok {
		t.Fatalf("active counts include skipped rows: %+v", active)
	}
	if active["approve"] != 1 || active["changes"] != 1 {
		t.Fatalf("active counts = %+v, want approve=1 changes=1", active)
	}

	// ReviewCounts is the unfiltered history total and keeps skipped rows, so
	// the dashboard can still show that the PR was seen.
	all, err := s.ReviewCounts(ctx, "")
	if err != nil {
		t.Fatalf("ReviewCounts: %v", err)
	}
	if all["skipped"] != 2 {
		t.Fatalf("history counts = %+v, want skipped=2", all)
	}
}
