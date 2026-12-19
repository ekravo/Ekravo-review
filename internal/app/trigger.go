package app

// Manual review triggers. POST /api/reviews asks the bot to review one pull
// request on demand. The request is enqueued on the same worker pool as a
// webhook delivery, so it obeys the same per-PR serialisation, and it is
// answered with the id assigned to that queued review. A request for a head
// SHA that is already queued or running is refused with 409 instead of
// queueing a second run of the same commit.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ekravo/Ekravo-review/v2/internal/queue"
	"github.com/ekravo/Ekravo-review/v2/internal/server"
)

// TriggerReview enqueues a review requested from the dashboard and returns the
// id assigned to it. headSHA may be empty when the caller does not know the
// head commit; it is then only used to recognise a duplicate request.
//
// The returned id identifies the queued review request, not a stored review
// row: the row is written when the review completes and is reachable through
// GET /api/reviews?repo=<repo>&pr=<pr>.
func (a *App) TriggerReview(ctx context.Context, repo string, number int, headSHA string) (int64, error) {
	repo = strings.TrimSpace(repo)
	headSHA = strings.TrimSpace(headSHA)
	key := fmt.Sprintf("%s#%d", repo, number)

	if !a.watching(ctx, repo) {
		return 0, fmt.Errorf("repository %s is not watched", repo)
	}
	if err := a.st.SetPRState(ctx, repo, number, "open"); err != nil {
		a.log.Warn("could not record open PR state", "repo", repo, "pr", number, "err", err)
	}

	// The busy check, the head recording, and the enqueue happen under one
	// lock so two concurrent triggers for the same PR cannot both pass the
	// check and queue two runs of the same commit.
	a.triggerMu.Lock()
	defer a.triggerMu.Unlock()

	if a.busyTriggerLocked(key, headSHA) {
		// An empty head SHA means "review whatever is at the head"; while a
		// review of this PR is in flight that request is already satisfied.
		a.log.Info("dashboard trigger refused: review already queued or running",
			"repo", repo, "pr", number, "head_sha", headSHA)
		return 0, server.ErrReviewBusy
	}

	id := a.rememberTriggerLocked(key, headSHA)
	// A dashboard trigger is an explicit "review this again", so it forces past
	// the unchanged-head shortcut the same way @handle recheck does.
	if err := a.enqueuePR(repo, number, true); err != nil {
		if errors.Is(err, queue.ErrFull) {
			return 0, server.ErrQueueFull
		}
		return 0, err
	}
	return id, nil
}

// busyTriggerLocked reports whether a dashboard trigger for key and headSHA
// duplicates work already queued or running. An empty headSHA duplicates any
// in-flight review of the PR; a named SHA duplicates only a review of that
// same SHA. The caller holds triggerMu.
func (a *App) busyTriggerLocked(key, headSHA string) bool {
	if a.pool == nil || !a.pool.Busy(key) {
		return false
	}
	return headSHA == "" || a.triggerHeads[key] == headSHA
}

// rememberTriggerLocked records key's head SHA and returns the id assigned to
// the new request. Ids are process-local and monotonic, which is all a queued
// request needs: they let a caller correlate the 202 with the log line. The
// caller holds triggerMu.
func (a *App) rememberTriggerLocked(key, headSHA string) int64 {
	if a.triggerHeads == nil {
		a.triggerHeads = map[string]string{}
	}
	a.triggerSeq++
	a.triggerHeads[key] = headSHA
	return a.triggerSeq
}
