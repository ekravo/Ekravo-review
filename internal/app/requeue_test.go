package app

// R-30 tests: a review that exhausts its deadline is requeued with exponential
// backoff, at most maxReviewAttempts times, and never when it was cancelled.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
)

func TestRequeueAfter(t *testing.T) {
	a := &App{requeueDelay: 10 * time.Millisecond}

	delay, ok := a.requeueAfter(context.DeadlineExceeded, 1, nil)
	if !ok || delay != 10*time.Millisecond {
		t.Fatalf("first requeue = %v, %v; want 10ms, true", delay, ok)
	}
	delay, ok = a.requeueAfter(fmt.Errorf("fetch pull request: %w", context.DeadlineExceeded), 2, nil)
	if !ok || delay != 20*time.Millisecond {
		t.Fatalf("second requeue = %v, %v; want 20ms, true (exponential)", delay, ok)
	}

	cases := []struct {
		name      string
		err       error
		attempt   int
		parentErr error
	}{
		{"gives up after the attempt cap", context.DeadlineExceeded, maxReviewAttempts, nil},
		{"never requeues a cancellation", context.Canceled, 1, nil},
		{"never requeues when the parent is cancelled", context.DeadlineExceeded, 1, context.Canceled},
		{"never requeues an ordinary failure", errors.New("boom"), 1, nil},
		{"never requeues a wrapped cancellation", fmt.Errorf("x: %w", context.Canceled), 1, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if delay, ok := a.requeueAfter(tc.err, tc.attempt, tc.parentErr); ok || delay != 0 {
				t.Fatalf("requeueAfter = %v, %v; want no requeue", delay, ok)
			}
		})
	}
}

func TestRequeueBackoffCaps(t *testing.T) {
	a := &App{requeueDelay: maxRequeueDelay}
	for attempt := 1; attempt <= 5; attempt++ {
		if got := a.requeueBackoff(attempt); got != maxRequeueDelay {
			t.Fatalf("requeueBackoff(%d) = %v, want the %v cap", attempt, got, maxRequeueDelay)
		}
	}
	// The production base doubles: 30s, 60s.
	a = &App{}
	if got := a.requeueBackoff(1); got != requeueBaseDelay {
		t.Fatalf("requeueBackoff(1) = %v, want %v", got, requeueBaseDelay)
	}
	if got := a.requeueBackoff(2); got != 2*requeueBaseDelay {
		t.Fatalf("requeueBackoff(2) = %v, want %v", got, 2*requeueBaseDelay)
	}
}

func TestReviewDeadlineOverride(t *testing.T) {
	if got := (&App{}).reviewDeadline(); got != reviewTimeout {
		t.Fatalf("reviewDeadline = %v, want %v", got, reviewTimeout)
	}
	if got := (&App{reviewTimeout: time.Second}).reviewDeadline(); got != time.Second {
		t.Fatalf("reviewDeadline = %v, want 1s", got)
	}
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, deadline time.Duration, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTimedOutReviewRequeuesThenGivesUp(t *testing.T) {
	f := newReviewFixture(t)
	f.app.reviewTimeout = 20 * time.Millisecond
	f.app.requeueDelay = time.Millisecond
	f.gh.setBlockGetPR(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.app.pool.Start(ctx)

	if err := f.app.enqueuePR(testRepo, testPR, false); err != nil {
		t.Fatalf("enqueuePR: %v", err)
	}
	waitFor(t, 5*time.Second, "three review attempts", func() bool {
		getPRs, _ := f.gh.counts()
		return getPRs >= maxReviewAttempts
	})
	// Give a buggy requeue path time to overshoot the cap.
	time.Sleep(100 * time.Millisecond)

	if getPRs, _ := f.gh.counts(); getPRs != maxReviewAttempts {
		t.Fatalf("review attempts = %d, want %d (requeue must stop at the cap)", getPRs, maxReviewAttempts)
	}
	if got := f.app.metrics.Failures.Load(); got != int64(maxReviewAttempts) {
		t.Fatalf("failures = %d, want %d (one per timed-out attempt)", got, maxReviewAttempts)
	}
}

func TestCancelledReviewIsNotRequeued(t *testing.T) {
	f := newReviewFixture(t)
	// A long deadline: only the cancellation can end this run, so a requeue
	// here would mean a cancelled review was resurrected.
	f.app.reviewTimeout = 10 * time.Second
	f.app.requeueDelay = time.Millisecond
	f.gh.setBlockGetPR(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.app.pool.Start(ctx)

	if err := f.app.enqueuePR(testRepo, testPR, false); err != nil {
		t.Fatalf("enqueuePR: %v", err)
	}
	waitFor(t, 5*time.Second, "the first attempt", func() bool {
		getPRs, _ := f.gh.counts()
		return getPRs >= 1
	})
	cancel()
	time.Sleep(200 * time.Millisecond)

	if getPRs, _ := f.gh.counts(); getPRs != 1 {
		t.Fatalf("cancelled review was retried: attempts = %d, want 1", getPRs)
	}
}

// timeoutErr is a net.Error that reports a timeout, like the one the HTTP
// client returns when a connection hangs.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestRequeueAfterTransientFailures(t *testing.T) {
	a := &App{requeueDelay: 10 * time.Millisecond}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"github 500", &githubx.Error{Status: 500}, true},
		{"github 502 wrapped", fmt.Errorf("fetch pull request: %w", &githubx.Error{Status: 502}), true},
		{"rate-limited 403", &githubx.Error{Status: 403, RateLimited: true}, true},
		{"429", &githubx.Error{Status: 429}, true},
		{"deadline", context.DeadlineExceeded, true},
		{"network timeout", &url.Error{Op: "Get", URL: "https://api.github.com", Err: timeoutErr{}}, true},
		{"plain 403", &githubx.Error{Status: 403}, false},
		{"404", &githubx.Error{Status: 404}, false},
		{"422", &githubx.Error{Status: 422}, false},
		{"cancelled", context.Canceled, false},
		{"ordinary failure", errors.New("boom"), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			delay, ok := a.requeueAfter(tc.err, 1, nil)
			if ok != tc.want {
				t.Fatalf("requeueAfter = %v, %v; want requeue %v", delay, ok, tc.want)
			}
			if ok && delay != 10*time.Millisecond {
				t.Fatalf("first backoff = %v, want 10ms", delay)
			}
			if got := isTransientFailure(tc.err); got != tc.want {
				t.Fatalf("isTransientFailure = %v, want %v", got, tc.want)
			}
		})
	}

	// The backoff still doubles for a transient failure and still stops at the
	// attempt cap.
	if delay, ok := a.requeueAfter(&githubx.Error{Status: 503}, 2, nil); !ok || delay != 20*time.Millisecond {
		t.Fatalf("second requeue = %v, %v; want 20ms, true", delay, ok)
	}
	if _, ok := a.requeueAfter(&githubx.Error{Status: 503}, maxReviewAttempts, nil); ok {
		t.Fatal("a transient failure was requeued past the attempt cap")
	}
	if _, ok := a.requeueAfter(&githubx.Error{Status: 503}, 1, context.Canceled); ok {
		t.Fatal("a transient failure was requeued while the parent was cancelled")
	}
}

func TestFailureReason(t *testing.T) {
	cases := map[string]error{
		"github rate limited (HTTP 403)":        &githubx.Error{Status: 403, RateLimited: true},
		"github server error (HTTP 502)":        fmt.Errorf("fetch pull request: %w", &githubx.Error{Status: 502}),
		"github refused the request (HTTP 422)": &githubx.Error{Status: 422},
		"review timed out":                      context.DeadlineExceeded,
		"review cancelled":                      context.Canceled,
		"network timeout":                       &url.Error{Op: "Get", Err: timeoutErr{}},
	}
	for want, err := range cases {
		if got := failureReason(err); got != want {
			t.Errorf("failureReason(%v) = %q, want %q", err, got, want)
		}
	}
}

// TestTransientGitHubFailureRequeuesThenGivesUp drives the whole path: a GitHub
// 502 on every PR fetch must requeue the review up to the attempt cap and then
// stop, without posting anything.
func TestTransientGitHubFailureRequeuesThenGivesUp(t *testing.T) {
	f := newReviewFixture(t)
	f.app.reviewTimeout = 30 * time.Second
	f.app.requeueDelay = time.Millisecond
	f.gh.setFailGetPR(http.StatusBadGateway)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.app.pool.Start(ctx)

	if err := f.app.enqueuePR(testRepo, testPR, false); err != nil {
		t.Fatalf("enqueuePR: %v", err)
	}
	waitFor(t, 60*time.Second, "three transient attempts", func() bool {
		return f.app.metrics.Failures.Load() >= int64(maxReviewAttempts)
	})
	// Give a buggy requeue path time to overshoot the cap.
	time.Sleep(200 * time.Millisecond)

	if got := f.app.metrics.Failures.Load(); got != int64(maxReviewAttempts) {
		t.Fatalf("failures = %d, want %d (requeue must stop at the cap)", got, maxReviewAttempts)
	}
	if creates, _, _, merges, _ := f.snapshot(); len(creates) != 0 || merges != 0 {
		t.Fatalf("a transient failure posted work: creates=%d merges=%d", len(creates), merges)
	}
}
