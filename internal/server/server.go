// Package server exposes the GitHub webhook endpoint plus health and metrics.
package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
	"github.com/ekravo/Ekravo-review/v2/internal/webui"
)

const maxWebhookBytes = 5 << 20

const (
	// deliveryTTL bounds how long a webhook delivery ID is remembered. GitHub
	// redelivers within minutes; an hour is comfortably longer.
	deliveryTTL = time.Hour
	// maxDeliveries caps the dedupe map so a flood of unique deliveries cannot
	// grow it without bound.
	maxDeliveries = 4096
)

// deliveryCache remembers recently handled X-GitHub-Delivery IDs so a
// redelivery of an event we already accepted is a no-op instead of a second
// review.
type deliveryCache struct {
	mu        sync.Mutex
	now       func() time.Time
	ttl       time.Duration
	max       int
	seen      map[string]time.Time
	lastSweep time.Time
	sweeps    int
}

func newDeliveryCache(ttl time.Duration, max int) *deliveryCache {
	if ttl <= 0 {
		ttl = deliveryTTL
	}
	if max <= 0 {
		max = maxDeliveries
	}
	return &deliveryCache{now: time.Now, ttl: ttl, max: max, seen: map[string]time.Time{}}
}

// claim records id and reports whether it is new. A duplicate returns false.
func (c *deliveryCache) claim(id string) bool {
	if id == "" {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	// The expiry pass is amortised: a full walk of the map runs at most once
	// per ttl/4 instead of on every delivery, so a webhook flood is not
	// serialised behind an O(len(seen)) scan per claim. Expired entries are
	// still evicted within a quarter of the TTL, and the duplicate check below
	// treats a stale entry as absent, so dedupe stays exact between sweeps.
	if interval := c.sweepInterval(); c.lastSweep.IsZero() || now.Sub(c.lastSweep) > interval {
		c.sweepLocked(now)
		c.lastSweep = now
	}
	if at, dup := c.seen[id]; dup {
		if now.Before(at.Add(c.ttl)) {
			return false
		}
		// An expired entry for this same id is about to be overwritten in
		// place, so the map cannot grow: skip the shed below.
		c.seen[id] = now
		return true
	}
	if len(c.seen) >= c.max {
		// Shed the oldest entry rather than growing past the cap.
		var oldestKey string
		var oldest time.Time
		for key, at := range c.seen {
			if oldestKey == "" || at.Before(oldest) {
				oldestKey, oldest = key, at
			}
		}
		delete(c.seen, oldestKey)
	}
	c.seen[id] = now
	return true
}

// sweepInterval is how often the amortised expiry pass may run. A TTL shorter
// than four nanoseconds falls back to a pass per claim.
func (c *deliveryCache) sweepInterval() time.Duration {
	if interval := c.ttl / 4; interval > 0 {
		return interval
	}
	return c.ttl
}

// sweepLocked drops every entry whose TTL has elapsed. The caller holds mu.
func (c *deliveryCache) sweepLocked(now time.Time) {
	for key, at := range c.seen {
		if !now.Before(at.Add(c.ttl)) {
			delete(c.seen, key)
		}
	}
	c.sweeps++
}

// sweepCount reports how many expiry passes have run. Test seam.
func (c *deliveryCache) sweepCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sweeps
}

// forget drops id so a delivery we could not accept stays eligible for retry.
func (c *deliveryCache) forget(id string) {
	if id == "" {
		return
	}
	c.mu.Lock()
	delete(c.seen, id)
	c.mu.Unlock()
}

func (c *deliveryCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.seen)
}

// ErrQueueFull is returned by handlers when the bounded worker queue cannot
// accept a delivery. The webhook endpoint turns it into 503 so GitHub retries.
var ErrQueueFull = errors.New("review queue is full")

// ErrReviewBusy is returned by TriggerReview when a review for the requested
// head SHA is already queued or running. The dashboard endpoint turns it into
// 409 so the caller learns its request was not accepted.
var ErrReviewBusy = errors.New("review already queued for this head")

// Metrics holds counters exported at /metrics.
type Metrics struct {
	Webhooks    atomic.Int64
	Accepted    atomic.Int64
	Rejected    atomic.Int64
	Reviews     atomic.Int64
	Merges      atomic.Int64
	Failures    atomic.Int64
	LLMCalls    atomic.Int64
	RateLimited atomic.Int64
	Triggered   atomic.Int64

	// Review duration is a histogram with fixed Prometheus buckets.
	durationMu      sync.Mutex
	durationBuckets [reviewDurationBucketCount]int64
	durationSum     float64
	durationCount   int64

	// Findings are counted by the (severity, category) label pair.
	findingsMu sync.Mutex
	findings   map[string]int64
}

// Handlers are the callbacks invoked for accepted deliveries.
type Handlers struct {
	OnPullRequest  func(ctx context.Context, repo string, number int, sha string, draft bool) error
	OnClosed       func(ctx context.Context, repo string, number int, merged bool) error
	OnCommand      func(ctx context.Context, repo string, number int, command string, sender CommandSender) error
	Ready          func(ctx context.Context) error
	AvailableRepos func(ctx context.Context) ([]string, error)
	// TriggerReview enqueues a review requested from the dashboard and returns
	// the id assigned to that queued review. headSHA may be empty when the caller
	// does not know it. It returns ErrReviewBusy when a review for headSHA is
	// already queued or running, and ErrQueueFull when the worker queue cannot
	// accept it.
	TriggerReview func(ctx context.Context, repo string, number int, headSHA string) (int64, error)
	// QueueDepth reports how many reviews are queued or running. The metrics
	// endpoint exports it as a gauge; nil reports zero.
	QueueDepth func() int
	Store      *store.Store
}

// CommandSender identifies the author of a command comment so the app can
// authorize the request before doing any work.
type CommandSender struct {
	Login             string
	AuthorAssociation string
	IsBot             bool
}

// Server is the HTTP surface.
type Server struct {
	cfg      *config.Config
	log      *slog.Logger
	metrics  *Metrics
	handlers Handlers
	store    *store.Store
	srv      *http.Server
	command  *regexp.Regexp
	// dashboardOn is cfg.Dashboard.Enabled unless the dashboard would be
	// exposed without a token, in which case it is switched off at startup.
	dashboardOn bool
	// metricsToken is the bearer credential for /metrics: METRICS_TOKEN when
	// set, otherwise the dashboard token. An empty value serves metrics
	// unauthenticated, because monitoring must work while the process is up
	// even when the admin surface is switched off.
	metricsToken string
	// publicOrigin is the parsed PUBLIC_ORIGIN, nil when unset. It is the only
	// origin the CSRF check can trust behind a TLS-terminating proxy, where
	// r.Host is the internal upstream address.
	publicOrigin *url.URL
	sessions     *sessionStore
	deliveries   *deliveryCache
	logins       *failureLimiter
	// limiter bounds how often one caller may drive the dashboard's write
	// endpoints and the bot's commands. It is nil when rate limiting is
	// disabled, and nil-safe: a nil limiter allows everything.
	limiter *tokenBucket
}

// New builds the server. Call Start to listen.
func New(cfg *config.Config, log *slog.Logger, metrics *Metrics, handlers Handlers) *Server {
	if log == nil {
		log = slog.Default()
	}
	if metrics == nil {
		metrics = &Metrics{}
	}

	dashboardOn := cfg.Dashboard.Enabled
	if dashboardOn && strings.TrimSpace(cfg.Dashboard.Token) == "" && !config.IsLoopbackAddr(cfg.Bot.Address) {
		// Fail closed: an unauthenticated dashboard can rewrite the watch list
		// and read every review, so it must never listen on a public address.
		dashboardOn = false
		log.Error("dashboard disabled: DASHBOARD_TOKEN is empty and the listen address is not loopback",
			"addr", cfg.Bot.Address,
			"fix", "set DASHBOARD_TOKEN, bind ADDR to 127.0.0.1, or set DASHBOARD_ENABLED=false")
	}

	s := &Server{
		cfg:          cfg,
		log:          log,
		metrics:      metrics,
		handlers:     handlers,
		store:        handlers.Store,
		dashboardOn:  dashboardOn,
		metricsToken: strings.TrimSpace(cfg.Dashboard.MetricsToken),
		sessions:     newSessionStore(sessionTTL, maxSessions),
		deliveries:   newDeliveryCache(deliveryTTL, maxDeliveries),
		logins:       newFailureLimiter(loginFailureLimit, loginFailureWindow),
		command: regexp.MustCompile(`(?i)@` + regexp.QuoteMeta(cfg.Bot.Handle) +
			`\s+(review|explain|summarize|recheck|learn|forget|learnings|waive)\b([^\n]*)`),
	}
	if cfg.RateLimit.LimitsEnabled() {
		s.limiter = newTokenBucket(cfg.RateLimit.PerMinuteOrDefault(), cfg.RateLimit.BurstOrDefault())
	}
	if s.metricsToken == "" {
		// Fall back to the dashboard token so an existing deployment needs no
		// new secret to keep its counters private.
		s.metricsToken = strings.TrimSpace(cfg.Dashboard.Token)
	}
	if s.metricsToken == "" && !config.IsLoopbackAddr(cfg.Bot.Address) {
		log.Warn("metrics are unauthenticated: set METRICS_TOKEN (or DASHBOARD_TOKEN) to require a bearer token",
			"addr", cfg.Bot.Address)
	}
	if origin := strings.TrimSpace(cfg.Dashboard.PublicOrigin); origin != "" {
		parsed, err := config.ParsePublicOrigin(origin)
		if err != nil {
			// Validate rejects this at startup; a Config literal built by an
			// embedder must fail closed rather than fall back to r.Host.
			log.Error("PUBLIC_ORIGIN ignored: not a usable origin", "origin", origin, "err", err)
		} else {
			s.publicOrigin = parsed
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/webhook", s.handleWebhook)
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/readyz", s.handleReady)
	// Metrics are registered unconditionally: the dashboard is an admin
	// surface an operator may switch off, but monitoring must keep working.
	mux.HandleFunc("/metrics", s.handleMetrics)
	s.registerAPI(mux)
	if s.dashboardOn {
		mux.Handle("/", webui.Handler())
	}

	s.srv = &http.Server{
		Addr:              cfg.Bot.Address,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return s
}

// Handler exposes the mux for tests.
func (s *Server) Handler() http.Handler { return s.srv.Handler }

// Start blocks until the server stops.
func (s *Server) Start() error {
	s.log.Info("webhook server listening", "addr", s.cfg.Bot.Address)
	err := s.srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown drains in-flight requests.
func (s *Server) Shutdown(ctx context.Context) error { return s.srv.Shutdown(ctx) }

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok\n")
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if s.handlers.Ready != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.handlers.Ready(ctx); err != nil {
			http.Error(w, "dependency unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok\n")
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	// Metrics are always reachable while the process is up. Auth is a separate
	// concern from the dashboard: METRICS_TOKEN (falling back to the dashboard
	// token) protects them, and switching the dashboard off must never blind
	// monitoring by 404ing this endpoint.
	if s.metricsToken != "" && !s.metricsAuthorized(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	write := func(name, help string, v int64) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, v)
	}
	write("ekravo_review_webhooks_total", "Webhook deliveries received.", s.metrics.Webhooks.Load())
	write("ekravo_review_webhooks_accepted_total", "Deliveries accepted for processing.", s.metrics.Accepted.Load())
	write("ekravo_review_webhooks_rejected_total", "Deliveries rejected by signature or size.", s.metrics.Rejected.Load())
	write("ekravo_review_reviews_total", "Reviews posted to GitHub.", s.metrics.Reviews.Load())
	write("ekravo_review_auto_merges_total", "Pull requests auto-merged after a clean review.", s.metrics.Merges.Load())
	write("ekravo_review_failures_total", "Failed review attempts.", s.metrics.Failures.Load())
	write("ekravo_review_llm_calls_total", "LLM requests issued.", s.metrics.LLMCalls.Load())
	write("ekravo_review_rate_limited_total", "Requests refused by the per-caller rate limiter.", s.metrics.RateLimited.Load())
	write("ekravo_review_triggered_total", "Reviews requested from the dashboard.", s.metrics.Triggered.Load())

	s.metrics.writeDuration(w)
	s.metrics.writeFindings(w)

	depth := 0
	if s.handlers.QueueDepth != nil {
		depth = s.handlers.QueueDepth()
	}
	fmt.Fprintf(w, "# HELP ekravo_review_queue_depth Reviews queued or running.\n")
	fmt.Fprintf(w, "# TYPE ekravo_review_queue_depth gauge\n")
	fmt.Fprintf(w, "ekravo_review_queue_depth %d\n", depth)
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.metrics.Webhooks.Add(1)

	delivery := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	signature := strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))

	// Reject before touching the body. An unsigned request must never be
	// buffered, hashed, or parsed: that is the cheapest possible refusal and it
	// keeps the JSON decoder away from unauthenticated input.
	if strings.TrimSpace(s.cfg.Bot.WebhookSecret) == "" || signature == "" {
		s.metrics.Rejected.Add(1)
		s.log.Warn("rejected webhook: missing signature", "delivery", delivery)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	if r.ContentLength > maxWebhookBytes {
		s.metrics.Rejected.Add(1)
		http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		return
	}

	// Hash while buffering so the HMAC covers exactly the bytes that are later
	// parsed, and the signature is verified before any JSON decoding happens.
	mac := hmac.New(sha256.New, []byte(s.cfg.Bot.WebhookSecret))
	buffered := &bytes.Buffer{}
	if n := r.ContentLength; n > 0 && n < maxWebhookBytes {
		buffered.Grow(int(n))
	}
	body := http.MaxBytesReader(w, r.Body, maxWebhookBytes)
	if _, err := io.Copy(io.MultiWriter(buffered, mac), body); err != nil {
		s.metrics.Rejected.Add(1)
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return
	}
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(signature), []byte(want)) {
		s.metrics.Rejected.Add(1)
		s.log.Warn("rejected webhook: bad signature", "delivery", delivery)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	payload := buffered.Bytes()

	event := r.Header.Get("X-GitHub-Event")
	if event == "ping" {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "pong")
		return
	}

	// GitHub redelivers on timeouts and 5xx responses, so the same delivery can
	// arrive more than once. Remember recent IDs and treat a repeat as done.
	if delivery != "" && !s.deliveries.claim(delivery) {
		s.log.Debug("ignoring duplicate webhook delivery", "event", event, "delivery", delivery)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "duplicate\n")
		return
	}

	// A signed flood from one client is refused before it can spend worker slots
	// or GitHub writes. The limiter is keyed by the connection's address, which a
	// caller cannot spoof through a header; /healthz, /readyz and /metrics are
	// separate routes and never reach this check.
	if !s.allowRequest(w, "webhook:"+clientKey(r)) {
		// The delivery was claimed above, so release it: a rate-limited delivery
		// must stay eligible for GitHub's retry instead of looking like a
		// duplicate that was already handled.
		s.deliveries.forget(delivery)
		s.log.Warn("webhook rate limited",
			"event", event, "delivery", delivery, "retry_after", w.Header().Get("Retry-After"))
		return
	}

	if err := s.dispatch(event, payload); err != nil {
		s.metrics.Rejected.Add(1)
		// A delivery we could not accept must stay eligible for redelivery.
		s.deliveries.forget(delivery)
		if errors.Is(err, ErrQueueFull) {
			w.Header().Set("Retry-After", "30")
			s.log.Warn("review queue unavailable; asking GitHub to redeliver",
				"event", event, "delivery", delivery)
			http.Error(w, "review queue unavailable", http.StatusServiceUnavailable)
			return
		}
		s.log.Warn("rejected webhook payload", "event", event, "err", err)
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}

	s.metrics.Accepted.Add(1)
	w.WriteHeader(http.StatusAccepted)
	_, _ = io.WriteString(w, "accepted\n")
}

func (s *Server) dispatch(event string, body []byte) error {
	switch event {
	case "pull_request":
		var p struct {
			Action     string `json:"action"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			PullRequest struct {
				Number int  `json:"number"`
				Draft  bool `json:"draft"`
				Merged bool `json:"merged"`
				Head   struct {
					SHA string `json:"sha"`
				} `json:"head"`
			} `json:"pull_request"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			return err
		}
		switch p.Action {
		case "opened", "synchronize", "ready_for_review", "reopened":
		case "closed":
			repo := p.Repository.FullName
			if repo == "" || p.PullRequest.Number == 0 {
				return fmt.Errorf("missing repository or pull request")
			}
			if _, ignored := s.cfg.GitHub.IgnoreRepos[strings.ToLower(repo)]; ignored {
				return nil
			}
			if s.handlers.OnClosed != nil {
				return s.handlers.OnClosed(context.Background(), repo,
					p.PullRequest.Number, p.PullRequest.Merged)
			}
			return nil
		default:
			return nil
		}
		repo := p.Repository.FullName
		if repo == "" || p.PullRequest.Number == 0 {
			return fmt.Errorf("missing repository or pull request")
		}
		if _, ignored := s.cfg.GitHub.IgnoreRepos[strings.ToLower(repo)]; ignored {
			s.log.Debug("skipping ignored repo", "repo", repo)
			return nil
		}
		if s.handlers.OnPullRequest != nil {
			return s.handlers.OnPullRequest(context.Background(), repo, p.PullRequest.Number,
				p.PullRequest.Head.SHA, p.PullRequest.Draft)
		}

	case "issue_comment":
		var p struct {
			Action     string `json:"action"`
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			Issue struct {
				Number      int             `json:"number"`
				PullRequest json.RawMessage `json:"pull_request"`
			} `json:"issue"`
			Comment struct {
				Body              string `json:"body"`
				AuthorAssociation string `json:"author_association"`
			} `json:"comment"`
			Sender struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			} `json:"sender"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			return err
		}
		if p.Action != "created" || len(p.Issue.PullRequest) == 0 {
			return nil
		}
		// Never react to our own comments: a failure notice or a review body can
		// contain the command text and would otherwise loop.
		if p.Sender.Type == "Bot" || strings.HasSuffix(p.Sender.Login, "[bot]") {
			return nil
		}
		m := s.command.FindStringSubmatch(p.Comment.Body)
		if len(m) < 2 {
			return nil
		}
		repo := p.Repository.FullName
		if _, ignored := s.cfg.GitHub.IgnoreRepos[strings.ToLower(repo)]; ignored {
			return nil
		}
		// One caller must not drive the bot in a loop: a command costs a GitHub
		// write and often a model call. A refused command is dropped rather than
		// retried, and the delivery still answers 202 so GitHub does not
		// redeliver it.
		if ok, wait := s.limiter.allow("cmd:" + strings.ToLower(p.Sender.Login)); !ok {
			s.metrics.RateLimited.Add(1)
			s.log.Warn("command rate limited",
				"repo", repo, "pr", p.Issue.Number, "login", p.Sender.Login,
				"retry_after", wait.String())
			return nil
		}
		if s.handlers.OnCommand != nil {
			cmd := strings.ToLower(m[1])
			if args := strings.TrimSpace(m[2]); args != "" && commandTakesArgs(cmd) {
				cmd += " " + args
			}
			return s.handlers.OnCommand(context.Background(), repo, p.Issue.Number, cmd, CommandSender{
				Login: p.Sender.Login,
				// author_association lives on the comment object; the sender
				// object only carries login/type/id.
				AuthorAssociation: p.Comment.AuthorAssociation,
				IsBot:             p.Sender.Type == "Bot",
			})
		}

	default:
		s.log.Debug("ignoring event", "event", event)
	}
	return nil
}

// commandTakesArgs reports whether a command accepts trailing arguments. Only
// these forward the rest of the comment, so `@bot review please` stays a plain
// review instead of becoming an unknown command.
func commandTakesArgs(cmd string) bool {
	switch cmd {
	case "learn", "forget", "waive":
		return true
	default:
		return false
	}
}
