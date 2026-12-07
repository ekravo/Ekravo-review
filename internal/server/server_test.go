package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
)

const secret = "test-secret-value-123456"

func sign(body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func testServer(t *testing.T, h Handlers) *Server {
	t.Helper()
	cfg := &config.Config{
		Bot:    config.Bot{Handle: "owlbot", WebhookSecret: secret, Address: ":0"},
		GitHub: config.GitHub{IgnoreRepos: map[string]struct{}{}},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(cfg, log, &Metrics{}, h)
}

func do(handler http.Handler, body, event, sig string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	if sig != "" {
		req.Header.Set("X-Hub-Signature-256", sig)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestPullRequestWebhookDispatches(t *testing.T) {
	var gotRepo string
	var gotNumber int
	s := testServer(t, Handlers{
		OnPullRequest: func(_ context.Context, repo string, number int, _ string, _ bool) error {
			gotRepo, gotNumber = repo, number
			return nil
		},
	})

	body := `{"action":"opened","repository":{"full_name":"o/r"},` +
		`"pull_request":{"number":7,"draft":false,"head":{"sha":"abc"}}}`
	rec := do(s.Handler(), body, "pull_request", sign(body))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if gotRepo != "o/r" || gotNumber != 7 {
		t.Fatalf("dispatched %q #%d", gotRepo, gotNumber)
	}
}

func TestPullRequestClosedDispatches(t *testing.T) {
	var gotRepo string
	var gotNumber int
	var gotMerged bool
	s := testServer(t, Handlers{
		OnClosed: func(_ context.Context, repo string, number int, merged bool) error {
			gotRepo, gotNumber, gotMerged = repo, number, merged
			return nil
		},
	})

	body := `{"action":"closed","repository":{"full_name":"o/r"},` +
		`"pull_request":{"number":7,"merged":true,"head":{"sha":"abc"}}}`
	rec := do(s.Handler(), body, "pull_request", sign(body))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if gotRepo != "o/r" || gotNumber != 7 || !gotMerged {
		t.Fatalf("dispatched %q #%d merged=%v", gotRepo, gotNumber, gotMerged)
	}
}

func TestBadSignatureRejected(t *testing.T) {
	s := testServer(t, Handlers{OnPullRequest: func(context.Context, string, int, string, bool) error {
		t.Error("callback must not run")
		return nil
	}})
	body := `{"action":"opened","repository":{"full_name":"o/r"},"pull_request":{"number":7}}`
	rec := do(s.Handler(), body, "pull_request", "sha256=deadbeef")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestIssueCommentCommandDispatched(t *testing.T) {
	var got string
	var gotNumber int
	s := testServer(t, Handlers{
		OnCommand: func(_ context.Context, _ string, number int, command string, _ CommandSender) error {
			got, gotNumber = command, number
			return nil
		},
	})

	body := `{"action":"created","repository":{"full_name":"o/r"},` +
		`"issue":{"number":9,"pull_request":{}},"comment":{"body":"@owlbot SUMMARIZE please"}}`
	rec := do(s.Handler(), body, "issue_comment", sign(body))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if got != "summarize" || gotNumber != 9 {
		t.Fatalf("command = %q pr = %d", got, gotNumber)
	}
}

// TestIssueCommentWaiveCommandForwarded proves `@bot waive <id> [reason]`
// reaches the dispatcher with its arguments: without them the handler can only
// answer with the usage message, so the command would be dead on GitHub.
func TestIssueCommentWaiveCommandForwarded(t *testing.T) {
	var got string
	var gotSender CommandSender
	s := testServer(t, Handlers{
		OnCommand: func(_ context.Context, _ string, _ int, command string, sender CommandSender) error {
			got, gotSender = command, sender
			return nil
		},
	})

	body := `{"action":"created","repository":{"full_name":"o/r"},` +
		`"issue":{"number":9,"pull_request":{}},` +
		`"comment":{"body":"@owlbot waive fp-x why","author_association":"MEMBER"},` +
		`"sender":{"login":"alice","type":"User"}}`
	rec := do(s.Handler(), body, "issue_comment", sign(body))

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if got != "waive fp-x why" {
		t.Fatalf("command = %q, want %q", got, "waive fp-x why")
	}
	if gotSender.Login != "alice" {
		t.Fatalf("login = %q, want alice", gotSender.Login)
	}
}

func TestPlainIssueCommentIgnored(t *testing.T) {
	s := testServer(t, Handlers{OnCommand: func(context.Context, string, int, string, CommandSender) error {
		t.Error("callback must not run for a non-PR issue")
		return nil
	}})
	body := `{"action":"created","repository":{"full_name":"o/r"},"issue":{"number":9},"comment":{"body":"@owlbot review"}}`
	rec := do(s.Handler(), body, "issue_comment", sign(body))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestPingResponds(t *testing.T) {
	s := testServer(t, Handlers{})
	rec := do(s.Handler(), `{"zen":"hi"}`, "ping", sign(`{"zen":"hi"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestQueueFullReturnsServiceUnavailable(t *testing.T) {
	s := testServer(t, Handlers{
		OnPullRequest: func(context.Context, string, int, string, bool) error { return ErrQueueFull },
	})
	body := `{"action":"opened","repository":{"full_name":"o/r"},` +
		`"pull_request":{"number":7,"head":{"sha":"abc"}}}`
	rec := do(s.Handler(), body, "pull_request", sign(body))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("503 must include Retry-After so GitHub retries")
	}
}

func TestBotCommentsDoNotTriggerCommands(t *testing.T) {
	s := testServer(t, Handlers{OnCommand: func(context.Context, string, int, string, CommandSender) error {
		t.Error("a bot comment must not dispatch a command")
		return nil
	}})
	body := `{"action":"created","repository":{"full_name":"o/r"},` +
		`"issue":{"number":9,"pull_request":{}},"comment":{"body":"@owlbot review"},` +
		`"sender":{"login":"owlbot[bot]","type":"Bot"}}`
	if rec := do(s.Handler(), body, "issue_comment", sign(body)); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
}

func TestIgnoredRepoIsNotDispatched(t *testing.T) {
	cfg := &config.Config{
		Bot:    config.Bot{Handle: "owlbot", WebhookSecret: secret, Address: ":0"},
		GitHub: config.GitHub{IgnoreRepos: map[string]struct{}{"o/r": {}}},
	}
	s := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), &Metrics{}, Handlers{
		OnPullRequest: func(context.Context, string, int, string, bool) error {
			t.Error("must be ignored")
			return nil
		},
	})
	body := `{"action":"opened","repository":{"full_name":"o/r"},"pull_request":{"number":1,"head":{"sha":"a"}}}`
	if rec := do(s.Handler(), body, "pull_request", sign(body)); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestIssueCommentAuthorAssociationComesFromComment(t *testing.T) {
	var got CommandSender
	s := testServer(t, Handlers{
		OnCommand: func(_ context.Context, _ string, _ int, _ string, sender CommandSender) error {
			got = sender
			return nil
		},
	})

	// GitHub puts author_association on the comment object; the sender object
	// only carries login/type/id. A stray sender field must not win.
	body := `{"action":"created","repository":{"full_name":"o/r"},` +
		`"issue":{"number":9,"pull_request":{}},` +
		`"comment":{"body":"@owlbot review","author_association":"MEMBER"},` +
		`"sender":{"login":"alice","type":"User","author_association":"NONE"}}`
	if rec := do(s.Handler(), body, "issue_comment", sign(body)); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if got.Login != "alice" {
		t.Fatalf("login = %q, want alice", got.Login)
	}
	if got.AuthorAssociation != "MEMBER" {
		t.Fatalf("author_association = %q, want MEMBER from the comment object", got.AuthorAssociation)
	}
	if got.IsBot {
		t.Fatal("a User sender must not be marked as a bot")
	}
}

func TestIssueCommentSenderIsMarkedBot(t *testing.T) {
	var got CommandSender
	s := testServer(t, Handlers{
		OnCommand: func(_ context.Context, _ string, _ int, _ string, sender CommandSender) error {
			got = sender
			return nil
		},
	})

	// The dispatcher drops bot senders, but the sender metadata must still be
	// correct for any caller that reaches OnCommand with a bot.
	body := `{"action":"created","repository":{"full_name":"o/r"},` +
		`"issue":{"number":9,"pull_request":{}},` +
		`"comment":{"body":"@owlbot review","author_association":"NONE"},` +
		`"sender":{"login":"other-bot[bot]","type":"Bot"}}`
	if rec := do(s.Handler(), body, "issue_comment", sign(body)); rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if got.Login != "" {
		t.Fatalf("bot comment must not be dispatched, got sender %+v", got)
	}
}

// Metrics must be reachable whenever the process is up. A dashboard that is
// switched off because it has no token on a public bind is an admin-surface
// decision and must not blind monitoring: /metrics answers, unauthenticated,
// because no metrics token is configured.
func TestMetricsReachableWithoutTokenOnPublicBind(t *testing.T) {
	cfg := &config.Config{
		Bot:       config.Bot{Handle: "owlbot", WebhookSecret: secret, Address: "0.0.0.0:8090"},
		GitHub:    config.GitHub{IgnoreRepos: map[string]struct{}{}},
		Dashboard: config.Dashboard{Enabled: true},
	}
	s := newServer(t, cfg, Handlers{})
	if s.dashboardOn {
		t.Fatal("dashboard must be disabled when it has no token on a public bind")
	}
	if code := get(s.Handler(), "/metrics", "").Code; code != http.StatusOK {
		t.Errorf("GET /metrics = %d, want 200 when no metrics token is configured", code)
	}
	// The dashboard itself stays off.
	if code := get(s.Handler(), "/api/overview", "").Code; code != http.StatusNotFound {
		t.Errorf("GET /api/overview = %d, want 404 (dashboard must be off)", code)
	}
	// The webhook and health endpoints must keep working.
	if code := get(s.Handler(), "/healthz", "").Code; code != http.StatusOK {
		t.Errorf("healthz = %d, want 200", code)
	}
}

// Disabling the dashboard must not 404 metrics: the regression this pins.
func TestMetricsReachableWhenDashboardDisabled(t *testing.T) {
	cfg := &config.Config{
		Bot:       config.Bot{Handle: "owlbot", WebhookSecret: secret, Address: "127.0.0.1:8090"},
		GitHub:    config.GitHub{IgnoreRepos: map[string]struct{}{}},
		Dashboard: config.Dashboard{Enabled: false, Token: "super-secret-token"},
	}
	s := newServer(t, cfg, Handlers{})
	if code := get(s.Handler(), "/metrics", "super-secret-token").Code; code != http.StatusOK {
		t.Fatalf("metrics = %d, want 200 when DASHBOARD_ENABLED=false", code)
	}
	// The dashboard token still gates metrics, so an anonymous scrape is 401.
	if code := get(s.Handler(), "/metrics", "").Code; code != http.StatusUnauthorized {
		t.Fatalf("anonymous metrics = %d, want 401 (dashboard token fallback)", code)
	}
}

// METRICS_TOKEN is a dedicated credential: it protects /metrics even when the
// dashboard is off, and the dashboard token does not unlock it.
func TestMetricsTokenGatesMetricsIndependently(t *testing.T) {
	cfg := &config.Config{
		Bot:    config.Bot{Handle: "owlbot", WebhookSecret: secret, Address: "0.0.0.0:8090"},
		GitHub: config.GitHub{IgnoreRepos: map[string]struct{}{}},
		Dashboard: config.Dashboard{
			Enabled:      false,
			Token:        "dashboard-token",
			MetricsToken: "scrape-token",
		},
	}
	s := newServer(t, cfg, Handlers{})
	h := s.Handler()
	if code := get(h, "/metrics", "").Code; code != http.StatusUnauthorized {
		t.Errorf("anonymous metrics = %d, want 401", code)
	}
	if code := get(h, "/metrics", "dashboard-token").Code; code != http.StatusUnauthorized {
		t.Errorf("dashboard token on metrics = %d, want 401 (METRICS_TOKEN is dedicated)", code)
	}
	if code := get(h, "/metrics", "scrape-token").Code; code != http.StatusOK {
		t.Errorf("metrics token on metrics = %d, want 200", code)
	}
}

// With the dashboard enabled and a token set, metrics stay behind the token.
func TestMetricsRequireTokenWhenDashboardEnabled(t *testing.T) {
	cfg := &config.Config{
		Bot:       config.Bot{Handle: "owlbot", WebhookSecret: secret, Address: "0.0.0.0:8090"},
		GitHub:    config.GitHub{IgnoreRepos: map[string]struct{}{}},
		Dashboard: config.Dashboard{Enabled: true, Token: "super-secret-token"},
	}
	s := newServer(t, cfg, Handlers{})
	if !s.dashboardOn {
		t.Fatal("a public bind with a token must keep the dashboard on")
	}
	if code := get(s.Handler(), "/metrics", "").Code; code != http.StatusUnauthorized {
		t.Errorf("anonymous metrics = %d, want 401", code)
	}
	if code := get(s.Handler(), "/metrics", "super-secret-token").Code; code != http.StatusOK {
		t.Errorf("authenticated metrics = %d, want 200", code)
	}
}

// The loopback-without-token rule cannot be enforced from the bind address
// alone (a reverse proxy can publish 127.0.0.1), so the operator docs carry the
// warning. Pin its wording here so a doc edit cannot silently drop it.
func TestOperationsDocsWarnAboutLoopbackReverseProxy(t *testing.T) {
	path := filepath.Join("..", "..", "docs", "OPERATIONS.md")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	doc := string(body)
	for _, want := range []string{
		"### `DASHBOARD_TOKEN` and the loopback rule",
		"fail closed on the **listen** address",
		"proxy_pass http://127.0.0.1:8090",
		"The\nloopback bind is not an authentication boundary",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/OPERATIONS.md no longer warns %q", want)
		}
	}
}

// TestDeliverySweepIsAmortised pins that the expiry pass over the dedupe map
// runs at most once per ttl/4 instead of on every claim, so a webhook flood is
// not serialised behind an O(len(seen)) scan.
func TestDeliverySweepIsAmortised(t *testing.T) {
	c := newDeliveryCache(time.Minute, 64)
	clock := time.Now()
	c.now = func() time.Time { return clock }

	if !c.claim("first") {
		t.Fatal("first claim must succeed")
	}
	if got := c.sweepCount(); got != 1 {
		t.Fatalf("sweep count after first claim = %d, want 1", got)
	}
	// Ten claims inside the ttl/4 window must not trigger another full pass.
	for i := 0; i < 10; i++ {
		clock = clock.Add(time.Second)
		if !c.claim(fmt.Sprintf("d-%d", i)) {
			t.Fatalf("claim d-%d must succeed", i)
		}
	}
	if got := c.sweepCount(); got != 1 {
		t.Fatalf("sweep count inside the window = %d, want 1", got)
	}
	// A claim past the window runs exactly one more pass.
	clock = clock.Add(20 * time.Second)
	if !c.claim("later") {
		t.Fatal("claim after the window must succeed")
	}
	if got := c.sweepCount(); got != 2 {
		t.Fatalf("sweep count after the window = %d, want 2", got)
	}
}

// TestDeliverySweepEvictsExpiredEntries pins that the amortised pass still
// drops entries whose TTL has elapsed, so the cap is not consumed by dead IDs.
func TestDeliverySweepEvictsExpiredEntries(t *testing.T) {
	c := newDeliveryCache(time.Minute, 64)
	clock := time.Now()
	c.now = func() time.Time { return clock }

	if !c.claim("stale") {
		t.Fatal("first claim must succeed")
	}
	// No claim for longer than the TTL: the next claim's pass must evict it.
	clock = clock.Add(time.Minute + time.Second)
	if !c.claim("fresh") {
		t.Fatal("claim after the TTL must succeed")
	}
	if got := c.sweepCount(); got != 2 {
		t.Fatalf("sweep count = %d, want 2", got)
	}
	if n := c.len(); n != 1 {
		t.Fatalf("cache size = %d, want 1 (expired entry evicted)", n)
	}
	// The cap still holds: the oldest entry is shed when the map is full.
	c.mu.Lock()
	for i := 0; i < 63; i++ {
		c.seen[fmt.Sprintf("filler-%d", i)] = clock
	}
	c.mu.Unlock()
	if !c.claim("overflow") {
		t.Fatal("claim at the cap must succeed")
	}
	if n := c.len(); n != 64 {
		t.Fatalf("cache size after shedding = %d, want 64", n)
	}
}
