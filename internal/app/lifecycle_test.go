package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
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
	"github.com/ekravo/Ekravo-review/v2/internal/queue"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/server"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// freeAddr returns a loopback address the kernel has just proven free.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return addr
}

func waitForHealth(t *testing.T, addr string) {
	t.Helper()
	// The app has no readiness channel; poll the real /healthz endpoint with a
	// short backoff under a hard deadline. The 5ms interval only bounds how
	// often the probe runs, not whether the server is ready.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("http surface never became ready on %s", addr)
}

func TestRunShutsDownWorkerPoolOnExit(t *testing.T) {
	st := openTestStore(t)
	gh, err := githubx.New(config.GitHub{BaseURL: "https://api.github.com", Token: "test-token"})
	if err != nil {
		t.Fatalf("github client: %v", err)
	}
	addr := freeAddr(t)
	log := discardLogger()
	cfg := &config.Config{
		Bot: config.Bot{
			Handle: "owlbot", Address: addr, WebhookSecret: "0123456789abcdef",
			Workers: 2, QueueSize: 4,
		},
		GitHub: config.GitHub{Repos: []string{"o/r"}},
	}
	a := &App{cfg: cfg, log: log, gh: gh, st: st, pool: queue.New(2, 4, log), metrics: &server.Metrics{}}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	waitForHealth(t, addr)
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	if err := a.pool.SubmitOrJoin("k", func(context.Context) {}); !errors.Is(err, queue.ErrClosed) {
		t.Fatalf("worker pool still accepts jobs after Run returned: %v", err)
	}
}

func TestCloseStopsWorkerPool(t *testing.T) {
	log := discardLogger()
	st := openTestStore(t)
	a := &App{cfg: &config.Config{}, log: log, st: st, pool: queue.New(2, 4, log)}
	a.pool.Start(context.Background())

	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := a.pool.SubmitOrJoin("k", func(context.Context) {}); !errors.Is(err, queue.ErrClosed) {
		t.Fatalf("Close left the worker pool running: %v", err)
	}
	// Close must be idempotent: Run's deferred shutdown and a later Close both
	// call it.
	if err := a.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// reviewPostFixture stubs the review endpoints so the post/delete ordering can
// be exercised without network access.
type reviewPostFixture struct {
	app     *App
	creates int
	deletes []int64
	fail    bool
}

func newReviewPostFixture(t *testing.T, fail bool) *reviewPostFixture {
	t.Helper()
	f := &reviewPostFixture{fail: fail}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews"):
			f.creates++
			if f.fail {
				// 422 is not retried, so the test stays fast.
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"review rejected"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":900}`))
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/reviews/"):
			id, _ := strconv.ParseInt(pathpkg.Base(r.URL.Path), 10, 64)
			f.deletes = append(f.deletes, id)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"not found"}`))
		}
	}))
	t.Cleanup(srv.Close)

	gh, err := githubx.New(config.GitHub{BaseURL: srv.URL, Token: "test-token"})
	if err != nil {
		t.Fatalf("github client: %v", err)
	}
	log := discardLogger()
	f.app = &App{
		cfg:     &config.Config{Bot: config.Bot{Handle: "owlbot"}},
		log:     log,
		gh:      gh,
		st:      openTestStore(t),
		pool:    queue.New(1, 4, log),
		metrics: &server.Metrics{},
	}
	return f
}

func (f *reviewPostFixture) seedPrevious(t *testing.T) {
	t.Helper()
	if err := f.app.st.SaveReview(context.Background(), &store.Review{
		Repo: "o/r", PR: 7, HeadSHA: "sha1", ReviewID: 77, State: "open", Verdict: "changes",
	}); err != nil {
		t.Fatalf("seed review: %v", err)
	}
}

func (f *reviewPostFixture) request() githubx.ReviewRequest {
	return githubx.ReviewRequest{
		CommitID: "sha1", Body: "summary", Event: "COMMENT",
		Comments: []githubx.ReviewComment{{Path: "a.go", Line: 1, Side: "RIGHT", Body: "inline"}},
	}
}

func sameHeadPR() *githubx.PullRequest {
	pr := &githubx.PullRequest{Number: 7}
	pr.Head.SHA = "sha1"
	return pr
}

func TestFailedNewReviewLeavesPreviousReviewIntact(t *testing.T) {
	f := newReviewPostFixture(t, true)
	f.seedPrevious(t)

	if _, err := f.app.postReview(context.Background(), "o/r", sameHeadPR(), true, f.request()); err == nil {
		t.Fatal("a rejected review must return an error")
	}
	if len(f.deletes) != 0 {
		t.Fatalf("previous review deleted before the new one posted: %v", f.deletes)
	}
	prev, ok, err := f.app.st.LatestReview(context.Background(), "o/r", 7)
	if err != nil || !ok {
		t.Fatalf("previous review lost: ok=%v err=%v", ok, err)
	}
	if prev.ReviewID != 77 {
		t.Fatalf("previous review id = %d, want 77", prev.ReviewID)
	}
}

func TestSuccessfulReviewReplacesPreviousReview(t *testing.T) {
	f := newReviewPostFixture(t, false)
	f.seedPrevious(t)

	id, err := f.app.postReview(context.Background(), "o/r", sameHeadPR(), true, f.request())
	if err != nil {
		t.Fatalf("postReview: %v", err)
	}
	if id != 900 {
		t.Fatalf("review id = %d, want 900", id)
	}
	if len(f.deletes) != 1 || f.deletes[0] != 77 {
		t.Fatalf("deletes = %v, want the superseded review 77", f.deletes)
	}
}

func TestInlineCommentsExcludeCarriedFindings(t *testing.T) {
	findings := []review.Finding{
		{File: "old.go", Line: 1, Severity: review.High, Category: "bug", Title: "carried one", Carried: true},
		{File: "old.go", Line: 9, Severity: review.High, Category: "bug", Title: "carried two", Carried: true},
		{File: "new.go", Line: 3, Severity: review.Medium, Category: "bug", Title: "fresh"},
	}
	comments := inlineComments(findings)
	if len(comments) != 1 || comments[0].Path != "new.go" {
		t.Fatalf("comments = %+v, want only the fresh finding", comments)
	}

	// The summary reports the number of comments actually posted, so carried
	// findings must not appear there either.
	body := review.Summary(review.SummaryInput{
		Findings:     findings,
		Verdict:      review.Decide(findings, "high"),
		InlinePosted: len(comments),
		Now:          time.Now(),
	})
	if !strings.Contains(body, "1 inline comments") {
		t.Fatalf("summary does not report the posted inline count:\n%s", body)
	}

	// Carried findings must not consume the inline budget.
	many := make([]review.Finding, 0, maxInline+5)
	for i := 0; i < maxInline; i++ {
		many = append(many, review.Finding{
			File: "old.go", Line: i + 1, Severity: review.High, Category: "bug",
			Title: fmt.Sprintf("carried %d", i), Carried: true,
		})
	}
	for i := 0; i < 5; i++ {
		many = append(many, review.Finding{
			File: "new.go", Line: i + 1, Severity: review.Medium, Category: "bug",
			Title: fmt.Sprintf("fresh %d", i),
		})
	}
	if got := len(inlineComments(many)); got != 5 {
		t.Fatalf("inline comments = %d, want 5: carried findings used the budget", got)
	}
}

// waitPoolIdle blocks until the pool has no queued or running keys.
func waitPoolIdle(t *testing.T, p *queue.Pool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for p.Inflight() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("pool still has %d inflight jobs", p.Inflight())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// commentRecorder captures comments the bot posts.
type commentRecorder struct {
	mu     sync.Mutex
	bodies []string
}

func (c *commentRecorder) add(body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bodies = append(c.bodies, body)
}

func (c *commentRecorder) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.bodies...)
}

// TestDuplicateCommandIsRejectedWithReply proves command coalescing no longer
// drops work silently: a command whose key is already queued or running is
// answered with a retry reply, and the same command still reaches the store
// once the key is free.
func TestDuplicateCommandIsRejectedWithReply(t *testing.T) {
	rec := &commentRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments") {
			var body struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			rec.add(body.Body)
			_, _ = w.Write([]byte(`{"id":1}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}))
	t.Cleanup(srv.Close)

	gh, err := githubx.New(config.GitHub{BaseURL: srv.URL, Token: "test-token"})
	if err != nil {
		t.Fatalf("github client: %v", err)
	}
	log := discardLogger()
	a := &App{
		cfg:     &config.Config{Bot: config.Bot{Handle: "owlbot", TrustedLogins: []string{"dev"}}},
		log:     log,
		gh:      gh,
		st:      openTestStore(t),
		pool:    queue.New(1, 4, log),
		metrics: &server.Metrics{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.pool.Start(ctx)

	// Hold the command's queue key so the first delivery is "already running".
	started := make(chan struct{})
	release := make(chan struct{})
	if err := a.pool.SubmitUnique("o/r#7#learn use tabs", func(context.Context) {
		close(started)
		<-release
	}); err != nil {
		t.Fatalf("could not occupy the command key: %v", err)
	}
	<-started

	sender := server.CommandSender{Login: "dev", AuthorAssociation: "MEMBER"}
	if err := a.handleCommand(ctx, "o/r", 7, "learn use tabs", sender); err != nil {
		t.Fatalf("handleCommand: %v", err)
	}

	bodies := rec.all()
	if len(bodies) != 1 || !strings.Contains(bodies[0], "already queued or running") {
		t.Fatalf("duplicate command was not rejected with a visible reply: %q", bodies)
	}
	if list, err := a.st.ListLearnings(ctx, "o/r", true); err != nil || len(list) != 0 {
		t.Fatalf("rejected command still reached the store: learnings=%v err=%v", list, err)
	}

	// Once the key is free the same command runs and reaches the store.
	close(release)
	waitPoolIdle(t, a.pool)
	if err := a.handleCommand(ctx, "o/r", 7, "learn use tabs", sender); err != nil {
		t.Fatalf("handleCommand after release: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		list, err := a.st.ListLearnings(ctx, "o/r", true)
		if err != nil {
			t.Fatalf("ListLearnings: %v", err)
		}
		if len(list) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("accepted command never reached the store; learnings=%d", len(list))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestCloseLeavesStoreOpenWhenDrainIncomplete proves Close reports an
// incomplete drain and does not close the store under a live job.
func TestCloseLeavesStoreOpenWhenDrainIncomplete(t *testing.T) {
	log := discardLogger()
	st := openTestStore(t)
	a := &App{
		cfg:     &config.Config{Bot: config.Bot{Handle: "owlbot"}},
		log:     log,
		st:      st,
		pool:    queue.New(1, 4, log),
		metrics: &server.Metrics{},
		grace:   50 * time.Millisecond,
	}
	a.pool.Start(context.Background())

	started := make(chan struct{})
	release := make(chan struct{})
	jobErr := make(chan error, 1)
	if err := a.pool.SubmitUnique("job", func(context.Context) {
		close(started)
		<-release
		jobErr <- st.Ping(context.Background())
	}); err != nil {
		t.Fatalf("submit rejected: %v", err)
	}
	<-started

	if err := a.Close(); !errors.Is(err, queue.ErrShutdownIncomplete) {
		t.Fatalf("Close = %v, want ErrShutdownIncomplete", err)
	}
	// The job is still running, so its dependencies must still work.
	if err := st.Ping(context.Background()); err != nil {
		t.Fatalf("store unusable while a job is still running: %v", err)
	}

	close(release)
	select {
	case err := <-jobErr:
		if err != nil {
			t.Fatalf("job saw a closed store: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("job never finished")
	}

	// Once the drain completes a second Close releases the store.
	if err := a.Close(); err != nil {
		t.Fatalf("Close after the drain completed: %v", err)
	}
}

// TestCloseWaitsForTrackedBackgroundTask proves Close cannot release the store
// while a tracked background task is still running.
func TestCloseWaitsForTrackedBackgroundTask(t *testing.T) {
	log := discardLogger()
	a := &App{
		cfg:     &config.Config{},
		log:     log,
		st:      openTestStore(t),
		pool:    queue.New(1, 4, log),
		metrics: &server.Metrics{},
		grace:   2 * time.Second,
	}
	a.pool.Start(context.Background())

	finished := make(chan struct{})
	a.bg.Add(1)
	go func() {
		defer a.bg.Done()
		time.Sleep(100 * time.Millisecond)
		close(finished)
	}()

	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-finished:
	default:
		t.Fatal("Close returned before the tracked background task finished")
	}
}

// TestRunWaitsForTrackedReconcileGoroutine proves Run tracks the PR-state
// reconciliation with the same WaitGroup/done discipline as the poller, so the
// store cannot be closed under it.
func TestRunWaitsForTrackedReconcileGoroutine(t *testing.T) {
	st := openTestStore(t)
	gh, err := githubx.New(config.GitHub{BaseURL: "https://api.github.com", Token: "test-token"})
	if err != nil {
		t.Fatalf("github client: %v", err)
	}
	addr := freeAddr(t)
	log := discardLogger()
	cfg := &config.Config{
		Bot: config.Bot{
			Handle: "owlbot", Address: addr, WebhookSecret: "0123456789abcdef",
			Workers: 1, QueueSize: 4,
		},
		GitHub: config.GitHub{Repos: []string{"o/r"}},
	}

	started := make(chan struct{})
	finished := make(chan struct{})
	a := &App{
		cfg: cfg, log: log, gh: gh, st: st,
		pool:    queue.New(1, 4, log),
		metrics: &server.Metrics{},
		reconcileFn: func(ctx context.Context) {
			close(started)
			<-ctx.Done()
			close(finished)
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("reconciliation goroutine never started")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}

	// Run must not return while the tracked goroutine is still running.
	select {
	case <-finished:
	default:
		t.Fatal("Run returned before the tracked reconciliation goroutine finished")
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
