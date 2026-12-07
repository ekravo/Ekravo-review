package app

// R-30 tests: a review that exhausts its deadline is requeued with exponential
// backoff, at most maxReviewAttempts times, and never when it was cancelled.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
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
