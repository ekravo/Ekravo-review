// Package app wires the review pipeline together.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/diff"
	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/llm"
	"github.com/ekravo/Ekravo-review/v2/internal/poller"
	"github.com/ekravo/Ekravo-review/v2/internal/queue"
	"github.com/ekravo/Ekravo-review/v2/internal/repocontext"
	"github.com/ekravo/Ekravo-review/v2/internal/research"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/server"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

const (
	reviewTimeout = 10 * time.Minute
	maxInline     = 50
	maxBodyChars  = 60_000
	configTTL     = 5 * time.Minute
	// Small models truncate long JSON responses, so keep each section well
	// below the provider's character budget.
	maxSectionChars = 20_000
	// shutdownGrace bounds how long shutdown waits for in-flight work so a
	// slow review cannot hang process exit.
	shutdownGrace = 15 * time.Second
	// maxReviewAttempts caps how many times one delivery runs when the review
	// keeps failing transiently (a GitHub 5xx, a rate limit, or its deadline).
	// Three attempts at ten minutes each covers a genuinely slow repository
	// without retrying a broken one forever.
	maxReviewAttempts = 3
	// requeueBaseDelay is the first backoff before a transiently failed review is
	// requeued; every further attempt doubles it.
	requeueBaseDelay = 30 * time.Second
	// maxRequeueDelay bounds the doubling so a misconfigured base cannot push
	// the next attempt hours away.
	maxRequeueDelay = 10 * time.Minute
)

type cachedConfig struct {
	cfg     *config.RepoConfig
	expires time.Time
}

// App is the running bot.
type App struct {
	cfg      *config.Config
	log      *slog.Logger
	gh       *githubx.Client
	lm       *llm.Client
	research *research.Client
	st       *store.Store
	context  *repocontext.Engine
	pool     *queue.Pool
	metrics  *server.Metrics

	configs sync.Map

	// ci memoises each head SHA's CI verdict across merge decisions. A nil gate
	// (an App built by hand in a test) degrades to one gate per decision.
	ci *ciGate

	// bg tracks background tasks (the initial PR-state reconciliation) so Close
	// and Run cannot release the store while they are still issuing queries.
	bg sync.WaitGroup
	// grace overrides shutdownGrace in tests so the incomplete-drain path is
	// exercised without waiting the production timeout.
	grace time.Duration
	// reviewTimeout overrides reviewTimeout in tests so the timed-out-review
	// requeue path is exercised without waiting ten minutes.
	reviewTimeout time.Duration
	// requeueDelay overrides requeueBaseDelay in tests for the same reason.
	requeueDelay time.Duration

	// triggerMu guards triggerSeq and triggerHeads, the bookkeeping behind
	// POST /api/reviews: the id assigned to each queued request and the head SHA
	// it was for, so a duplicate request for the same commit is refused with 409
	// instead of queueing a second run.
	triggerMu    sync.Mutex
	triggerSeq   int64
	triggerHeads map[string]string
	// reconcileFn overrides the PR-state reconciliation Run launches in the
	// background. Tests use it to hold the tracked goroutine open across
	// shutdown and prove Run waits for it.
	reconcileFn func(ctx context.Context)
}

// New constructs the app and its clients.
func New(cfg *config.Config, log *slog.Logger) (*App, error) {
	if log == nil {
		log = slog.Default()
	}
	gh, err := githubx.New(cfg.GitHub)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(cfg.Store.Path)
	if err != nil {
		return nil, err
	}
	ctxEngine, err := newContextEngine(cfg, gh, log)
	if err != nil {
		st.Close()
		return nil, err
	}

	var webClient *research.Client
	if cfg.Research.Enabled {
		webClient = research.New(research.Options{
			BaseURL:    cfg.LLM.BaseURL,
			APIKey:     cfg.LLM.APIKey,
			Timeout:    cfg.Research.Timeout,
			MaxResults: cfg.Research.MaxResults,
		})
	}

	return &App{
		cfg:      cfg,
		log:      log,
		gh:       gh,
		lm:       llm.New(cfg.LLM),
		research: webClient,
		st:       st,
		context:  ctxEngine,
		pool:     queue.New(cfg.Bot.Workers, cfg.Bot.QueueSize, log),
		metrics:  &server.Metrics{},
		ci:       newCIGate(ciCacheTTL),
	}, nil
}

// Close releases resources. The worker pool is drained first so no job can
// touch the store after it closes; Close is safe to call after Run.
//
// When the bounded drain does not complete, the store and the context cache are
// deliberately left open and the failure is returned: closing them under a live
// job produces "database is closed" failures and, because SaveReview fails
// after CreateReview succeeded, duplicate reviews on the next webhook. The next
// Close (or process exit) retries the drain.
func (a *App) Close() error {
	a.waitBackground()
	if err := a.shutdownPool(); err != nil {
		a.log.Error("worker pool did not drain; leaving the store and context cache open", "err", err)
		return err
	}
	if a.context != nil {
		_ = a.context.Close()
	}
	if a.st == nil {
		return nil
	}
	return a.st.Close()
}

// shutdownGracePeriod is how long shutdown waits for in-flight work.
func (a *App) shutdownGracePeriod() time.Duration {
	if a.grace > 0 {
		return a.grace
	}
	return shutdownGrace
}

// shutdownPool stops the review workers with a bounded wait. Run defers it so
// every exit path (including a fatal HTTP error) stops the pool instead of
// leaking goroutines. It reports whether the drain completed.
func (a *App) shutdownPool() error {
	if a.pool == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.shutdownGracePeriod())
	defer cancel()
	return a.pool.Shutdown(ctx)
}

// waitBackground waits for the tracked background tasks to finish, bounded by
// the shutdown grace so a slow API call cannot hang process exit.
func (a *App) waitBackground() {
	done := make(chan struct{})
	go func() {
		a.bg.Wait()
		close(done)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), a.shutdownGracePeriod())
	defer cancel()
	select {
	case <-done:
	case <-ctx.Done():
		a.log.Warn("background task did not finish before shutdown", "err", ctx.Err())
	}
}

// Run serves webhooks or polls, depending on configuration, until ctx ends.
// The HTTP surface always runs so the dashboard, health checks, and metrics are
// available in polling mode too.
func (a *App) Run(ctx context.Context) error {
	a.pool.Start(ctx)
	defer func() {
		if err := a.shutdownPool(); err != nil {
			a.log.Error("worker pool did not drain before exit", "err", err)
		}
	}()

	// The reconciliation goroutine is tracked so it cannot outlive Run and query
	// the store after Close released it. Deferred waits run in reverse order:
	// the HTTP surface stops first, then the background task is cancelled and
	// waited for, and only then does the pool drain.
	defer a.waitBackground()
	bgCtx, bgCancel := context.WithCancel(ctx)
	defer bgCancel()
	a.bg.Add(1)
	go func() {
		defer a.bg.Done()
		reconcile := a.reconcileFn
		if reconcile == nil {
			reconcile = a.reconcilePRStates
		}
		reconcile(bgCtx)
	}()

	srv := server.New(a.cfg, a.log, a.metrics, server.Handlers{
		OnPullRequest: func(ctx context.Context, repo string, number int, _ string, _ bool) error {
			if !a.watching(ctx, repo) {
				a.log.Debug("ignoring pull request from unwatched repository", "repo", repo, "pr", number)
				return nil
			}
			if err := a.st.SetPRState(ctx, repo, number, "open"); err != nil {
				a.log.Warn("could not record open PR state", "repo", repo, "pr", number, "err", err)
			}
			if err := a.enqueuePR(repo, number, false); err != nil {
				return server.ErrQueueFull
			}
			return nil
		},
		OnClosed: func(ctx context.Context, repo string, number int, merged bool) error {
			state := "closed"
			if merged {
				state = "merged"
			}
			return a.st.SetPRState(ctx, repo, number, state)
		},
		OnCommand: func(ctx context.Context, repo string, number int, command string, sender server.CommandSender) error {
			if err := a.handleCommand(ctx, repo, number, command, sender); err != nil {
				return server.ErrQueueFull
			}
			return nil
		},
		Ready:          func(ctx context.Context) error { return a.st.Ping(ctx) },
		AvailableRepos: a.gh.ListRepos,
		QueueDepth:     a.pool.Inflight,
		TriggerReview:  a.TriggerReview,
		Store:          a.st,
	})

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Start() }()
	// Stop accepting new work before the pool drains. Deferred so an early
	// return still shuts the HTTP surface down.
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	if a.cfg.WebhookMode() {
		select {
		case <-ctx.Done():
		case err := <-errCh:
			return err
		}
		return nil
	}

	p := poller.New(a.cfg, a.gh, a.log,
		func(_ context.Context, repo string, number int, _ string) { a.enqueuePR(repo, number, false) },
		func(ctx context.Context, repo string, number int, command string, sender poller.Sender) {
			if err := a.handleCommand(ctx, repo, number, command, server.CommandSender{
				Login:             sender.Login,
				AuthorAssociation: sender.AuthorAssociation,
				IsBot:             sender.IsBot,
			}); err != nil {
				a.log.Warn("command could not be queued", "key", fmt.Sprintf("%s#%d#%s", repo, number, command), "err", err)
			}
		},
	)
	p.SetWatch(func(ctx context.Context) (bool, []string, error) {
		watch, err := a.st.Watch(ctx)
		if err != nil {
			return false, nil, err
		}
		return watch.All, watch.Repos, nil
	})
	// Persist the comment watermark so a restart does not replay old
	// commands. The path is loaded here, before Run, because SetWatermarkFile
	// restores the previous state immediately.
	p.SetWatermarkFile(a.watermarkPath())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()

	select {
	case <-done:
	case err := <-errCh:
		// A busy port must not stop reviews; log it and keep polling.
		if err != nil {
			a.log.Error("http surface stopped; dashboard and metrics are unavailable", "err", err)
		}
		<-done
	}

	return nil
}

// reconcilePRStates fills in PR state for reviews recorded before the dashboard
// tracked it. It runs once per start, newest first, and is best-effort: a repo
// the App can no longer read stays unknown and keeps showing as active.
func (a *App) reconcilePRStates(ctx context.Context) {
	refs, err := a.st.UnknownPRStates(ctx, 200)
	if err != nil {
		a.log.Warn("could not list reviews with unknown PR state", "err", err)
		return
	}
	if len(refs) == 0 {
		return
	}
	a.log.Info("reconciling PR states", "count", len(refs))
	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		pr, err := a.gh.GetPullRequest(ctx, ref.Repo, ref.PR)
		if err != nil {
			a.log.Warn("could not fetch PR state", "repo", ref.Repo, "pr", ref.PR, "err", err)
			continue
		}
		state := "open"
		if pr.State == "closed" {
			state = "closed"
			if pr.Merged {
				state = "merged"
			}
		}
		if err := a.st.SetPRState(ctx, ref.Repo, ref.PR, state); err != nil {
			a.log.Warn("could not record PR state", "repo", ref.Repo, "pr", ref.PR, "err", err)
		}
	}
}

// droppedReasons counts dropped findings by reason for the machine block. It
// is nil when nothing was dropped so the field stays out of the JSON, and a
// blank reason is bucketed as "unspecified" so the counts always sum to the
// dropped total.
func droppedReasons(dropped []review.Dropped) map[string]int {
	if len(dropped) == 0 {
		return nil
	}
	out := make(map[string]int, len(dropped))
	for _, d := range dropped {
		reason := strings.TrimSpace(d.Reason)
		if reason == "" {
			reason = "unspecified"
		}
		out[reason]++
	}
	return out
}

// Metrics exposes counters (used by tests and operators).
func (a *App) Metrics() *server.Metrics { return a.metrics }

// watching reports whether a repository is in the dashboard watch list. A
// transient store error fails open so a storage hiccup cannot stop reviews, but
// a corrupt watch row fails closed: store.Watch deliberately returns
// ErrCorruptWatch with All=false so a bad settings write can never widen the
// bot's scope to every repository.
func (a *App) watching(ctx context.Context, repo string) bool {
	watch, err := a.st.Watch(ctx)
	if err != nil {
		if errors.Is(err, store.ErrCorruptWatch) {
			a.log.Error("watch list is corrupt; refusing to act on any repository",
				"repo", repo, "err", err)
			return false
		}
		a.log.Warn("could not read watch list; allowing review", "repo", repo, "err", err)
		return true
	}
	if watch.All {
		return true
	}
	for _, watched := range watch.Repos {
		if strings.EqualFold(watched, repo) {
			return true
		}
	}
	return false
}

func (a *App) enqueuePR(repo string, number int, force bool) error {
	return a.enqueuePRAttempt(repo, number, force, 1)
}

// enqueuePRAttempt queues one attempt of a review. attempt is 1 for the first
// run and increments for every requeue of a review that ran out of time.
func (a *App) enqueuePRAttempt(repo string, number int, force bool, attempt int) error {
	key := fmt.Sprintf("%s#%d", repo, number)
	err := a.pool.SubmitOrJoin(key, func(ctx context.Context) {
		jobCtx, cancel := context.WithTimeout(ctx, a.reviewDeadline())
		defer cancel()
		err := a.ReviewPR(jobCtx, repo, number, force)
		if err == nil {
			return
		}
		a.metrics.Failures.Add(1)
		if a.requeueFailed(ctx, repo, number, force, attempt, err) {
			return
		}
		a.log.Error("review failed", "repo", repo, "pr", number, "attempt", attempt, "err", err)
	})
	if err != nil {
		a.log.Warn("review could not be queued", "key", key, "err", err)
	}
	return err
}

// reviewDeadline is how long one review attempt may run.
func (a *App) reviewDeadline() time.Duration {
	if a.reviewTimeout > 0 {
		return a.reviewTimeout
	}
	return reviewTimeout
}

// requeueBackoff is how long to wait before the attempt after attempt. The
// first requeue waits requeueBaseDelay and every further one doubles it, up to
// maxRequeueDelay.
func (a *App) requeueBackoff(attempt int) time.Duration {
	base := a.requeueDelay
	if base <= 0 {
		base = requeueBaseDelay
	}
	if attempt < 1 {
		attempt = 1
	}
	delay := base
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= maxRequeueDelay {
			return maxRequeueDelay
		}
	}
	return delay
}

// requeueFailed requeues a review that failed transiently and reports whether
// it did. The requeue is scheduled off the worker that just finished so the
// PR's queue key is released before the retry is submitted.
func (a *App) requeueFailed(parent context.Context, repo string, number int, force bool, attempt int, err error) bool {
	delay, ok := a.requeueAfter(err, attempt, parent.Err())
	if !ok {
		if isTransientFailure(err) {
			a.log.Error("review failed transiently and will not be retried",
				"repo", repo, "pr", number, "attempt", attempt,
				"max_attempts", maxReviewAttempts, "reason", failureReason(err), "err", err)
		}
		return false
	}
	a.log.Warn("review failed transiently; requeueing with backoff",
		"repo", repo, "pr", number, "attempt", attempt, "reason", failureReason(err),
		"next_attempt", attempt+1, "delay", delay.String())
	go func() {
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-parent.Done():
			// Shutdown (or an operator stop) must not resurrect work that was
			// deliberately dropped.
			a.log.Info("transient review requeue cancelled", "repo", repo, "pr", number)
			return
		case <-t.C:
		}
		if err := a.enqueuePRAttempt(repo, number, force, attempt+1); err != nil {
			a.log.Warn("transient review could not be requeued",
				"repo", repo, "pr", number, "attempt", attempt+1, "err", err)
		}
	}()
	return true
}

// requeueAfter reports whether a failed attempt may be requeued and after how
// long. Only a transient failure is retried: a cancelled run has no useful
// retry, a cancelled parent means shutdown, and a permanent GitHub refusal
// (404, 422, an authorization 403) would fail again. Attempts are capped at
// maxReviewAttempts.
func (a *App) requeueAfter(err error, attempt int, parentErr error) (time.Duration, bool) {
	if parentErr != nil {
		return 0, false
	}
	if !isTransientFailure(err) {
		return 0, false
	}
	if attempt >= maxReviewAttempts {
		return 0, false
	}
	return a.requeueBackoff(attempt), true
}

// isTransientFailure reports whether err is a condition that resolves on its
// own: a GitHub 5xx, a rate-limit rejection (429, or a 403 the client
// recognised as a secondary rate limit), or a network timeout. A cancelled run
// is never transient.
func isTransientFailure(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var apiErr *githubx.Error
	if errors.As(err, &apiErr) {
		return apiErr.Transient()
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr.Timeout()
	}
	return false
}

// failureReason turns a failure into the one-line reason an operator reads in
// the log when a review is not retried again.
func failureReason(err error) string {
	switch {
	case err == nil:
		return "unknown failure"
	case errors.Is(err, context.DeadlineExceeded):
		return "review timed out"
	case errors.Is(err, context.Canceled):
		return "review cancelled"
	}
	var apiErr *githubx.Error
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.RateLimited:
			return fmt.Sprintf("github rate limited (HTTP %d)", apiErr.Status)
		case apiErr.Status >= 500:
			return fmt.Sprintf("github server error (HTTP %d)", apiErr.Status)
		}
		return fmt.Sprintf("github refused the request (HTTP %d)", apiErr.Status)
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "network timeout"
	}
	return err.Error()
}

func (a *App) enqueueCommand(ctx context.Context, repo string, number int, command, actor string) error {
	// review/recheck run the same ReviewPR path as webhook deliveries, so they
	// must share the PR's queue key: two concurrent reviews of one PR race on
	// deletePrevious and the stored review row.
	key := fmt.Sprintf("%s#%d#%s", repo, number, command)
	if fields := strings.Fields(command); len(fields) > 0 {
		cmd := strings.ToLower(fields[0])
		if cmd == "review" || cmd == "recheck" {
			return a.enqueuePR(repo, number, true)
		}
	}
	// Commands are not coalescible: learn/forget mutate the store and
	// explain/summarize post a reply, so collapsing a duplicate into the latest
	// job silently loses work the user asked for. SubmitUnique rejects a
	// duplicate while the same command is queued or running, and the user is
	// told to retry instead of the command vanishing.
	err := a.pool.SubmitUnique(key, func(ctx context.Context) {
		jobCtx, cancel := context.WithTimeout(ctx, reviewTimeout)
		defer cancel()
		if err := a.handleCommandAs(jobCtx, repo, number, command, actor); err != nil {
			a.metrics.Failures.Add(1)
			a.log.Error("command failed", "repo", repo, "pr", number, "command", command, "err", err)
		}
	})
	switch {
	case errors.Is(err, queue.ErrBusy):
		a.log.Info("command already queued or running; asking the user to retry",
			"repo", repo, "pr", number, "command", command)
		if replyErr := a.commandReply(ctx, repo, number, busyMessage(a.cfg.Bot.Handle)); replyErr != nil {
			a.log.Warn("could not post busy reply", "repo", repo, "pr", number, "err", replyErr)
		}
		return nil
	case err != nil:
		a.log.Warn("command could not be queued", "key", key, "err", err)
		return err
	}
	return nil
}

// handleCommand is the single entry point for @handle commands. The webhook
// and the poller both funnel through it so no transport can enqueue a
// privileged command without passing authorization.
func (a *App) handleCommand(ctx context.Context, repo string, number int, command string, sender server.CommandSender) error {
	if !a.watching(ctx, repo) {
		a.log.Debug("ignoring command from unwatched repository", "repo", repo, "pr", number)
		return nil
	}
	// Bot-authored comments are never authorized. Reject them explicitly rather
	// than treating them as trusted, so a future caller cannot reintroduce an
	// authorization bypass by forgetting to filter bots. No reply is posted: a
	// reply to a bot risks a bot-to-bot comment loop.
	if sender.IsBot {
		a.log.Info("command rejected: bot-authored comment",
			"repo", repo, "pr", number, "login", sender.Login)
		return nil
	}
	ok, reason, authErr := a.authorizeSender(ctx, repo, sender)
	if authErr != nil {
		a.log.Warn("authorization check failed; rejecting command",
			"repo", repo, "login", sender.Login, "err", authErr)
		_ = a.commandReply(ctx, repo, number, rejectionMessage(a.cfg.Bot.Handle, "authorization check failed; please retry"))
		return nil
	}
	if !ok {
		a.log.Info("command rejected: sender not authorized",
			"repo", repo, "login", sender.Login, "association", sender.AuthorAssociation,
			"reason", reason)
		_ = a.commandReply(ctx, repo, number, rejectionMessage(a.cfg.Bot.Handle, reason))
		return nil
	}
	return a.enqueueCommand(ctx, repo, number, command, sender.Login)
}

// watermarkPath is the file polling mode uses for its persisted watermark and
// dedupe set. It honours POLLER_WATERMARK_FILE, and falls back to a file next
// to the database for embedders that build Config by hand.
func (a *App) watermarkPath() string {
	if a.cfg.Bot.WatermarkFile != "" {
		return a.cfg.Bot.WatermarkFile
	}
	if a.cfg.Store.Path == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(a.cfg.Store.Path), "poller-watermark.json")
}

// authorizeSender reports whether the commenter may run privileged bot
// commands (learn, forget, review, recheck, explain, summarize). It tries the
// fastest signal first (config allowlist, then author_association from the
// webhook), and falls back to GitHub's collaborator permission endpoint when
// neither signal is conclusive. The reason is returned for the rejection
// reply so users understand why their command did not run.
func (a *App) authorizeSender(ctx context.Context, repo string, sender server.CommandSender) (bool, string, error) {
	if sender.IsBot {
		return false, "bot-authored commands are not accepted", nil
	}
	if sender.Login == "" {
		return false, "missing author identity", nil
	}
	for _, login := range a.cfg.Bot.TrustedLogins {
		if strings.EqualFold(strings.TrimSpace(login), sender.Login) {
			return true, "", nil
		}
	}
	switch strings.ToUpper(sender.AuthorAssociation) {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return true, "", nil
	}
	if a.gh == nil {
		return false, "GitHub client unavailable for permission check", nil
	}
	permission, err := a.gh.GetPermission(ctx, repo, sender.Login)
	if err != nil {
		return false, "", err
	}
	if permission == "admin" || permission == "write" {
		return true, "", nil
	}
	return false, fmt.Sprintf("@%s does not have write access to this repository (your permission is %q)", sender.Login, permission), nil
}

// busyMessage tells the user their command was not accepted because an
// identical command is already queued or running, so nothing is lost silently.
func busyMessage(handle string) string {
	return fmt.Sprintf("@%s that command is already queued or running for this pull request; please try again once it finishes.", handle)
}

// rejectionMessage builds a polite, plain-text reply that names the bot
// handle so a user who reads the message can address the right bot in a
// multi-bot repo. The reason is included verbatim.
func rejectionMessage(handle, reason string) string {
	if reason == "" {
		reason = "your account is not authorized to run this command."
	}
	return fmt.Sprintf("@%s I can't run that command: %s", handle, reason)
}

// ReviewPR reviews one pull request. force skips the already-reviewed check,
// which is what the @bot review command needs.
func (a *App) ReviewPR(ctx context.Context, repo string, number int, force bool) error {
	started := time.Now()
	pr, err := a.gh.GetPullRequest(ctx, repo, number)
	if err != nil {
		return fmt.Errorf("fetch pull request: %w", err)
	}
	if pr.State != "" && pr.State != "open" {
		return nil
	}
	if a.cfg.Bot.SkipDrafts && pr.Draft {
		a.log.Debug("skipping draft PR", "repo", repo, "pr", number)
		return nil
	}

	already, err := a.st.IsReviewed(ctx, repo, number, pr.Head.SHA)
	if err != nil {
		return err
	}
	if already && !force {
		return nil
	}
	if a.metrics != nil {
		defer func() { a.metrics.ObserveReviewDuration(time.Since(started)) }()
	}

	rc := a.repoConfig(ctx, repo)
	prior := a.loadPrior(ctx, repo, number, pr.Head.SHA)
	files, incremental, since, err := a.diffFor(ctx, repo, pr, force, prior)
	if err != nil {
		return err
	}

	parsed, cov := a.parseFiles(files, rc)
	if len(parsed) == 0 {
		a.log.Info("no reviewable files", "repo", repo, "pr", number,
			"removed", cov.Removed, "ignored", cov.Ignored, "unparsable", cov.Unparsable)
		// Nothing was reviewed, but silence is not a status: an agent waiting
		// for a machine block would wait forever. Emit the contract with
		// status "incomplete" so the reader knows this is not a pass.
		reason := "no_reviewable_files"
		if len(files) == 0 {
			reason = review.ReasonEmptyDiff
		}
		if _, err := a.postReview(ctx, repo, pr, force, githubx.ReviewRequest{
			CommitID: pr.Head.SHA,
			Body:     review.IncompleteBlock(number, repo, reason),
			Event:    "COMMENT",
		}); err != nil {
			// A PR with nothing to review must not fail the queue: the record
			// below still marks the head as handled.
			a.log.Warn("could not post empty-diff machine block",
				"repo", repo, "pr", number, "reason", reason, "err", err)
		}
		if err := a.st.SaveReview(ctx, &store.Review{
			Repo: repo, PR: number, HeadSHA: pr.Head.SHA, Verdict: "skipped",
			MachineJSON: string(incompleteJSON(number, repo, reason)),
		}); err != nil {
			return err
		}
		// A skipped review is neither a pass nor a failure, so the check run is
		// neutral. It still has to exist: a required check that never reports
		// leaves the pull request stuck on "Expected".
		a.publishCheckRun(ctx, repo, checkRunInput{HeadSHA: pr.Head.SHA, Skipped: true})
		return nil
	}

	meta := metaOf(pr)
	// A verdict computed on part of a diff is not a verdict on the PR, so any
	// file or hunk the review did not see makes the machine status incomplete.
	truncated := len(files) > a.cfg.Bot.MaxFiles || cov.Incomplete()
	if cov.Removed+cov.Ignored+cov.Unparsable+cov.Skipped > 0 || cov.LinesTrunc {
		a.log.Info("review coverage", "repo", repo, "pr", number,
			"removed", cov.Removed, "ignored", cov.Ignored, "unparsable", cov.Unparsable,
			"skipped", cov.Skipped, "lines_truncated", cov.LinesTrunc, "truncated", truncated)
	}
	manifest := manifestOf(parsed)
	system := review.SystemPrompt(rc)
	if a.contextConfig().LearningsEnabled() {
		paths := make([]string, 0, len(parsed))
		for _, f := range parsed {
			paths = append(paths, f.Path)
		}
		if learned, lerr := a.st.ApplicableLearnings(ctx, repo, paths); lerr == nil {
			texts := make([]string, 0, len(learned))
			ids := make([]int64, 0, len(learned))
			for _, l := range learned {
				texts = append(texts, l.Text)
				ids = append(ids, l.ID)
			}
			system = review.SystemPromptWithLearnings(rc, texts)
			// Record which rules were actually injected so the dashboard's
			// hits column is not a permanently dead counter.
			a.st.TouchLearnings(ctx, ids)
		} else {
			a.log.Debug("could not load learnings", "repo", repo, "err", lerr)
		}
	}
	chunks := diff.ChunkFiles(parsed, min(a.cfg.LLM.ChunkChars, maxSectionChars))

	// On an incremental re-review, blocking findings the new commits did not
	// touch stay open; otherwise an unfixed blocker would silently approve.
	var priorOpen, carried, touchedResolved []review.Finding
	if incremental {
		priorOpen = priorFindings(prior)
		var head headTree
		if len(priorOpen) > 0 {
			head = a.headTree(ctx, repo, pr.Head.SHA)
		}
		carried, touchedResolved = carryForward(priorOpen, parsed, head, rc.BlockOn)
	}

	var findings []review.Finding
	var dropped []review.Dropped
	modelUsed := ""
	var promptTokens, completionTokens, contextFiles, contextChars int
	var contextMS int64

	// Small models are slow and error-prone per call, so pack multiple files
	// into each section. One bad section must not discard the whole review.
	sections := batchChunks(chunks, min(a.cfg.LLM.ChunkChars, maxSectionChars))
	failed := 0
	partial := truncated
	maxOut := a.cfg.LLM.MaxTokens
	if maxOut < 8192 {
		maxOut = 8192
	}

	for i, batch := range sections {
		var text strings.Builder
		truncatedChunk := false
		for _, ch := range batch {
			text.WriteString(diff.RenderNumberedHunks(ch.File, ch.Hunks))
			text.WriteByte('\n')
			truncatedChunk = truncatedChunk || ch.Truncated
		}
		partial = partial || truncatedChunk

		repoCtx, cstats := a.sectionContext(ctx, repo, pr.Base.SHA, batch)
		if repoctxMax := a.contextConfig().MaxTotalChars; repoctxMax > 0 && repoCtx != "" {
			remaining := repoctxMax - contextChars
			if remaining <= 0 {
				repoCtx = ""
			} else if len(repoCtx) > remaining {
				repoCtx = truncateContext(repoCtx, remaining)
			}
		}
		contextChars += len(repoCtx)
		contextFiles += cstats.Files
		contextMS += cstats.IndexMS

		user := review.UserPromptWithPrior(meta, manifest, repoCtx, text.String(),
			i, len(sections), truncatedChunk, incremental, priorOpen)

		a.metrics.LLMCalls.Add(1)
		res, err := a.lm.JSON(ctx, system, user, llm.Options{MaxTokens: maxOut})
		if err != nil {
			failed++
			partial = true
			a.log.Warn("review section failed; continuing with the rest",
				"repo", repo, "pr", number, "section", i+1, "of", len(sections), "err", err)
			continue
		}
		modelUsed = res.Model
		promptTokens += res.Usage.PromptTokens
		completionTokens += res.Usage.CompletionTokens

		parsedFindings, parseDrops, err := review.ParseFindings(res.Raw)
		if err != nil {
			failed++
			partial = true
			a.log.Warn("review section returned unparsable findings; continuing",
				"repo", repo, "pr", number, "section", i+1, "of", len(sections), "err", err)
			continue
		}
		kept, drops := review.Validate(parsedFindings, parsed, rc.MaxFindings)
		findings = append(findings, kept...)
		dropped = append(dropped, parseDrops...)
		dropped = append(dropped, drops...)

		a.log.Info("section reviewed",
			"repo", repo, "pr", number, "section", i+1, "of", len(sections),
			"model", res.Model, "findings", len(kept), "dropped", len(parseDrops)+len(drops))
	}

	if failed == len(sections) {
		reason := fmt.Sprintf("all %d review sections failed", len(sections))
		a.reportReviewFailure(ctx, repo, number, reason)
		return fmt.Errorf("%s", reason)
	}

	limit := rc.MaxFindings
	if a.cfg.LLM.MaxFindings > 0 && a.cfg.LLM.MaxFindings < limit {
		limit = a.cfg.LLM.MaxFindings
	}
	findings, more := review.Validate(findings, parsed, limit)
	dropped = append(dropped, more...)

	// Tool-use step: verify externally checkable claims against web sources
	// before the verdict is computed. Local logic findings are never sent.
	var evidenceDropped []review.Dropped
	findings, evidenceDropped = a.verifyFindings(ctx, meta, findings)
	dropped = append(dropped, evidenceDropped...)

	findings = mergeCarried(findings, carried)
	var resolvedList []string
	if incremental {
		resolvedList = resolvedFingerprints(priorOpen, findings, parsed, touchedResolved)
	}

	// Waivers are durable across rounds: a finding a maintainer accepted must
	// not block the verdict or an auto-merge, but it stays in the summary so the
	// acceptance is visible and reviewable.
	findings = a.applyStoredWaivers(ctx, repo, number, findings)

	// Sort by severity before choosing inline comments, so the 50-comment
	// budget goes to the most important findings, not the first files.
	sort.SliceStable(findings, func(i, j int) bool {
		return severityOrder(findings[i].Severity) > severityOrder(findings[j].Severity)
	})

	verdict := review.Decide(findings, rc.BlockOn)
	if a.metrics != nil {
		for _, f := range findings {
			a.metrics.ObserveFinding(string(f.Severity), f.Category)
		}
	}

	// Carried findings anchor to the previous head, so their lines are not in
	// this incremental diff and an inline comment would 422. They must not
	// consume the inline budget either, so the count matches what GitHub shows.
	comments := inlineComments(findings)

	summaryIn := review.SummaryInput{
		Meta:           meta,
		Findings:       findings,
		Verdict:        verdict,
		Dropped:        len(dropped),
		DroppedReasons: droppedReasons(dropped),
		Model:          modelUsed,
		Handle:         a.cfg.Bot.Handle,
		Truncated:      truncated,
		Failed:         failed,
		Sections:       len(sections),
		Incremental:    incremental,
		SinceSHA:       since,
		ResolvedIDs:    resolvedList,
		InlinePosted:   len(comments),
		Commit:         pr.Head.SHA,
		Duration:       time.Since(started),
		RepoURL:        a.cfg.Bot.RepoURL,
		Now:            started,
	}
	summary := review.Summary(summaryIn)
	if len(summary) > maxBodyChars {
		summary = clampBody(summary)
	}

	event := review.ReviewEvent(verdict.Decision, a.cfg.Bot.AutoApprove)
	reviewID, err := a.postReview(ctx, repo, pr, force, githubx.ReviewRequest{
		CommitID: pr.Head.SHA, Body: summary, Event: event, Comments: comments,
	})
	if err != nil {
		return err
	}

	findingsJSON, _ := json.Marshal(findings)
	saved := &store.Review{
		Repo: repo, PR: number, Title: pr.Title, URL: pr.HTMLURL,
		HeadSHA: pr.Head.SHA, ReviewID: reviewID, State: "open",
		Verdict: verdict.Decision, Findings: len(findings), Model: modelUsed,
		FindingsJSON: string(findingsJSON), DurationMS: time.Since(started).Milliseconds(),
		PromptTokens: promptTokens, CompletionTokens: completionTokens,
		ContextFiles: contextFiles, ContextChars: contextChars, ContextMS: contextMS,
		Files: len(parsed), Additions: additionsOf(parsed), Deletions: deletionsOf(parsed),
		MachineJSON: string(review.MachineJSON(summaryIn)),
	}
	if err := a.st.SaveReview(ctx, saved); err != nil {
		return err
	}

	// The JSON blob above is the compatibility record; the lifecycle tables are
	// the durable per-finding history keyed by fingerprint and review id.
	a.recordFindingRound(ctx, saved.ID, repo, number, pr.Head.SHA, findings)

	// Publish the verdict as a check run on the reviewed commit before the merge
	// decision, so a branch protection rule on `ekravo-review` sees the result and
	// the auto-merge gate reads this round's conclusion rather than a stale one.
	a.publishCheckRun(ctx, repo, checkRunInput{
		HeadSHA: pr.Head.SHA, BlockOn: rc.BlockOn, Findings: findings,
	})

	if a.maybeAutoMerge(ctx, repo, pr, verdict, partial) {
		if err := a.st.MarkMerged(ctx, repo, number, pr.Head.SHA); err != nil {
			a.log.Warn("auto-merge: could not record merge", "repo", repo, "pr", number, "err", err)
		}
	}

	a.metrics.Reviews.Add(1)
	a.log.Info("review posted",
		"repo", repo, "pr", number, "verdict", verdict.Decision,
		"findings", len(findings), "model", modelUsed,
		"incremental", incremental, "since", since)
	return nil
}

// incompleteJSON marshals the machine contract for a review that covered
// nothing so the dashboard can expose the same status the PR body carries.
func incompleteJSON(pr int, repo, reason string) []byte {
	data, err := json.Marshal(review.IncompleteMachine(pr, repo, reason))
	if err != nil {
		return nil
	}
	return data
}

// reportReviewFailure makes an incomplete review visible on the pull request
// instead of leaving the author with no signal. The message deliberately does
// not mention the bot handle so it cannot trigger a command loop.
func (a *App) reportReviewFailure(ctx context.Context, repo string, number int, reason string) {
	body := review.FailureBlock(number, repo, reason) +
		fmt.Sprintf("\n## 🔎 Ekravo Review — review failed\n\nI could not complete this review: %s. Nothing was approved or merged. Run the review command again to retry.\n", reason)
	if _, err := a.gh.CreateIssueComment(ctx, repo, number, body); err != nil {
		a.log.Warn("could not post review failure comment", "repo", repo, "pr", number, "err", err)
	}
}

// canAutoMerge is deliberately strict: an approving review of the exact same
// commit, an open non-draft PR, GitHub reporting it mergeable and clean, and a
// green CI verdict for that commit.
func canAutoMerge(pr *githubx.PullRequest, sha string, ci githubx.CIState) bool {
	return pr != nil &&
		pr.State == "open" &&
		!pr.Draft &&
		pr.Head.SHA == sha &&
		pr.Mergeable != nil && *pr.Mergeable &&
		pr.MergeableState == "clean" &&
		ciAllowsMerge(ci)
}

// ciAllowsMerge reports whether a CI verdict permits an auto-merge. Auto-merge
// now requires CI to report success for the reviewed commit: a pending run may
// still fail, a state this client does not recognise must never be treated as
// green, and CIStateNone (GitHub reported no statuses and no check runs) is
// absence of evidence, not evidence of a pass. A repository without CI
// therefore never auto-merges; configure a check for the bot's own
// `ekravo-review` check run to opt in.
func ciAllowsMerge(ci githubx.CIState) bool {
	return ci == githubx.CIStateSuccess
}

// headCI returns the combined CI verdict for sha, asking GitHub at most once
// per SHA per gate.
func (a *App) headCI(ctx context.Context, gate *ciGate, repo, sha string) (githubx.CIStatus, error) {
	key := strings.ToLower(repo) + "@" + sha
	if status, ok := gate.get(key); ok {
		return status, nil
	}
	status, err := a.gh.GetCommitCI(ctx, repo, sha)
	if err != nil {
		return githubx.CIStatus{}, err
	}
	gate.put(key, status)
	return status, nil
}

func autoMergeEligible(verdict review.Verdict, partial bool) bool {
	return !partial && verdict.Decision == "approve"
}

func (a *App) maybeAutoMerge(ctx context.Context, repo string, pr *githubx.PullRequest, verdict review.Verdict, partial bool) bool {
	if !a.cfg.Bot.AutoMerge {
		return false
	}
	if !autoMergeEligible(verdict, partial) {
		a.log.Info("auto-merge skipped: review is not a complete approval",
			"repo", repo, "pr", pr.Number, "verdict", verdict.Decision, "partial", partial)
		return false
	}

	current := pr
	gate := a.ci
	if gate == nil {
		// An App built by hand (a test, an embedder) gets a gate that lives for
		// this decision only.
		gate = newCIGate(ciCacheTTL)
	}
	ci, err := a.headCI(ctx, gate, repo, pr.Head.SHA)
	if err != nil {
		// Failing closed: a verdict the bot could not read is not a green one.
		a.log.Warn("auto-merge skipped: could not read the head commit's CI status",
			"repo", repo, "pr", pr.Number, "sha", pr.Head.SHA, "err", err)
		return false
	}
	if !ciAllowsMerge(ci.State) {
		a.log.Info("auto-merge skipped: CI is not green",
			"repo", repo, "pr", pr.Number, "sha", pr.Head.SHA, "ci", ci.State,
			"failing", ci.Failing, "pending", ci.Pending)
		return false
	}

	for attempt := 0; attempt < 3; attempt++ {
		if canAutoMerge(current, pr.Head.SHA, ci.State) {
			break
		}
		// GitHub computes mergeability asynchronously; give it a moment.
		if current.Mergeable == nil || current.MergeableState == "" || current.MergeableState == "unknown" {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(2 * time.Second):
			}
			refreshed, err := a.gh.GetPullRequest(ctx, repo, pr.Number)
			if err != nil {
				a.log.Warn("auto-merge: refresh PR failed", "repo", repo, "pr", pr.Number, "err", err)
				return false
			}
			current = refreshed
			continue
		}
		a.log.Info("auto-merge skipped: PR is not clean",
			"repo", repo, "pr", pr.Number, "state", current.MergeableState)
		return false
	}

	if !canAutoMerge(current, pr.Head.SHA, ci.State) {
		a.log.Info("auto-merge skipped: PR is not mergeable",
			"repo", repo, "pr", pr.Number, "state", current.MergeableState)
		return false
	}

	sha, err := a.gh.MergePullRequest(ctx, repo, pr.Number, githubx.MergeRequest{
		SHA:           pr.Head.SHA,
		MergeMethod:   a.cfg.Bot.AutoMergeMethod,
		CommitTitle:   pr.Title,
		CommitMessage: "Auto-merged by Ekravo Review after a clean review.",
	})
	if err != nil {
		a.log.Warn("auto-merge failed", "repo", repo, "pr", pr.Number, "err", err)
		return false
	}
	a.metrics.Merges.Add(1)
	a.log.Info("auto-merged", "repo", repo, "pr", pr.Number,
		"merge_sha", sha, "method", a.cfg.Bot.AutoMergeMethod)
	return true
}

// postReview posts the new review and only then removes the review it
// supersedes. Deleting first would leave the pull request with no review at
// all when the post fails, so this order is load-bearing.
func (a *App) postReview(ctx context.Context, repo string, pr *githubx.PullRequest, force bool, req githubx.ReviewRequest) (int64, error) {
	reviewID, err := a.createReview(ctx, repo, pr.Number, req)
	if err != nil {
		return 0, err
	}
	a.deletePrevious(ctx, repo, pr, force)
	return reviewID, nil
}

// createReview posts the review, relaxing the request when GitHub rejects the
// inline comments or the gating event. When the batched review is rejected but
// the summary-only retry succeeds, every inline comment is posted individually
// so a single bad anchor cannot discard the whole set of comments.
func (a *App) createReview(ctx context.Context, repo string, number int, req githubx.ReviewRequest) (int64, error) {
	comments := req.Comments
	fallback := false

	reviewID, err := a.gh.CreateReview(ctx, repo, number, req)
	if err != nil && len(comments) > 0 {
		a.log.Warn("inline comments rejected; retrying with summary only", "repo", repo, "pr", number, "err", err)
		fallback = true
		req.Comments = nil
		reviewID, err = a.gh.CreateReview(ctx, repo, number, req)
	}
	if err != nil && req.Event != "COMMENT" {
		a.log.Warn("gated review rejected; retrying as COMMENT", "repo", repo, "pr", number, "err", err)
		req.Event = "COMMENT"
		reviewID, err = a.gh.CreateReview(ctx, repo, number, req)
	}
	if err != nil {
		return 0, fmt.Errorf("create review: %w", err)
	}

	if fallback {
		posted := a.postInlineComments(ctx, repo, number, req.CommitID, comments)
		if posted < len(comments) {
			a.log.Warn("inline comments only partially posted",
				"repo", repo, "pr", number, "posted", posted, "attempted", len(comments))
		} else {
			a.log.Info("inline comments posted individually",
				"repo", repo, "pr", number, "posted", posted)
		}
	}
	return reviewID, nil
}

// postInlineComments posts each comment on its own and returns how many
// succeeded. Failures are logged per comment and never abort the review: the
// summary has already been posted, so the best-effort contract is to keep the
// comments that GitHub accepts and make the partial result observable.
func (a *App) postInlineComments(ctx context.Context, repo string, number int, commitID string, comments []githubx.ReviewComment) int {
	posted := 0
	for _, c := range comments {
		if ctx.Err() != nil {
			break
		}
		if _, err := a.gh.CreateReviewComment(ctx, repo, number, commitID, c); err != nil {
			a.log.Warn("could not post inline comment",
				"repo", repo, "pr", number, "path", c.Path, "line", c.Line, "err", err)
			continue
		}
		posted++
	}
	return posted
}

// inlineComments selects the findings that get an inline comment. Carried
// findings anchor to the previous head, so their lines are not in this diff and
// an inline comment would 422; they must not consume the inline budget either.
func inlineComments(findings []review.Finding) []githubx.ReviewComment {
	comments := make([]githubx.ReviewComment, 0, min(len(findings), maxInline))
	for _, f := range findings {
		if len(comments) >= maxInline {
			break
		}
		if f.Carried {
			continue
		}
		comments = append(comments, githubx.ReviewComment{
			Path: f.File, Line: f.Line, Side: "RIGHT", Body: review.InlineBody(f),
		})
	}
	return comments
}

// deletePrevious removes a stale review only when re-reviewing the SAME head
// (a forced recheck), where keeping both would duplicate findings on identical
// lines. When the head moved, the previous review stays: it is the visible
// history an agent compares rounds against, and the new review's machine block
// reports which finding IDs were resolved. GitHub counts only the latest
// review per reviewer for gating, so an old REQUEST_CHANGES cannot block a
// later APPROVE.
func (a *App) deletePrevious(ctx context.Context, repo string, pr *githubx.PullRequest, force bool) {
	prev, ok, err := a.st.LatestReview(ctx, repo, pr.Number)
	if err != nil || !ok || prev.ReviewID == 0 || prev.HeadSHA != pr.Head.SHA || !force {
		return
	}
	if err := a.gh.DeleteReview(ctx, repo, pr.Number, prev.ReviewID); err != nil {
		a.log.Warn("could not delete previous review", "repo", repo, "pr", pr.Number, "err", err)
	}
}

// diffFor picks an incremental comparison when the PR moved since the last
// review, otherwise the full diff. Empty legacy SHAs always mean full diff.
// prior may be nil; it is the already-loaded previous review record.
func (a *App) diffFor(ctx context.Context, repo string, pr *githubx.PullRequest, force bool, prior *store.Review) ([]githubx.ChangedFile, bool, string, error) {
	if prior == nil {
		prior = a.loadPrior(ctx, repo, pr.Number, pr.Head.SHA)
	}

	if prev := prior; !force && prev != nil && prev.HeadSHA != "" && prev.HeadSHA != pr.Head.SHA && a.cfg.Bot.RecheckUpdated {
		files, err := a.gh.CompareFiles(ctx, repo, prev.HeadSHA, pr.Head.SHA)
		if err == nil && len(files) > 0 {
			return files, true, prev.HeadSHA, nil
		}
		if err != nil {
			a.log.Warn("incremental comparison failed; using full diff", "repo", repo, "pr", pr.Number, "err", err)
		}
	}

	files, err := a.gh.ListChangedFiles(ctx, repo, pr.Number)
	if err != nil {
		return nil, false, "", fmt.Errorf("list changed files: %w", err)
	}
	return files, false, "", nil
}

// fileCoverage records what a review pass did not look at, so the review can
// say so instead of reporting a pass on part of the diff.
type fileCoverage struct {
	Removed    int  // files the PR deletes: nothing left to review
	Unparsable int  // patches that were empty (binary or rename-only) or unreadable
	Ignored    int  // files excluded by the ignore patterns
	Skipped    int  // files dropped by the MaxFiles limit
	LinesTrunc bool // a hunk was cut by MaxLinesPerFile
}

// Incomplete reports whether part of the diff went unreviewed for a reason
// that must keep the machine status at incomplete. Deleted and ignored files
// are counted for the log but cannot hide a defect: there is nothing in them
// to review.
func (c fileCoverage) Incomplete() bool {
	return c.Unparsable > 0 || c.Skipped > 0 || c.LinesTrunc
}

func (a *App) parseFiles(files []githubx.ChangedFile, rc *config.RepoConfig) ([]*diff.File, fileCoverage) {
	patterns := append(append([]string{}, a.cfg.Bot.IgnorePatterns...), rc.IgnorePatterns...)
	out := make([]*diff.File, 0, len(files))
	var cov fileCoverage

	for _, cf := range files {
		if cf.Status == "removed" {
			cov.Removed++
			continue
		}
		if ignored(cf.Filename, patterns) {
			cov.Ignored++
			continue
		}
		if len(out) >= a.cfg.Bot.MaxFiles {
			cov.Skipped++
			continue
		}
		if strings.TrimSpace(cf.Patch) == "" {
			// Binary files and pure renames carry no patch, so nothing in them
			// is reviewed; count them rather than pretending they passed.
			cov.Unparsable++
			a.log.Debug("no patch to review", "file", cf.Filename, "status", cf.Status)
			continue
		}
		f, err := diff.ParseFilePatch(cf.Filename, cf.Status, cf.Patch)
		if err != nil {
			cov.Unparsable++
			a.log.Warn("could not parse file patch", "file", cf.Filename, "err", err)
			continue
		}
		// GitHub reports a rename's source path only on the file record, not in
		// the patch, so fill it in for carry-forward to follow the rename.
		if f.OldPath == "" && cf.PreviousFilename != "" && cf.PreviousFilename != cf.Filename {
			f.OldPath = cf.PreviousFilename
		}
		if trimLines(f, a.cfg.Bot.MaxLinesPerFile) {
			cov.LinesTrunc = true
		}
		out = append(out, f)
	}
	if cov.Skipped > 0 {
		a.log.Warn("file limit reached; remaining files not reviewed",
			"limit", a.cfg.Bot.MaxFiles, "skipped", cov.Skipped)
	}
	return out, cov
}

// headTree lists the paths that exist at sha so carryForward can tell a file
// the incremental diff did not touch from a file the PR deleted or renamed
// away. It returns nil when the tree cannot be read or GitHub truncated the
// listing: absence from an unknown or partial tree is not proof of deletion,
// and a listing failure must never resolve a blocker.
func (a *App) headTree(ctx context.Context, repo, sha string) headTree {
	res, err := a.gh.ListTreeResult(ctx, repo, sha)
	if err != nil {
		a.log.Warn("could not list the head tree; carrying findings whose files are missing from the diff",
			"repo", repo, "sha", sha, "err", err)
		return nil
	}
	if res.Truncated {
		a.log.Warn("head tree listing is truncated; carrying findings whose files are missing from the diff",
			"repo", repo, "sha", sha)
		return nil
	}
	tree := make(headTree, len(res.Entries))
	for _, e := range res.Entries {
		if !e.Dir {
			tree[e.Path] = true
		}
	}
	return tree
}

// batchChunks groups consecutive per-file chunks into sections that fit the
// character budget, so a 50-file PR takes a handful of model calls rather than
// one call per file. Findings still validate against the full parsed file set.
func batchChunks(chunks []diff.Chunk, maxChars int) [][]diff.Chunk {
	if maxChars <= 0 {
		maxChars = 120_000
	}
	var out [][]diff.Chunk
	var cur []diff.Chunk
	chars := 0
	for _, ch := range chunks {
		if len(cur) > 0 && chars+ch.Chars > maxChars {
			out = append(out, cur)
			cur = nil
			chars = 0
		}
		cur = append(cur, ch)
		chars += ch.Chars
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// trimLines cuts a file's hunks down to max lines and reports whether it cut
// anything, so the caller can mark the review incomplete instead of silently
// reviewing part of a file. Counts are recomputed for a sliced hunk so line
// anchors stay correct.
func trimLines(f *diff.File, max int) bool {
	if max <= 0 {
		return false
	}
	truncated := false
	count := 0
	kept := f.Hunks[:0]
	for _, h := range f.Hunks {
		if count >= max {
			truncated = true
			break
		}
		remaining := max - count
		if len(h.Lines) > remaining {
			h.Lines = h.Lines[:remaining]
			h.OldCount, h.NewCount = 0, 0
			for _, l := range h.Lines {
				if l.Kind != diff.Added {
					h.OldCount++
				}
				if l.Kind != diff.Removed {
					h.NewCount++
				}
			}
			truncated = true
		}
		count += len(h.Lines)
		kept = append(kept, h)
	}
	f.Hunks = kept
	return truncated
}

func ignored(name string, patterns []string) bool {
	base := pathpkg.Base(name)
	for _, p := range patterns {
		if ok, _ := pathpkg.Match(p, name); ok {
			return true
		}
		if ok, _ := pathpkg.Match(p, base); ok {
			return true
		}
	}
	return false
}

func (a *App) repoConfig(ctx context.Context, repo string) *config.RepoConfig {
	if v, ok := a.configs.Load(repo); ok {
		if entry, ok := v.(cachedConfig); ok && time.Now().Before(entry.expires) {
			return entry.cfg
		}
	}

	rc := config.DefaultRepoConfig()
	data, err := a.gh.GetFile(ctx, repo, ".ekravo.yml")
	switch {
	case err == nil:
		parsed, perr := config.ParseRepoConfig(data)
		if perr != nil {
			a.log.Warn("invalid .ekravo.yml; using defaults", "repo", repo, "err", perr)
		} else {
			rc = parsed
		}
	case errors.Is(err, githubx.ErrNotFound):
		// no per-repo config
	default:
		a.log.Warn("could not read .ekravo.yml", "repo", repo, "err", err)
	}

	a.configs.Store(repo, cachedConfig{cfg: rc, expires: time.Now().Add(configTTL)})
	return rc
}

// HandleCommand executes @bot review|explain|summarize|recheck|learn|forget|learnings|waive.
// It runs without a sender identity, so commands that record who acted (waive)
// attribute the action to "unknown"; the transport path uses
// handleCommandAs, which carries the authenticated login.
func (a *App) HandleCommand(ctx context.Context, repo string, number int, command string) error {
	return a.handleCommandAs(ctx, repo, number, command, "")
}

// handleCommandAs is HandleCommand with the authenticated sender, so a command
// that records who acted persists a real login.
func (a *App) handleCommandAs(ctx context.Context, repo string, number int, command, actor string) error {
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return fmt.Errorf("empty command")
	}
	cmd := strings.ToLower(fields[0])
	args := strings.TrimSpace(strings.TrimPrefix(command, fields[0]))

	switch cmd {
	case "review", "recheck":
		return a.ReviewPR(ctx, repo, number, true)
	case "explain", "summarize":
		return a.commandResponse(ctx, repo, number, cmd)
	case "learn":
		if args == "" {
			return a.commandReply(ctx, repo, number, "Usage: `@"+a.cfg.Bot.Handle+" learn <rule>`. The rule is stored for this repository only.")
		}
		if _, err := a.st.AddLearning(ctx, repo, "", args, "chat"); err != nil {
			return err
		}
		return a.commandReply(ctx, repo, number, "Learned. Future reviews of this repository will apply it when relevant.")
	case "forget":
		id, err := strconv.ParseInt(strings.TrimSpace(args), 10, 64)
		if err != nil || id <= 0 {
			return a.commandReply(ctx, repo, number, "Usage: `@"+a.cfg.Bot.Handle+" forget <id>` (see `"+a.cfg.Bot.Handle+" learnings`).")
		}
		ok, err := a.st.DeleteLearning(ctx, repo, id)
		if err != nil {
			return err
		}
		if !ok {
			return a.commandReply(ctx, repo, number, fmt.Sprintf("No learning `%d` in this repository.", id))
		}
		return a.commandReply(ctx, repo, number, fmt.Sprintf("Forgot learning `%d`.", id))
	case "learnings":
		list, err := a.st.ListLearnings(ctx, repo, true)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			return a.commandReply(ctx, repo, number, "No learnings stored for this repository.")
		}
		var b strings.Builder
		b.WriteString("## 🧠 Repository learnings\n\n")
		for _, l := range list {
			state := "on"
			if !l.Enabled {
				state = "off"
			}
			fmt.Fprintf(&b, "- `%d` [%s] %s\n", l.ID, state, l.Text)
		}
		return a.commandReply(ctx, repo, number, b.String())
	case "waive":
		return a.waiveFinding(ctx, repo, number, args, actor)
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func (a *App) commandReply(ctx context.Context, repo string, number int, body string) error {
	_, err := a.gh.CreateIssueComment(ctx, repo, number, body)
	return err
}

func (a *App) commandResponse(ctx context.Context, repo string, number int, command string) error {
	pr, err := a.gh.GetPullRequest(ctx, repo, number)
	if err != nil {
		return err
	}
	rc := a.repoConfig(ctx, repo)
	files, err := a.gh.ListChangedFiles(ctx, repo, number)
	if err != nil {
		return err
	}
	parsed, _ := a.parseFiles(files, rc)

	var b strings.Builder
	for _, f := range parsed {
		b.WriteString(diff.RenderHunks(f, f.Hunks))
	}
	text := b.String()
	if len(text) > a.cfg.LLM.ChunkChars {
		text = text[:a.cfg.LLM.ChunkChars] + "\n… (truncated)"
	}

	meta := metaOf(pr)
	var system, user, title string
	if command == "explain" {
		system, user = review.ExplainPrompt(meta, text)
		title = "Explanation"
	} else {
		system, user = review.SummarizePrompt(meta, text)
		title = "Summary"
	}

	a.metrics.LLMCalls.Add(1)
	res, err := a.lm.Chat(ctx, system, user, llm.Options{MaxTokens: 900})
	if err != nil {
		return err
	}

	body := fmt.Sprintf("## 🔎 Ekravo Review %s\n\n%s\n\n---\n\n%s",
		title, res.Content, review.CommandsFooter(a.cfg.Bot.Handle))
	_, err = a.gh.CreateIssueComment(ctx, repo, number, body)
	return err
}

func metaOf(pr *githubx.PullRequest) review.Meta {
	labels := make([]string, 0, len(pr.Labels))
	for _, l := range pr.Labels {
		labels = append(labels, l.Name)
	}
	return review.Meta{
		Number:       pr.Number,
		Repo:         pr.Base.Repo.FullName,
		URL:          pr.HTMLURL,
		Title:        pr.Title,
		Body:         pr.Body,
		Author:       pr.User.Login,
		Base:         pr.Base.Ref,
		Head:         pr.Head.Ref,
		Commits:      pr.Commits,
		ChangedFiles: pr.ChangedFiles,
		Additions:    pr.Additions,
		Deletions:    pr.Deletions,
		Labels:       labels,
	}
}

func manifestOf(files []*diff.File) string {
	summaries := make([]review.FileSummary, 0, len(files))
	for _, f := range files {
		summaries = append(summaries, review.FileSummary{
			Path: f.Path, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions,
			Language: f.Meta.Language, Role: f.Meta.Role, Generated: f.Meta.Generated,
		})
	}
	return review.Manifest(summaries)
}

// clampBody truncates a rendered review body on a rune boundary and appends a
// visible marker so the reader knows the text was cut. Cutting at a raw byte
// offset would split a multi-byte rune and post invalid UTF-8.
func clampBody(body string) string {
	if len(body) <= maxBodyChars {
		return body
	}
	return truncateBytes(body, maxBodyChars) + "\n\n… (review body truncated)"
}

// truncateContext cuts at a line boundary so a reference header is never
// followed by a half line, and never splits a UTF-8 sequence when the window
// contains no newline.
func truncateContext(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := truncateBytes(s, max)
	if i := strings.LastIndexByte(cut, '\n'); i > 0 {
		cut = cut[:i+1]
	}
	return cut
}

// truncateBytes cuts s to at most n bytes without splitting a UTF-8 rune.
func truncateBytes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	// Walk back from the byte limit to a valid UTF-8 rune start.
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// sectionContext retrieves validated reference code for one section. Shadow
// mode builds and measures it without sending it, so rollout can be judged on
// real repositories before a prompt changes.
func (a *App) sectionContext(ctx context.Context, repo, sha string, chunks []diff.Chunk) (string, repocontext.Stats) {
	mode := a.contextConfig().Mode
	if a.context == nil || mode == "off" {
		return "", repocontext.Stats{}
	}
	seen := map[string]bool{}
	files := make([]*diff.File, 0, len(chunks))
	for _, ch := range chunks {
		if ch.File == nil || seen[ch.File.Path] {
			continue
		}
		seen[ch.File.Path] = true
		files = append(files, ch.File)
	}

	text, stats := a.context.Context(ctx, repo, sha, files)
	if mode == "shadow" {
		if text != "" {
			a.log.Info("context shadow", "repo", repo, "files", stats.Files,
				"chars", stats.Chars, "symbols", stats.Symbols,
				"cached", stats.Cached, "partial", stats.Partial)
		}
		return "", stats
	}
	if stats.Partial {
		a.log.Info("context is partial", "repo", repo, "source", stats.IndexSource)
	}
	return text, stats
}

// contextConfig returns the context settings with the documented defaults
// applied, so a hand-built Config cannot disable the engine by leaving fields
// at their zero value.
func (a *App) contextConfig() config.Context {
	return a.cfg.Context.WithDefaults()
}

func additionsOf(files []*diff.File) int {
	total := 0
	for _, f := range files {
		total += f.Additions
	}
	return total
}

func deletionsOf(files []*diff.File) int {
	total := 0
	for _, f := range files {
		total += f.Deletions
	}
	return total
}
