package server

// R-16 tests: the dashboard can trigger a review. Both the id-scoped route and
// the explicit repo/PR route enqueue and answer 202, and both require the
// existing dashboard auth.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

type triggerRecorder struct {
	mu       sync.Mutex
	repos    []string
	prs      []int
	heads    []string
	seq      int64
	failWith error
}

func (r *triggerRecorder) trigger(_ context.Context, repo string, number int, headSHA string) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.repos = append(r.repos, repo)
	r.prs = append(r.prs, number)
	r.heads = append(r.heads, headSHA)
	if r.failWith != nil {
		return 0, r.failWith
	}
	r.seq++
	return r.seq, nil
}

func (r *triggerRecorder) calls() ([]string, []int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.repos...), append([]int(nil), r.prs...)
}

func (r *triggerRecorder) headsOf() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.heads...)
}

// triggerServer builds a dashboard with a stored review (id 1) for o/r#3.
func triggerServer(t *testing.T, rec *triggerRecorder) *Server {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "trigger.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.SaveReview(context.Background(), &store.Review{
		Repo: "o/r", PR: 3, Title: "Add dashboard", HeadSHA: "abc",
		Verdict: "approve", Model: "m",
	}); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		Bot:       config.Bot{Handle: "owlbot", Address: "127.0.0.1:0"},
		GitHub:    config.GitHub{IgnoreRepos: map[string]struct{}{}},
		Dashboard: config.Dashboard{Enabled: true, Token: "tok"},
	}
	return New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), &Metrics{}, Handlers{
		Store:         st,
		TriggerReview: rec.trigger,
	})
}

func authedPost(h http.Handler, path, body, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTriggerReviewByIDEnqueues(t *testing.T) {
	rec := &triggerRecorder{}
	s := triggerServer(t, rec)

	res := authedPost(s.Handler(), "/api/reviews/1/trigger", "", "tok")
	if res.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (body=%s)", res.Code, res.Body.String())
	}
	var body struct {
		Queued bool   `json:"queued"`
		Repo   string `json:"repo"`
		PR     int    `json:"pr"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Queued || body.Repo != "o/r" || body.PR != 3 {
		t.Fatalf("body = %+v, want queued o/r#3", body)
	}

	repos, prs := rec.calls()
	if len(repos) != 1 || repos[0] != "o/r" || prs[0] != 3 {
		t.Fatalf("enqueued = %v %v, want one o/r#3", repos, prs)
	}
	if s.metrics.Triggered.Load() != 1 {
		t.Fatalf("triggered counter = %d, want 1", s.metrics.Triggered.Load())
	}
}

func TestTriggerReviewByRepoAndPR(t *testing.T) {
	rec := &triggerRecorder{}
	s := triggerServer(t, rec)

	res := authedPost(s.Handler(), "/api/review", `{"repo":"o/r","pr":9}`, "tok")
	if res.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (body=%s)", res.Code, res.Body.String())
	}
	repos, prs := rec.calls()
	if len(repos) != 1 || repos[0] != "o/r" || prs[0] != 9 {
		t.Fatalf("enqueued = %v %v, want one o/r#9", repos, prs)
	}

	// number is accepted as an alias for pr.
	res = authedPost(s.Handler(), "/api/review", `{"repo":"o/r","number":11}`, "tok")
	if res.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 for the number alias", res.Code)
	}
	if _, prs := rec.calls(); len(prs) != 2 || prs[1] != 11 {
		t.Fatalf("prs = %v, want [9 11]", prs)
	}
}

// TestTriggerReviewViaReviewsCollection covers R-16's documented route:
// POST /api/reviews creates a review and answers 202 with its id.
func TestTriggerReviewViaReviewsCollection(t *testing.T) {
	rec := &triggerRecorder{}
	s := triggerServer(t, rec)

	res := authedPost(s.Handler(), "/api/reviews",
		`{"repo":"o/r","pr":12,"head_sha":"abc1234"}`, "tok")
	if res.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (body=%s)", res.Code, res.Body.String())
	}
	var body struct {
		Queued   bool   `json:"queued"`
		ReviewID int64  `json:"review_id"`
		Repo     string `json:"repo"`
		PR       int    `json:"pr"`
		HeadSHA  string `json:"head_sha"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Queued || body.ReviewID == 0 {
		t.Fatalf("body = %+v, want queued with a review id", body)
	}
	if body.Repo != "o/r" || body.PR != 12 || body.HeadSHA != "abc1234" {
		t.Fatalf("body = %+v, want o/r#12 at abc1234", body)
	}
	if heads := rec.headsOf(); len(heads) != 1 || heads[0] != "abc1234" {
		t.Fatalf("heads = %v, want [abc1234]", heads)
	}
	if s.metrics.Triggered.Load() != 1 {
		t.Fatalf("triggered counter = %d, want 1", s.metrics.Triggered.Load())
	}
}

// TestTriggerReviewConflictsWhenAlreadyQueued covers the 409 for a head that is
// already queued or running.
func TestTriggerReviewConflictsWhenAlreadyQueued(t *testing.T) {
	rec := &triggerRecorder{failWith: ErrReviewBusy}
	s := triggerServer(t, rec)

	res := authedPost(s.Handler(), "/api/reviews", `{"repo":"o/r","pr":3,"head_sha":"abc1234"}`, "tok")
	if res.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (body=%s)", res.Code, res.Body.String())
	}
	if got := s.metrics.Triggered.Load(); got != 0 {
		t.Fatalf("triggered counter = %d, want 0 for a refused request", got)
	}
}

func TestTriggerReviewRejectsInvalidHeadSHA(t *testing.T) {
	rec := &triggerRecorder{}
	s := triggerServer(t, rec)

	for _, sha := range []string{"not-a-sha", "abc", "../../etc", "sha1"} {
		res := authedPost(s.Handler(), "/api/reviews",
			`{"repo":"o/r","pr":3,"head_sha":"`+sha+`"}`, "tok")
		if res.Code != http.StatusBadRequest {
			t.Fatalf("head_sha %q status = %d, want 400", sha, res.Code)
		}
	}
	if repos, _ := rec.calls(); len(repos) != 0 {
		t.Fatalf("an invalid head_sha enqueued %v", repos)
	}
}

func TestValidCommitSHA(t *testing.T) {
	cases := map[string]bool{
		"abc1234": true,
		"ABC1234": true,
		"0123456789abcdef0123456789abcdef01234567": true,
		"abc123":   false, // too short to identify a commit
		"abc123g":  false,
		"":         false,
		"abc 1234": false,
	}
	for sha, want := range cases {
		if got := validCommitSHA(sha); got != want {
			t.Errorf("validCommitSHA(%q) = %v, want %v", sha, got, want)
		}
	}
}

func TestTriggerReviewRequiresDashboardAuth(t *testing.T) {
	rec := &triggerRecorder{}
	s := triggerServer(t, rec)

	for _, path := range []string{"/api/reviews/1/trigger", "/api/review"} {
		if res := authedPost(s.Handler(), path, `{"repo":"o/r","pr":1}`, ""); res.Code != http.StatusUnauthorized {
			t.Fatalf("%s anonymous status = %d, want 401", path, res.Code)
		}
		if res := authedPost(s.Handler(), path, `{"repo":"o/r","pr":1}`, "wrong"); res.Code != http.StatusUnauthorized {
			t.Fatalf("%s wrong-token status = %d, want 401", path, res.Code)
		}
	}
	if repos, _ := rec.calls(); len(repos) != 0 {
		t.Fatalf("an unauthorized trigger enqueued %v", repos)
	}
}

func TestTriggerReviewRejectsBadRequests(t *testing.T) {
	rec := &triggerRecorder{}
	s := triggerServer(t, rec)
	h := s.Handler()

	cases := []struct {
		name, method, path, body string
		want                     int
	}{
		{"unknown review", http.MethodPost, "/api/reviews/999/trigger", "", http.StatusNotFound},
		{"bad review id", http.MethodPost, "/api/reviews/abc/trigger", "", http.StatusBadRequest},
		{"get is not a trigger", http.MethodGet, "/api/reviews/1/trigger", "", http.StatusMethodNotAllowed},
		{"invalid repo", http.MethodPost, "/api/review", `{"repo":"../etc","pr":1}`, http.StatusBadRequest},
		{"missing pr", http.MethodPost, "/api/review", `{"repo":"o/r"}`, http.StatusBadRequest},
		{"invalid body", http.MethodPost, "/api/review", `not json`, http.StatusBadRequest},
		{"get on /api/review", http.MethodGet, "/api/review", "", http.StatusMethodNotAllowed},
		{"put on /api/reviews", http.MethodPut, "/api/reviews", `{}`, http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer tok")
			req.Header.Set("Content-Type", "application/json")
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req)
			if res.Code != tc.want {
				t.Fatalf("status = %d, want %d (body=%s)", res.Code, tc.want, res.Body.String())
			}
		})
	}
	if repos, _ := rec.calls(); len(repos) != 0 {
		t.Fatalf("a rejected trigger enqueued %v", repos)
	}
}

func TestTriggerReviewReportsQueueFull(t *testing.T) {
	rec := &triggerRecorder{failWith: ErrQueueFull}
	s := triggerServer(t, rec)

	res := authedPost(s.Handler(), "/api/review", `{"repo":"o/r","pr":1}`, "tok")
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 when the queue is full", res.Code)
	}
	if got := res.Header().Get("Retry-After"); got == "" {
		t.Fatal("Retry-After missing on a full queue")
	}

	rec.mu.Lock()
	rec.failWith = errors.New("boom")
	rec.mu.Unlock()
	res = authedPost(s.Handler(), "/api/review", `{"repo":"o/r","pr":1}`, "tok")
	if res.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 for an unexpected trigger failure", res.Code)
	}
}
