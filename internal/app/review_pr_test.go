package app

// End-to-end ReviewPR tests. Every other test in this package builds the App
// struct literal and exercises a helper, so a regression that reorders or drops
// a step inside ReviewPR (posting before validating, losing the draft/state
// guard, skipping the auto-merge gate) would pass the suite. These tests drive
// the whole pipeline against a stubbed GitHub REST API and a stubbed
// [OI]-compatible chat-completions endpoint.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	pathpkg "path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/research"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

const (
	testRepo = "o/r"
	testPR   = 7
	testSHA  = "sha1"
)

// changedGoPatch adds exactly one line: new-side line 2.
const changedGoPatch = "@@ -1,1 +1,2 @@\n package demo\n+func Use() { Target() }\n"

// githubStub serves the REST endpoints ReviewPR touches and records every write
// so a test can assert what was posted, deleted, merged, or commented.
type githubStub struct {
	mu       sync.Mutex
	pr       *githubx.PullRequest
	files    []githubx.ChangedFile
	creates  []githubx.ReviewRequest
	deletes  []int64
	comments []string
	merges   int
	getPRs   int
}

func newGitHubStub() *githubStub {
	mergeable := true
	pr := &githubx.PullRequest{
		Number:         testPR,
		Title:          "Add target helper",
		HTMLURL:        "https://github.com/o/r/pull/7",
		State:          "open",
		Mergeable:      &mergeable,
		MergeableState: "clean",
	}
	pr.Head.SHA = testSHA
	pr.Head.Ref = "feat"
	pr.Base.Ref = "main"
	pr.Base.SHA = "base-sha"
	pr.Base.Repo.FullName = testRepo
	pr.User.Login = "dev"

	return &githubStub{
		pr: pr,
		files: []githubx.ChangedFile{{
			Filename: "changed.go", Status: "modified", Additions: 1,
			Patch: changedGoPatch,
		}},
	}
}

func (g *githubStub) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()

		path := r.URL.Path
		writeJSON := func(v any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}
		notFound := func() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}

		switch {
		case r.Method == http.MethodGet && path == "/repos/o/r/pulls/7":
			g.getPRs++
			writeJSON(g.pr)
		case r.Method == http.MethodGet && path == "/repos/o/r/pulls/7/files":
			if page := r.URL.Query().Get("page"); page != "" && page != "1" {
				writeJSON([]githubx.ChangedFile{})
				return
			}
			writeJSON(g.files)
		case r.Method == http.MethodGet && path == "/repos/o/r/contents/.ekravo.yml":
			// No per-repo config: ReviewPR must fall back to the defaults.
			notFound()
		case r.Method == http.MethodPost && path == "/repos/o/r/pulls/7/reviews":
			var req githubx.ReviewRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"bad request"}`))
				return
			}
			g.creates = append(g.creates, req)
			writeJSON(map[string]int{"id": 900})
		case r.Method == http.MethodDelete && strings.HasPrefix(path, "/repos/o/r/pulls/7/reviews/"):
			id, _ := strconv.ParseInt(pathpkg.Base(path), 10, 64)
			g.deletes = append(g.deletes, id)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && path == "/repos/o/r/issues/7/comments":
			var body struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			g.comments = append(g.comments, body.Body)
			writeJSON(map[string]int{"id": 1})
		case r.Method == http.MethodPut && path == "/repos/o/r/pulls/7/merge":
			g.merges++
			writeJSON(map[string]any{"sha": "merge-sha", "merged": true})
		default:
			notFound()
		}
	})
}

// llmStub answers /chat/completions with a fixed sequence of message contents.
// The last entry repeats, so one response covers every section.
type llmStub struct {
	mu        sync.Mutex
	responses []string
	status    int
	calls     int
}

func (s *llmStub) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.calls++

		w.Header().Set("Content-Type", "application/json")
		if s.status != 0 {
			w.WriteHeader(s.status)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream exploded"}}`))
			return
		}
		content := `{"findings":[]}`
		if len(s.responses) > 0 {
			idx := s.calls - 1
			if idx >= len(s.responses) {
				idx = len(s.responses) - 1
			}
			content = s.responses[idx]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "stub-model",
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": content},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 7},
		})
	})
}

func (s *llmStub) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

type reviewFixture struct {
	app *App
	gh  *githubStub
	lm  *llmStub
}

// newReviewFixture builds the App through New so the tests exercise the real
// construction path, then points it at the two stubs.
func newReviewFixture(t *testing.T) *reviewFixture {
	t.Helper()
	f := &reviewFixture{gh: newGitHubStub(), lm: &llmStub{}}

	ghSrv := httptest.NewServer(f.gh.handler())
	t.Cleanup(ghSrv.Close)
	lmSrv := httptest.NewServer(f.lm.handler())
	t.Cleanup(lmSrv.Close)

	cfg := &config.Config{
		GitHub: config.GitHub{BaseURL: ghSrv.URL, Token: "test-token"},
		Bot: config.Bot{
			Handle: "owlbot", RepoURL: "https://github.com/ekravo/Ekravo-review",
			SkipDrafts: true, RecheckUpdated: true,
			MaxFiles: 100, MaxLinesPerFile: 2000,
			Workers: 1, QueueSize: 4, AutoMergeMethod: "merge",
		},
		LLM: config.LLM{
			BaseURL: lmSrv.URL, APIKey: "test-key", Models: []string{"stub-model"},
			Timeout: 5 * time.Second, MaxTokens: 4096, Temperature: 0.1,
			ChunkChars: 120_000, MaxFindings: 25,
		},
		Store: config.Store{Path: filepath.Join(t.TempDir(), "app.db")},
	}

	a, err := New(cfg, discardLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = a.Close() })
	f.app = a
	return f
}

func (f *reviewFixture) snapshot() (creates []githubx.ReviewRequest, deletes []int64, comments []string, merges, getPRs int) {
	f.gh.mu.Lock()
	defer f.gh.mu.Unlock()
	return append([]githubx.ReviewRequest(nil), f.gh.creates...),
		append([]int64(nil), f.gh.deletes...),
		append([]string(nil), f.gh.comments...),
		f.gh.merges, f.gh.getPRs
}

// assertNothingPosted proves a skipped review wrote nothing to GitHub and never
// reached the model.
func (f *reviewFixture) assertNothingPosted(t *testing.T) {
	t.Helper()
	creates, deletes, comments, merges, _ := f.snapshot()
	if len(creates) != 0 || len(deletes) != 0 || len(comments) != 0 || merges != 0 {
		t.Fatalf("skipped review posted work: creates=%d deletes=%v comments=%d merges=%d",
			len(creates), deletes, len(comments), merges)
	}
	if got := f.lm.callCount(); got != 0 {
		t.Fatalf("skipped review called the model %d time(s)", got)
	}
}

func (f *reviewFixture) latestReview(t *testing.T) *store.Review {
	t.Helper()
	r, ok, err := f.app.st.LatestReview(context.Background(), testRepo, testPR)
	if err != nil {
		t.Fatalf("latest review: %v", err)
	}
	if !ok {
		t.Fatal("no review stored")
	}
	return r
}

func seedReview(t *testing.T, f *reviewFixture, headSHA string, reviewID int64, verdict string) {
	t.Helper()
	if err := f.app.st.SaveReview(context.Background(), &store.Review{
		Repo: testRepo, PR: testPR, HeadSHA: headSHA, ReviewID: reviewID,
		State: "open", Verdict: verdict,
	}); err != nil {
		t.Fatalf("seed review: %v", err)
	}
}

func TestReviewPRSkipsClosedAndDraftPRs(t *testing.T) {
	t.Run("closed PR", func(t *testing.T) {
		f := newReviewFixture(t)
		f.gh.pr.State = "closed"

		if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
			t.Fatalf("ReviewPR: %v", err)
		}
		f.assertNothingPosted(t)
		if _, ok, err := f.app.st.LatestReview(context.Background(), testRepo, testPR); err != nil || ok {
			t.Fatalf("closed PR recorded a review: ok=%v err=%v", ok, err)
		}
	})

	t.Run("merged PR", func(t *testing.T) {
		f := newReviewFixture(t)
		f.gh.pr.State = "closed"
		f.gh.pr.Merged = true

		if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
			t.Fatalf("ReviewPR: %v", err)
		}
		f.assertNothingPosted(t)
	})

	t.Run("draft PR with SkipDrafts", func(t *testing.T) {
		f := newReviewFixture(t)
		f.gh.pr.Draft = true
		f.app.cfg.Bot.SkipDrafts = true

		if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
			t.Fatalf("ReviewPR: %v", err)
		}
		f.assertNothingPosted(t)
	})

	// The draft guard must be the configuration, not a hard-coded skip.
	t.Run("draft PR without SkipDrafts", func(t *testing.T) {
		f := newReviewFixture(t)
		f.gh.pr.Draft = true
		f.app.cfg.Bot.SkipDrafts = false

		if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
			t.Fatalf("ReviewPR: %v", err)
		}
		creates, _, _, _, _ := f.snapshot()
		if len(creates) != 1 {
			t.Fatalf("draft review posted %d reviews, want 1", len(creates))
		}
	})
}

func TestReviewPRSkipsReviewedSHAUnlessForced(t *testing.T) {
	f := newReviewFixture(t)
	seedReview(t, f, testSHA, 77, "changes")

	if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR without force: %v", err)
	}
	f.assertNothingPosted(t)
	if got := f.latestReview(t).ReviewID; got != 77 {
		t.Fatalf("previous review replaced without force: id = %d, want 77", got)
	}

	// force is what @bot review/recheck uses: re-review the same head and
	// supersede the review it replaces.
	if err := f.app.ReviewPR(context.Background(), testRepo, testPR, true); err != nil {
		t.Fatalf("ReviewPR with force: %v", err)
	}
	creates, deletes, comments, _, _ := f.snapshot()
	if len(creates) != 1 {
		t.Fatalf("forced review posted %d reviews, want 1", len(creates))
	}
	if len(comments) != 0 {
		t.Fatalf("forced review posted %d issue comments, want 0", len(comments))
	}
	if len(deletes) != 1 || deletes[0] != 77 {
		t.Fatalf("deletes = %v, want the superseded review 77", deletes)
	}
	latest := f.latestReview(t)
	if latest.ReviewID != 900 || latest.Verdict != "approve" {
		t.Fatalf("latest review = id %d verdict %q, want 900/approve", latest.ReviewID, latest.Verdict)
	}
}

func TestReviewPRReportsFailureAndKeepsPreviousReview(t *testing.T) {
	f := newReviewFixture(t)
	seedReview(t, f, testSHA, 77, "changes")
	f.lm.status = http.StatusInternalServerError

	err := f.app.ReviewPR(context.Background(), testRepo, testPR, true)
	if err == nil {
		t.Fatal("ReviewPR must return an error when every section fails")
	}
	if !strings.Contains(err.Error(), "all 1 review sections failed") {
		t.Fatalf("error = %q, want the section-failure reason", err)
	}

	creates, deletes, comments, merges, _ := f.snapshot()
	if len(creates) != 0 {
		t.Fatalf("a failed review posted %d reviews", len(creates))
	}
	if len(deletes) != 0 {
		t.Fatalf("a failed review deleted the previous review: %v", deletes)
	}
	if merges != 0 {
		t.Fatalf("a failed review triggered %d merges", merges)
	}
	if len(comments) != 1 {
		t.Fatalf("failure comments = %d, want exactly 1", len(comments))
	}
	if !strings.Contains(comments[0], "review failed") || !strings.Contains(comments[0], "all 1 review sections failed") {
		t.Fatalf("failure comment does not explain the failure:\n%s", comments[0])
	}

	latest := f.latestReview(t)
	if latest.ReviewID != 77 || latest.Verdict != "changes" {
		t.Fatalf("previous review was replaced: id %d verdict %q, want 77/changes",
			latest.ReviewID, latest.Verdict)
	}
}

func TestReviewPRDropsFindingsOutsideTheDiff(t *testing.T) {
	f := newReviewFixture(t)
	// One anchored finding, one file that is not in the diff, one line that is
	// not an added line. Only the anchored finding may survive.
	f.lm.responses = []string{`{"findings":[
		{"file":"changed.go","line":2,"severity":"medium","category":"quality","confidence":0.9,
		 "title":"Use a clearer helper name","detail":"Target is terse.","fix":"Rename it."},
		{"file":"ghost.go","line":1,"severity":"high","category":"bug","confidence":0.9,
		 "title":"Ghost file finding","detail":"This file is not in the diff.","fix":"n/a"},
		{"file":"changed.go","line":40,"severity":"high","category":"bug","confidence":0.9,
		 "title":"Line far outside the hunk","detail":"No added line near 40.","fix":"n/a"}
	]}`}

	if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}

	creates, _, _, _, _ := f.snapshot()
	if len(creates) != 1 {
		t.Fatalf("posted %d reviews, want 1", len(creates))
	}
	got := creates[0].Comments
	if len(got) != 1 || got[0].Path != "changed.go" || got[0].Line != 2 {
		t.Fatalf("inline comments = %+v, want only changed.go:2", got)
	}

	latest := f.latestReview(t)
	if latest.Findings != 1 {
		t.Fatalf("stored findings = %d, want 1 (unanchored findings must be dropped)", latest.Findings)
	}
	if latest.Verdict != "suggestions" {
		t.Fatalf("verdict = %q, want suggestions: a dropped high finding still gated the review",
			latest.Verdict)
	}
	var stored []review.Finding
	if err := json.Unmarshal([]byte(latest.FindingsJSON), &stored); err != nil {
		t.Fatalf("stored findings json: %v", err)
	}
	if len(stored) != 1 || stored[0].File != "changed.go" || stored[0].Line != 2 {
		t.Fatalf("stored findings = %+v, want only changed.go:2", stored)
	}
	if strings.Contains(latest.FindingsJSON, "ghost.go") {
		t.Fatalf("finding for a file outside the diff was stored: %s", latest.FindingsJSON)
	}
}

func TestReviewPRAutoMergeOnlyOnCleanVerdict(t *testing.T) {
	t.Run("blocking verdict is not merged", func(t *testing.T) {
		f := newReviewFixture(t)
		f.app.cfg.Bot.AutoMerge = true
		f.lm.responses = []string{`{"findings":[
			{"file":"changed.go","line":2,"severity":"high","category":"bug","confidence":0.9,
			 "title":"Target dereferences nil","detail":"Callers pass nil.","fix":"Guard it."}
		]}`}

		if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
			t.Fatalf("ReviewPR: %v", err)
		}
		creates, _, _, merges, getPRs := f.snapshot()
		if len(creates) != 1 {
			t.Fatalf("posted %d reviews, want 1", len(creates))
		}
		if merges != 0 {
			t.Fatalf("auto-merge ran for a %q verdict", f.latestReview(t).Verdict)
		}
		// maybeAutoMerge is never entered: only the initial PR fetch happens.
		if getPRs != 1 {
			t.Fatalf("PR fetched %d times, want 1: the auto-merge gate was entered", getPRs)
		}
		if got := f.app.metrics.Merges.Load(); got != 0 {
			t.Fatalf("merge metric = %d, want 0", got)
		}
	})

	t.Run("clean approval is merged", func(t *testing.T) {
		f := newReviewFixture(t)
		f.app.cfg.Bot.AutoMerge = true
		f.app.cfg.Bot.AutoApprove = true

		if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
			t.Fatalf("ReviewPR: %v", err)
		}
		_, _, _, merges, _ := f.snapshot()
		if merges != 1 {
			t.Fatalf("merges = %d, want 1 for a clean approval", merges)
		}
		if got := f.app.metrics.Merges.Load(); got != 1 {
			t.Fatalf("merge metric = %d, want 1", got)
		}
		latest := f.latestReview(t)
		if !latest.Merged || latest.State != "merged" {
			t.Fatalf("review after merge = merged:%v state:%q, want merged/merged", latest.Merged, latest.State)
		}
	})
}

func TestReviewPRAutoMergeSkipsUnmergeablePR(t *testing.T) {
	f := newReviewFixture(t)
	f.app.cfg.Bot.AutoMerge = true
	dirty := false
	f.gh.pr.Mergeable = &dirty
	f.gh.pr.MergeableState = "dirty"

	if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}
	if _, _, _, merges, _ := f.snapshot(); merges != 0 {
		t.Fatalf("merges = %d, want 0 for a PR GitHub reports as not clean", merges)
	}
}

// TestVerifyFindingsDropsRefutedFinding covers the tool-use step end to end:
// the model plans a lookup, the research stub answers with a source, and the
// refuting verdict removes the finding before the verdict is computed.
func TestVerifyFindingsDropsRefutedFinding(t *testing.T) {
	f := newReviewFixture(t)

	researchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/web" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"query":  "is Target defined in the demo package",
			"answer": "Target exists and is documented as safe.",
			"results": []any{map[string]any{
				"title":   "demo package docs",
				"url":     "https://example.test/demo",
				"content": "Target() is the documented entry point.",
				"score":   0.9,
			}},
		})
	}))
	t.Cleanup(researchSrv.Close)

	f.app.cfg.Research = config.Research{
		Enabled: true, MaxQueries: 3, Timeout: 2 * time.Second, MaxResults: 2,
	}
	f.app.research = research.New(research.Options{
		BaseURL: researchSrv.URL, APIKey: "test-key",
		Timeout: 2 * time.Second, MaxResults: 2,
	})

	f.lm.responses = []string{
		`{"queries":[{"index":1,"file":"changed.go","line":2,"query":"is Target defined in the demo package"}]}`,
		`{"verdict":"refute","note":"the package docs define Target as safe"}`,
	}
	findings := []review.Finding{{
		File: "changed.go", Line: 2, Severity: review.High, Category: "security",
		Confidence: 0.9, Title: "Target is vulnerable",
		Detail: "Target matches CVE-2024-0001 and is exploitable.", Fix: "Upgrade it.",
	}}

	kept, dropped := f.app.verifyFindings(context.Background(), review.Meta{Repo: testRepo, Number: testPR}, findings)
	if len(kept) != 0 {
		t.Fatalf("refuted finding kept: %+v", kept)
	}
	if len(dropped) != 1 || !strings.Contains(dropped[0].Reason, "refuted by web evidence") {
		t.Fatalf("dropped = %+v, want one web-refuted finding", dropped)
	}
	if f.lm.callCount() != 2 {
		t.Fatalf("model calls = %d, want 2 (plan + verdict)", f.lm.callCount())
	}

	// With research off the step is a pure passthrough: local logic findings
	// must never be sent to a search engine.
	f.app.cfg.Research.Enabled = false
	kept, dropped = f.app.verifyFindings(context.Background(), review.Meta{}, findings)
	if len(kept) != 1 || len(dropped) != 0 {
		t.Fatalf("research-off passthrough = %d kept / %d dropped, want 1/0", len(kept), len(dropped))
	}
}

// TestReviewPRVerifiesFindingsBeforePosting pins the wiring, not just the unit:
// verifyFindings is reached through ReviewPR with research enabled, so deleting
// the call from the pipeline fails here even though the unit test above still
// passes. It also pins the ordering: verification must run before the verdict
// and before postReview, otherwise the refuted finding is posted and stored.
func TestReviewPRVerifiesFindingsBeforePosting(t *testing.T) {
	const refutedTitle = "Target is vulnerable"

	f := newReviewFixture(t)

	researchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/web" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"query":  "is Target affected by CVE-2024-0001",
			"answer": "Target exists and is documented as safe.",
			"results": []any{map[string]any{
				"title":   "demo package docs",
				"url":     "https://example.test/demo",
				"content": "Target() is the documented entry point.",
				"score":   0.9,
			}},
		})
	}))
	t.Cleanup(researchSrv.Close)

	f.app.cfg.Research = config.Research{
		Enabled: true, MaxQueries: 3, Timeout: 2 * time.Second, MaxResults: 2,
	}
	f.app.research = research.New(research.Options{
		BaseURL: researchSrv.URL, APIKey: "test-key",
		Timeout: 2 * time.Second, MaxResults: 2,
	})

	// Call 1 is the review section, call 2 the lookup plan, call 3 the evidence
	// verdict that refutes the high finding.
	f.lm.responses = []string{
		`{"findings":[
			{"file":"changed.go","line":2,"severity":"high","category":"security","confidence":0.9,
			 "title":"Target is vulnerable","detail":"Target is affected by CVE-2024-0001.","fix":"Upgrade the dependency."},
			{"file":"changed.go","line":2,"severity":"medium","category":"quality","confidence":0.9,
			 "title":"Use a clearer helper name","detail":"Target is terse.","fix":"Rename it."}
		]}`,
		`{"queries":[{"index":1,"file":"changed.go","line":2,"query":"is Target affected by CVE-2024-0001"}]}`,
		`{"verdict":"refute","note":"the package docs define Target as safe"}`,
	}

	if err := f.app.ReviewPR(context.Background(), testRepo, testPR, false); err != nil {
		t.Fatalf("ReviewPR: %v", err)
	}

	// The call count is the positive proof the research verdict ran: dropping
	// the verifyFindings call leaves only the review section.
	if got := f.lm.callCount(); got != 3 {
		t.Fatalf("model calls = %d, want 3 (review section + research plan + research verdict)", got)
	}

	creates, _, _, _, _ := f.snapshot()
	if len(creates) != 1 {
		t.Fatalf("posted %d reviews, want 1", len(creates))
	}
	if len(creates[0].Comments) != 1 {
		t.Fatalf("inline comments = %d, want 1 (only the surviving finding)", len(creates[0].Comments))
	}
	for _, c := range creates[0].Comments {
		if strings.Contains(c.Body, refutedTitle) {
			t.Fatalf("refuted finding was posted inline:\n%s", c.Body)
		}
	}
	if strings.Contains(creates[0].Body, refutedTitle) {
		t.Fatalf("refuted finding is in the posted review body:\n%s", creates[0].Body)
	}

	latest := f.latestReview(t)
	if latest.Findings != 1 {
		t.Fatalf("stored findings = %d, want 1", latest.Findings)
	}
	if strings.Contains(latest.FindingsJSON, refutedTitle) {
		t.Fatalf("refuted finding was stored: %s", latest.FindingsJSON)
	}
	// A kept high finding blocks by default, so "suggestions" proves the
	// refuted one never reached review.Decide (verification runs first).
	if latest.Verdict != "suggestions" {
		t.Fatalf("verdict = %q, want suggestions: the refuted high finding still gated the review", latest.Verdict)
	}
	var stored []review.Finding
	if err := json.Unmarshal([]byte(latest.FindingsJSON), &stored); err != nil {
		t.Fatalf("stored findings json: %v", err)
	}
	if len(stored) != 1 || stored[0].Title != "Use a clearer helper name" {
		t.Fatalf("stored findings = %+v, want only the surviving finding", stored)
	}
}
