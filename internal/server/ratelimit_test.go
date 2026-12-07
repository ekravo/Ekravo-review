package server

// R-27 tests: the token-bucket limiter and the 429 it produces on dashboard
// writes, plus the exemptions for /metrics and health.

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

func TestTokenBucketRefillsAndRejects(t *testing.T) {
	b := newTokenBucket(60, 2) // one token per second, burst of two
	now := time.Now()
	b.now = func() time.Time { return now }

	for i := 0; i < 2; i++ {
		if ok, _ := b.allow("k"); !ok {
			t.Fatalf("burst request %d was refused", i+1)
		}
	}
	ok, wait := b.allow("k")
	if ok {
		t.Fatal("a request past the burst was allowed")
	}
	if wait < time.Second || wait > 2*time.Second {
		t.Fatalf("wait = %v, want about one second", wait)
	}

	// Keys are independent.
	if ok, _ := b.allow("other"); !ok {
		t.Fatal("a different key was refused")
	}

	// A full second of refill buys one more request.
	now = now.Add(time.Second)
	if ok, _ := b.allow("k"); !ok {
		t.Fatal("a refilled bucket was still empty")
	}
	if ok, _ := b.allow("k"); ok {
		t.Fatal("the refilled token was not spent")
	}
}

func TestTokenBucketNilAllowsEverything(t *testing.T) {
	var b *tokenBucket
	for i := 0; i < 100; i++ {
		if ok, wait := b.allow("k"); !ok || wait != 0 {
			t.Fatalf("nil limiter refused request %d", i+1)
		}
	}
	if b.len() != 0 {
		t.Fatalf("nil limiter reports %d keys", b.len())
	}
}

func TestTokenBucketBoundsItsKeySet(t *testing.T) {
	b := newTokenBucket(60, 1)
	b.max = 4
	for i := 0; i < 50; i++ {
		b.allow("key-" + strconv.Itoa(i))
	}
	if got := b.len(); got > 4 {
		t.Fatalf("limiter tracks %d keys, want at most 4", got)
	}
}

// limitedServer builds a dashboard with an explicit rate limit.
func limitedServer(t *testing.T, perMinute, burst int) *Server {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "rl.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	enabled := true
	cfg := &config.Config{
		Bot:       config.Bot{Handle: "owlbot", Address: "127.0.0.1:0"},
		GitHub:    config.GitHub{IgnoreRepos: map[string]struct{}{}},
		Dashboard: config.Dashboard{Enabled: true, Token: "tok"},
		RateLimit: config.RateLimit{Enabled: &enabled, PerMinute: perMinute, Burst: burst},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(cfg, log, &Metrics{}, Handlers{
		Store:         st,
		TriggerReview: func(context.Context, string, int) error { return nil },
	})
}

func post(h http.Handler, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDashboardWritesAreRateLimited(t *testing.T) {
	s := limitedServer(t, 1, 2)
	h := s.Handler()

	// The burst is spent on legitimate writes.
	for i := 0; i < 2; i++ {
		rec := post(h, "/api/review", `{"repo":"o/r","pr":1}`)
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d was rate limited inside the burst", i+1)
		}
	}

	rec := post(h, "/api/review", `{"repo":"o/r","pr":1}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 once the bucket is empty (body=%s)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got == "" || got == "0" {
		t.Fatalf("Retry-After = %q, want a positive number of seconds", got)
	}
	if s.metrics.RateLimited.Load() == 0 {
		t.Fatal("rate-limited counter was not incremented")
	}
}

func TestRateLimitExemptsMetricsAndHealth(t *testing.T) {
	s := limitedServer(t, 1, 1)
	h := s.Handler()

	// Exhaust the write bucket.
	for i := 0; i < 3; i++ {
		post(h, "/api/review", `{"repo":"o/r","pr":1}`)
	}

	// Read endpoints and monitoring are never limited: an operator must be able
	// to see why the bot is refusing writes.
	for i := 0; i < 20; i++ {
		if rec := get(h, "/api/overview", "tok"); rec.Code != http.StatusOK {
			t.Fatalf("overview status = %d, want 200", rec.Code)
		}
		if rec := get(h, "/metrics", "tok"); rec.Code != http.StatusOK {
			t.Fatalf("metrics status = %d, want 200", rec.Code)
		}
		if rec := get(h, "/api/health", ""); rec.Code != http.StatusOK {
			t.Fatalf("health status = %d, want 200", rec.Code)
		}
		if rec := get(h, "/healthz", ""); rec.Code != http.StatusOK {
			t.Fatalf("healthz status = %d, want 200", rec.Code)
		}
	}
}

func TestRateLimitCanBeDisabled(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "off.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	off := false
	cfg := &config.Config{
		Bot:       config.Bot{Handle: "owlbot", Address: "127.0.0.1:0"},
		GitHub:    config.GitHub{IgnoreRepos: map[string]struct{}{}},
		Dashboard: config.Dashboard{Enabled: true, Token: "tok"},
		RateLimit: config.RateLimit{Enabled: &off},
	}
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), &Metrics{}, Handlers{Store: st})
	if s.limiter != nil {
		t.Fatal("limiter was built for a disabled configuration")
	}
	for i := 0; i < 100; i++ {
		if rec := post(s.Handler(), "/api/review", `{"repo":"o/r","pr":1}`); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d was limited with rate limiting off", i+1)
		}
	}
}

func TestCommandFloodIsRateLimited(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "cmd.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	enabled := true
	cfg := &config.Config{
		Bot:       config.Bot{Handle: "owlbot", Address: "127.0.0.1:0", WebhookSecret: secret},
		GitHub:    config.GitHub{IgnoreRepos: map[string]struct{}{}},
		Dashboard: config.Dashboard{Enabled: true, Token: "tok"},
		RateLimit: config.RateLimit{Enabled: &enabled, PerMinute: 1, Burst: 1},
	}
	var commands int
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), &Metrics{}, Handlers{
		Store: st,
		OnCommand: func(context.Context, string, int, string, CommandSender) error {
			commands++
			return nil
		},
	})

	body := `{"action":"created","repository":{"full_name":"o/r"},` +
		`"issue":{"number":7,"pull_request":{"url":"x"}},` +
		`"comment":{"body":"@owlbot review","author_association":"MEMBER"},` +
		`"sender":{"login":"dev","type":"User"}}`
	for i := 0; i < 2; i++ {
		rec := signedWebhook(t, s, "issue_comment", body, "delivery-"+strconv.Itoa(i))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("delivery %d status = %d, want 202 (a limited command is dropped, not retried)", i+1, rec.Code)
		}
	}
	if commands != 1 {
		t.Fatalf("commands executed = %d, want 1 (the second was rate limited)", commands)
	}
	if s.metrics.RateLimited.Load() != 1 {
		t.Fatalf("rate-limited counter = %d, want 1", s.metrics.RateLimited.Load())
	}
}

// signedWebhook posts a correctly signed delivery to the server.
func signedWebhook(t *testing.T, s *Server, event, body, delivery string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	req.Header.Set("X-GitHub-Delivery", delivery)
	req.Header.Set("X-Hub-Signature-256", sign(body))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// TestMetricsExportsRateLimitCounter keeps the new counters visible to
// monitoring.
func TestMetricsExportsRateLimitCounter(t *testing.T) {
	s := limitedServer(t, 1, 1)
	h := s.Handler()
	post(h, "/api/review", `{"repo":"o/r","pr":1}`)
	post(h, "/api/review", `{"repo":"o/r","pr":1}`)

	rec := get(h, "/metrics", "tok")
	for _, want := range []string{
		"ekravo_review_rate_limited_total 1",
		"ekravo_review_triggered_total 1",
	} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("metrics missing %q:\n%s", want, rec.Body.String())
		}
	}
}
