package app

// Check-run tests (audit R-23/R-42). buildCheckRun is pure, so the conclusion,
// the counts, and the annotation cap are pinned without a network; the publish
// path is exercised against a stub GitHub that records the request.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
)

func blockingFinding(i int) review.Finding {
	return review.Finding{
		File: fmt.Sprintf("app/file%d.go", i), Line: i + 1,
		Severity: review.High, Category: "bug", Confidence: 0.9,
		Title: fmt.Sprintf("Blocking issue %d", i), Detail: "detail", Fix: "fix it",
	}
}

// TestBuildCheckRunSucceedsWithoutBlockingFindings covers the clean case: a
// review whose findings are all below the block_on policy passes the check.
func TestBuildCheckRunSucceedsWithoutBlockingFindings(t *testing.T) {
	req := buildCheckRun(checkRunInput{
		HeadSHA: "abc",
		BlockOn: "high",
		Findings: []review.Finding{
			{File: "a.go", Line: 3, Severity: review.Medium, Category: "quality", Title: "nit"},
			{File: "b.go", Line: 9, Severity: review.Low, Category: "docs", Title: "typo"},
		},
	})

	if req.Name != checkRunName || req.HeadSHA != "abc" || req.Status != "completed" {
		t.Fatalf("request identity = %+v", req)
	}
	if req.Conclusion != githubx.CheckConclusionSuccess {
		t.Fatalf("conclusion = %q, want success", req.Conclusion)
	}
	if req.Output == nil || len(req.Output.Annotations) != 0 {
		t.Fatalf("output = %+v, want no annotations", req.Output)
	}
	if !strings.Contains(req.Output.Summary, "2 finding(s) reported") {
		t.Fatalf("summary = %q", req.Output.Summary)
	}
	if !strings.Contains(req.Output.Summary, "0 blocking at or above high severity") {
		t.Fatalf("summary = %q", req.Output.Summary)
	}
}

// TestBuildCheckRunFailsWithBlockingFindings covers the red case and the
// annotation shape GitHub requires (path, start_line, level, message).
func TestBuildCheckRunFailsWithBlockingFindings(t *testing.T) {
	f := blockingFinding(0)
	req := buildCheckRun(checkRunInput{HeadSHA: "abc", BlockOn: "high", Findings: []review.Finding{f}})

	if req.Conclusion != githubx.CheckConclusionFailure {
		t.Fatalf("conclusion = %q, want failure", req.Conclusion)
	}
	if req.Output.Title != "1 blocking finding(s)" {
		t.Fatalf("title = %q", req.Output.Title)
	}
	if len(req.Output.Annotations) != 1 {
		t.Fatalf("annotations = %d, want 1", len(req.Output.Annotations))
	}
	a := req.Output.Annotations[0]
	if a.Path != f.File || a.StartLine != f.Line || a.EndLine != f.Line {
		t.Fatalf("annotation location = %+v", a)
	}
	if a.AnnotationLevel != githubx.AnnotationFailure {
		t.Fatalf("annotation level = %q, want failure", a.AnnotationLevel)
	}
	if !strings.Contains(a.Message, f.Title) || !strings.Contains(a.Message, "Fix: fix it") {
		t.Fatalf("annotation message = %q", a.Message)
	}
	if !strings.Contains(req.Output.Summary, "1 blocking at or above high severity") {
		t.Fatalf("summary = %q", req.Output.Summary)
	}
}

// TestBuildCheckRunNeutralWhenSkipped covers a review that covered nothing: it
// must report, but neither pass nor fail.
func TestBuildCheckRunNeutralWhenSkipped(t *testing.T) {
	req := buildCheckRun(checkRunInput{HeadSHA: "abc", Skipped: true})

	if req.Conclusion != githubx.CheckConclusionNeutral {
		t.Fatalf("conclusion = %q, want neutral", req.Conclusion)
	}
	if req.Output.Title != "Review skipped" {
		t.Fatalf("title = %q", req.Output.Title)
	}
	if !strings.Contains(req.Output.Summary, "no reviewable files") {
		t.Fatalf("summary = %q", req.Output.Summary)
	}
}

// TestBuildCheckRunCapsAnnotations pins GitHub's 50-annotation limit: the first
// 50 blocking findings are annotated and the summary says so.
func TestBuildCheckRunCapsAnnotations(t *testing.T) {
	findings := make([]review.Finding, 0, 60)
	for i := 0; i < 60; i++ {
		findings = append(findings, blockingFinding(i))
	}
	req := buildCheckRun(checkRunInput{HeadSHA: "abc", BlockOn: "high", Findings: findings})

	if len(req.Output.Annotations) != maxCheckAnnotations {
		t.Fatalf("annotations = %d, want %d", len(req.Output.Annotations), maxCheckAnnotations)
	}
	if req.Output.Annotations[0].Path != findings[0].File ||
		req.Output.Annotations[maxCheckAnnotations-1].Path != findings[maxCheckAnnotations-1].File {
		t.Fatal("annotations did not preserve finding order")
	}
	if !strings.Contains(req.Output.Summary, "50 of 60") {
		t.Fatalf("summary = %q", req.Output.Summary)
	}
}

// TestBuildCheckRunCountsWaivedAndUnanchoredFindings proves a waived finding is
// never blocking (so the check stays green) and an unanchored blocking finding
// still fails the check even though it cannot be annotated.
func TestBuildCheckRunCountsWaivedAndUnanchoredFindings(t *testing.T) {
	waived := blockingFinding(0)
	waived.Waived = true
	waived.WaivedBy = "maint"
	req := buildCheckRun(checkRunInput{HeadSHA: "abc", BlockOn: "high", Findings: []review.Finding{waived}})
	if req.Conclusion != githubx.CheckConclusionSuccess {
		t.Fatalf("conclusion = %q for a waived finding, want success", req.Conclusion)
	}
	if !strings.Contains(req.Output.Summary, "1 waived by a maintainer") {
		t.Fatalf("summary = %q", req.Output.Summary)
	}

	unanchored := blockingFinding(0)
	unanchored.Line = 0
	req = buildCheckRun(checkRunInput{HeadSHA: "abc", BlockOn: "high", Findings: []review.Finding{unanchored}})
	if req.Conclusion != githubx.CheckConclusionFailure {
		t.Fatalf("conclusion = %q for an unanchored blocker, want failure", req.Conclusion)
	}
	if len(req.Output.Annotations) != 0 {
		t.Fatalf("annotations = %+v, want none for an unanchored finding", req.Output.Annotations)
	}
}

// TestBuildCheckRunDefaultsBlockOnHigh keeps an empty policy from accidentally
// reporting every low-severity note as blocking.
func TestBuildCheckRunDefaultsBlockOnHigh(t *testing.T) {
	req := buildCheckRun(checkRunInput{HeadSHA: "abc", Findings: []review.Finding{
		{File: "a.go", Line: 1, Severity: review.Medium, Category: "quality", Title: "nit"},
	}})
	if req.Conclusion != githubx.CheckConclusionSuccess {
		t.Fatalf("conclusion = %q, want success under the default high policy", req.Conclusion)
	}
}

// checkStub records the check-run requests the App publishes.
type checkStub struct {
	mu         sync.Mutex
	status     int
	created    []githubx.CheckRunRequest
	createHits int
}

func (s *checkStub) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/check-runs"):
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "check_runs": []any{}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/check-runs":
			s.createHits++
			if s.status != 0 {
				w.WriteHeader(s.status)
				_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
				return
			}
			var req githubx.CheckRunRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			s.created = append(s.created, req)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":7}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}
	})
}

func newCheckApp(t *testing.T, stub *checkStub) *App {
	t.Helper()
	srv := httptest.NewServer(stub.handler())
	t.Cleanup(srv.Close)
	client, err := githubx.New(config.GitHub{Token: "t", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("githubx.New: %v", err)
	}
	return &App{gh: client, log: discardLogger()}
}

// TestPublishCheckRunPostsForHeadSHA covers the publish path end to end against a
// stubbed GitHub.
func TestPublishCheckRunPostsForHeadSHA(t *testing.T) {
	stub := &checkStub{}
	a := newCheckApp(t, stub)

	a.publishCheckRun(context.Background(), "o/r", checkRunInput{
		HeadSHA: "sha1", BlockOn: "high", Findings: []review.Finding{blockingFinding(0)},
	})

	if stub.createHits != 1 || len(stub.created) != 1 {
		t.Fatalf("creates = %d, recorded = %d; want one", stub.createHits, len(stub.created))
	}
	got := stub.created[0]
	if got.Name != checkRunName || got.HeadSHA != "sha1" {
		t.Fatalf("payload = %+v", got)
	}
	if got.Conclusion != githubx.CheckConclusionFailure {
		t.Fatalf("conclusion = %q, want failure", got.Conclusion)
	}
	if got.Output == nil || len(got.Output.Annotations) != 1 {
		t.Fatalf("output = %+v", got.Output)
	}
}

// TestPublishCheckRunSwallowsPermissionError is the graceful-degradation
// guarantee: a 403 from the checks API must not fail the review, which has
// already been posted.
func TestPublishCheckRunSwallowsPermissionError(t *testing.T) {
	stub := &checkStub{status: http.StatusForbidden}
	a := newCheckApp(t, stub)

	// No panic, no returned error: publishCheckRun is deliberately fire-and-log.
	a.publishCheckRun(context.Background(), "o/r", checkRunInput{HeadSHA: "sha1"})
	if stub.createHits != 1 {
		t.Fatalf("creates = %d, want the attempt to be made", stub.createHits)
	}
}

// TestPublishCheckRunSkipsWithoutSHAAndClient keeps the helper safe for a
// hand-built App and for a review with no commit.
func TestPublishCheckRunSkipsWithoutSHAAndClient(t *testing.T) {
	stub := &checkStub{}
	a := newCheckApp(t, stub)
	a.publishCheckRun(context.Background(), "o/r", checkRunInput{HeadSHA: "  "})
	if stub.createHits != 0 {
		t.Fatal("published a check run without a head SHA")
	}

	(&App{log: discardLogger()}).publishCheckRun(context.Background(), "o/r", checkRunInput{HeadSHA: "sha1"})
	(&App{}).publishCheckRun(context.Background(), "o/r", checkRunInput{HeadSHA: "sha1"})
}

// TestBuildCheckRunNeutralWhenIncomplete pins the merge gate: a review that saw
// only part of the diff must not report success, because a neutral conclusion
// cannot satisfy a required pass check.
func TestBuildCheckRunNeutralWhenIncomplete(t *testing.T) {
	cases := map[string]checkRunInput{
		"truncated diff": {HeadSHA: "abc", Truncated: true},
		"partial review": {HeadSHA: "abc", Partial: true},
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			req := buildCheckRun(in)
			if req.Conclusion != githubx.CheckConclusionNeutral {
				t.Fatalf("conclusion = %q, want neutral", req.Conclusion)
			}
			if req.Output.Title != "Incomplete review" {
				t.Fatalf("title = %q", req.Output.Title)
			}
			if !strings.Contains(req.Output.Summary, "not reviewed") {
				t.Fatalf("summary = %q", req.Output.Summary)
			}
		})
	}
}

// TestBuildCheckRunFailsWhenIncompleteButBlocking keeps a real blocking finding
// red even when the review was also incomplete: failure is the stricter gate.
func TestBuildCheckRunFailsWhenIncompleteButBlocking(t *testing.T) {
	req := buildCheckRun(checkRunInput{
		HeadSHA: "abc", BlockOn: "high", Truncated: true,
		Findings: []review.Finding{blockingFinding(0)},
	})
	if req.Conclusion != githubx.CheckConclusionFailure {
		t.Fatalf("conclusion = %q, want failure", req.Conclusion)
	}
	if !strings.Contains(req.Output.Summary, "not reviewed") {
		t.Fatalf("summary = %q", req.Output.Summary)
	}
}
