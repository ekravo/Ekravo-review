package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/diff"
	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
)

// reviewStub records the reviews posted to a fake GitHub API. A comment on a
// line outside the new file is rejected with 422, exactly like GitHub, which
// would make createReview retry without any inline comments.
type reviewStub struct {
	newLines int
	mu       sync.Mutex
	requests []int // inline comment count per request
	lines    []int
}

func (s *reviewStub) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var body struct {
		Comments []struct {
			Line int `json:"line"`
		} `json:"comments"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	for _, c := range body.Comments {
		if c.Line < 1 || c.Line > s.newLines {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"pull_request_review_thread.line is not part of the diff"}`))
			return
		}
	}
	s.mu.Lock()
	s.requests = append(s.requests, len(body.Comments))
	for _, c := range body.Comments {
		s.lines = append(s.lines, c.Line)
	}
	s.mu.Unlock()
	_, _ = w.Write([]byte(`{"id":1}`))
}

func (s *reviewStub) counts() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int(nil), s.requests...)
}

// newReviewStubFixture points an existing app fixture at a review stub.
func newReviewStubFixture(t *testing.T, newLines int) (*authFixture, *reviewStub) {
	t.Helper()
	f := newAuthFixture(t)
	stub := &reviewStub{newLines: newLines}
	srv := httptest.NewServer(http.HandlerFunc(stub.serve))
	t.Cleanup(srv.Close)
	gh, err := githubx.New(config.GitHub{BaseURL: srv.URL, Token: "test-token"})
	if err != nil {
		t.Fatalf("github client: %v", err)
	}
	f.app.gh = gh
	return f, stub
}

// TestDeletionOnlyHunkDoesNotForceSummaryOnlyFallback deletes the last line of a
// file and proves the resulting inline comment anchors to a new-file line, so
// createReview posts it on the first attempt.
func TestDeletionOnlyHunkDoesNotForceSummaryOnlyFallback(t *testing.T) {
	f, stub := newReviewStubFixture(t, 2)

	// The new file has two lines; the removed line is old line 3.
	parsed, err := diff.ParseFilePatch("gone.go", "modified",
		"@@ -1,3 +1,2 @@\n package gone\n \n-func gone() {}\n")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	kept, dropped := review.Validate([]review.Finding{{
		File: "gone.go", Line: 3, Severity: review.High, Category: "bug",
		Title: "removed helper", Fix: "keep it", Confidence: 0.9,
	}}, []*diff.File{parsed}, 10)
	if len(kept) != 1 {
		t.Fatalf("kept = %d, dropped = %+v", len(kept), dropped)
	}

	comments := inlineComments(kept)
	if len(comments) != 1 || comments[0].Line != 2 || comments[0].Side != "RIGHT" {
		t.Fatalf("comments = %+v, want one RIGHT-side comment on new line 2", comments)
	}

	if _, err := f.app.createReview(context.Background(), "o/r", 7, githubx.ReviewRequest{
		CommitID: "sha", Body: "body", Event: "COMMENT", Comments: comments,
	}); err != nil {
		t.Fatalf("createReview: %v", err)
	}
	if got := stub.counts(); len(got) != 1 || got[0] != 1 {
		t.Fatalf("review requests = %v, want a single request with one inline comment", got)
	}
}

// TestDeletionOnlyHunkWithoutContextPostsSummaryOnly verifies the other half of
// the contract: with no new-file line to anchor to, the finding is dropped and
// the review is posted once with no inline comments (no 422 retry).
func TestDeletionOnlyHunkWithoutContextPostsSummaryOnly(t *testing.T) {
	f, stub := newReviewStubFixture(t, 9)

	parsed, err := diff.ParseFilePatch("gone.go", "modified", "@@ -10,2 +9,0 @@\n-alpha\n-beta\n")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	kept, dropped := review.Validate([]review.Finding{{
		File: "gone.go", Line: 10, Severity: review.High, Category: "bug",
		Title: "removed", Fix: "f", Confidence: 0.9,
	}}, []*diff.File{parsed}, 10)
	if len(kept) != 0 || len(dropped) != 1 {
		t.Fatalf("kept = %+v, dropped = %+v; want the finding dropped", kept, dropped)
	}
	if _, err := f.app.createReview(context.Background(), "o/r", 7, githubx.ReviewRequest{
		CommitID: "sha", Body: "body", Event: "COMMENT", Comments: inlineComments(kept),
	}); err != nil {
		t.Fatalf("createReview: %v", err)
	}
	if got := stub.counts(); len(got) != 1 || got[0] != 0 {
		t.Fatalf("review requests = %v, want a single request with no inline comments", got)
	}
}
