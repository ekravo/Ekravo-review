package app

// R-16 tests: a manual trigger assigns an id, enqueues a forced review, and
// refuses a second request for a head that is already queued or running.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/server"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

func TestTriggerReviewAssignsIDs(t *testing.T) {
	f := newReviewFixture(t)
	ctx := context.Background()

	first, err := f.app.TriggerReview(ctx, testRepo, testPR, testSHA)
	if err != nil {
		t.Fatalf("TriggerReview: %v", err)
	}
	if first <= 0 {
		t.Fatalf("review id = %d, want a positive id", first)
	}

	// The first request is queued, so a second request for the same head is a
	// duplicate and must be refused rather than queueing the commit twice.
	if _, err := f.app.TriggerReview(ctx, testRepo, testPR, testSHA); !errors.Is(err, server.ErrReviewBusy) {
		t.Fatalf("duplicate head error = %v, want ErrReviewBusy", err)
	}

	// A new commit is different work: it gets a fresh id.
	second, err := f.app.TriggerReview(ctx, testRepo, testPR, "sha2")
	if err != nil {
		t.Fatalf("second TriggerReview: %v", err)
	}
	if second <= first {
		t.Fatalf("second id = %d, want it to increase past %d", second, first)
	}
}

func TestTriggerReviewRefusesHeadAlreadyInFlight(t *testing.T) {
	f := newReviewFixture(t)
	f.gh.setBlockGetPR(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.app.pool.Start(ctx)

	if _, err := f.app.TriggerReview(ctx, testRepo, testPR, testSHA); err != nil {
		t.Fatalf("TriggerReview: %v", err)
	}
	waitFor(t, 5*time.Second, "the triggered review to start", func() bool {
		getPRs, _ := f.gh.counts()
		return getPRs >= 1
	})

	if _, err := f.app.TriggerReview(ctx, testRepo, testPR, testSHA); !errors.Is(err, server.ErrReviewBusy) {
		t.Fatalf("duplicate head error = %v, want ErrReviewBusy", err)
	}

	// A new commit is different work, so it is accepted even while the previous
	// head is still being reviewed.
	if id, err := f.app.TriggerReview(ctx, testRepo, testPR, "sha2"); err != nil || id <= 0 {
		t.Fatalf("new head = %d, %v; want a queued review", id, err)
	}
}

func TestTriggerReviewRejectsUnwatchedRepository(t *testing.T) {
	f := newReviewFixture(t)
	if err := f.app.st.SetWatch(context.Background(), store.Watch{All: false, Repos: []string{"other/repo"}}); err != nil {
		t.Fatalf("SetWatch: %v", err)
	}
	if _, err := f.app.TriggerReview(context.Background(), testRepo, testPR, ""); err == nil {
		t.Fatal("an unwatched repository was accepted")
	}
}
