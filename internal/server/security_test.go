package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newServer(t *testing.T, cfg *config.Config, h Handlers) *Server {
	t.Helper()
	return New(cfg, discardLogger(), &Metrics{}, h)
}

func TestDashboardDisabledWithoutTokenOnPublicBind(t *testing.T) {
	cfg := &config.Config{
		Bot:       config.Bot{Handle: "owlbot", WebhookSecret: secret, Address: "0.0.0.0:8090"},
		GitHub:    config.GitHub{IgnoreRepos: map[string]struct{}{}},
		Dashboard: config.Dashboard{Enabled: true},
	}
	s := newServer(t, cfg, Handlers{})
	if s.dashboardOn {
		t.Fatal("dashboard must be disabled when it has no token on a public bind")
	}
	h := s.Handler()
	for _, path := range []string{"/", "/api/watch", "/api/overview", "/api/reviews", "/api/session"} {
		if code := get(h, path, "").Code; code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404 (dashboard must be off)", path, code)
		}
	}
	// The webhook and health endpoints must keep working.
	if code := get(h, "/healthz", "").Code; code != http.StatusOK {
		t.Errorf("healthz = %d, want 200", code)
	}
}

func TestDashboardAllowsTokenlessLoopbackBind(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/loop.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		Bot:       config.Bot{Handle: "owlbot", Address: "127.0.0.1:0"},
		GitHub:    config.GitHub{IgnoreRepos: map[string]struct{}{}},
		Dashboard: config.Dashboard{Enabled: true},
	}
	s := newServer(t, cfg, Handlers{Store: st})
	if !s.dashboardOn {
		t.Fatal("a loopback dashboard without a token must stay available for local use")
	}
	if code := get(s.Handler(), "/", "").Code; code != http.StatusOK {
		t.Fatalf("dashboard shell = %d, want 200", code)
	}
	if code := get(s.Handler(), "/api/watch", "").Code; code != http.StatusOK {
		t.Fatalf("loopback watch = %d, want 200", code)
	}
}

func login(t *testing.T, h http.Handler, token string) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/session",
		strings.NewReader(`{"token":"`+token+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d body=%s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	t.Fatalf("login set no %s cookie", sessionCookie)
	return nil
}

func withCookie(h http.Handler, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSessionCookieCarriesNoAdminToken(t *testing.T) {
	const token = "super-secret-token"
	s, _ := dashboardServer(t, token)
	h := s.Handler()

	cookie := login(t, h, token)
	if cookie.Value == "" {
		t.Fatal("session cookie is empty")
	}
	if cookie.Value == token || strings.Contains(cookie.Value, token) {
		t.Fatalf("cookie %q leaks the admin token", cookie.Value)
	}
	if len(cookie.Value) != 64 {
		t.Fatalf("cookie value = %q, want a 32-byte hex session ID", cookie.Value)
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie flags = %+v, want HttpOnly and SameSite=Lax", cookie)
	}
	if cookie.MaxAge <= 0 || cookie.MaxAge > int(sessionTTL/time.Second) {
		t.Fatalf("cookie MaxAge = %d, want a bounded positive value", cookie.MaxAge)
	}
	// The token lives server-side, bound to the session.
	if n := s.sessions.len(); n != 1 {
		t.Fatalf("sessions = %d, want 1", n)
	}

	if code := withCookie(h, "/api/overview", cookie).Code; code != http.StatusOK {
		t.Fatalf("cookie access = %d, want 200", code)
	}
	// A forged cookie value must not work.
	fake := &http.Cookie{Name: sessionCookie, Value: strings.Repeat("0", 64)}
	if code := withCookie(h, "/api/overview", fake).Code; code != http.StatusUnauthorized {
		t.Fatalf("forged cookie access = %d, want 401", code)
	}
}

func TestSessionExpiresAndIsRejected(t *testing.T) {
	s, _ := dashboardServer(t, "super-secret-token")
	h := s.Handler()

	clock := time.Now()
	s.sessions.now = func() time.Time { return clock }

	cookie := login(t, h, "super-secret-token")
	if code := withCookie(h, "/api/overview", cookie).Code; code != http.StatusOK {
		t.Fatalf("fresh session = %d, want 200", code)
	}

	clock = clock.Add(sessionTTL + time.Minute)
	if code := withCookie(h, "/api/overview", cookie).Code; code != http.StatusUnauthorized {
		t.Fatalf("expired session = %d, want 401", code)
	}
	if n := s.sessions.len(); n != 0 {
		t.Fatalf("expired session still stored (%d entries)", n)
	}
}

func TestSessionLogoutRevokesAndTokenRotationInvalidates(t *testing.T) {
	s, _ := dashboardServer(t, "super-secret-token")
	h := s.Handler()

	cookie := login(t, h, "super-secret-token")
	req := httptest.NewRequest(http.MethodDelete, "/api/session", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("logout status = %d", rec.Code)
	}
	if code := withCookie(h, "/api/overview", cookie).Code; code != http.StatusUnauthorized {
		t.Fatalf("revoked session = %d, want 401", code)
	}
	if n := s.sessions.len(); n != 0 {
		t.Fatalf("logout left %d sessions", n)
	}

	// Rotating the admin token invalidates sessions minted for the old one.
	cookie = login(t, h, "super-secret-token")
	s.cfg.Dashboard.Token = "rotated-token"
	if code := withCookie(h, "/api/overview", cookie).Code; code != http.StatusUnauthorized {
		t.Fatalf("session minted for the old token = %d, want 401", code)
	}
}

func TestWatchRejectsUnsafeRepositoryNames(t *testing.T) {
	s, _ := dashboardServer(t, "")
	h := s.Handler()

	unsafe := []string{
		"..",
		"../etc",
		"o/..",
		"o/r/extra",
		"o/r?ref=main",
		"o/r#frag",
		"o/r\x01",
		"o",
		"o/",
		"/r",
		"o r/x",
		"o/r%2e%2e",
	}
	for _, repo := range unsafe {
		body, err := json.Marshal(map[string]any{"all": false, "repos": []string{"o/r", repo}})
		if err != nil {
			t.Fatal(err)
		}
		rec := watchRequest(t, h, http.MethodPut, "/api/watch", string(body))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("PUT watch with %q = %d, want 400 (body=%s)", repo, rec.Code, rec.Body.String())
		}
	}

	good, err := json.Marshal(map[string]any{"all": false, "repos": []string{"Owner/re.po_1-x"}})
	if err != nil {
		t.Fatal(err)
	}
	if rec := watchRequest(t, h, http.MethodPut, "/api/watch", string(good)); rec.Code != http.StatusOK {
		t.Fatalf("valid watch = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestWatchListHidesCorruptStoredNames(t *testing.T) {
	s, st := dashboardServer(t, "")
	if err := st.SetWatch(context.Background(), store.Watch{
		All:   false,
		Repos: []string{"o/r", "../etc/passwd", "o/r?x=1"},
	}); err != nil {
		t.Fatal(err)
	}
	rec := watchRequest(t, s.Handler(), http.MethodGet, "/api/watch", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("watch status = %d", rec.Code)
	}
	var watch store.Watch
	if err := json.Unmarshal(rec.Body.Bytes(), &watch); err != nil {
		t.Fatalf("decode watch: %v", err)
	}
	if len(watch.Repos) != 1 || watch.Repos[0] != "o/r" {
		t.Fatalf("watch repos = %v, want only o/r", watch.Repos)
	}
}

// readGuard fails the test if the webhook handler reads the body before it has
// verified the signature.
type readGuard struct{ t *testing.T }

func (g readGuard) Read([]byte) (int, error) {
	g.t.Error("webhook body was read before the signature was verified")
	return 0, io.EOF
}

func (readGuard) Close() error { return nil }

func TestUnsignedWebhookNeverReadsTheBody(t *testing.T) {
	s := testServer(t, Handlers{OnPullRequest: func(context.Context, string, int, string, bool) error {
		t.Error("an unsigned delivery must never reach the handler")
		return nil
	}})
	req := httptest.NewRequest(http.MethodPost, "/webhook", readGuard{t})
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-GitHub-Delivery", "d-unsigned")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned status = %d, want 401", rec.Code)
	}

	// A server with no secret configured is equally closed: still no read.
	open := testServer(t, Handlers{})
	open.cfg.Bot.WebhookSecret = ""
	req = httptest.NewRequest(http.MethodPost, "/webhook", readGuard{t})
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	rec = httptest.NewRecorder()
	open.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no-secret status = %d, want 401", rec.Code)
	}
}

func TestInvalidSignatureNeverReachesHandler(t *testing.T) {
	var calls atomic.Int32
	s := testServer(t, Handlers{OnPullRequest: func(context.Context, string, int, string, bool) error {
		calls.Add(1)
		return nil
	}})
	body := `{"action":"opened","repository":{"full_name":"o/r"},"pull_request":{"number":7}}`
	rec := do(s.Handler(), body, "pull_request", sign(body+"tampered"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if calls.Load() != 0 {
		t.Fatalf("handler ran %d times for an invalid signature", calls.Load())
	}
	if got := s.metrics.Rejected.Load(); got != 1 {
		t.Fatalf("rejected counter = %d, want 1", got)
	}
}

func doDelivery(h http.Handler, body, event, sig, delivery string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	req.Header.Set("X-GitHub-Event", event)
	if sig != "" {
		req.Header.Set("X-Hub-Signature-256", sig)
	}
	if delivery != "" {
		req.Header.Set("X-GitHub-Delivery", delivery)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDuplicateDeliveryIsANoOp(t *testing.T) {
	var calls atomic.Int32
	s := testServer(t, Handlers{OnPullRequest: func(context.Context, string, int, string, bool) error {
		calls.Add(1)
		return nil
	}})
	body := `{"action":"opened","repository":{"full_name":"o/r"},"pull_request":{"number":7,"head":{"sha":"abc"}}}`
	h := s.Handler()

	first := doDelivery(h, body, "pull_request", sign(body), "delivery-1")
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status = %d, want 202", first.Code)
	}
	second := doDelivery(h, body, "pull_request", sign(body), "delivery-1")
	if second.Code != http.StatusOK {
		t.Fatalf("duplicate status = %d, want 200", second.Code)
	}
	if !strings.Contains(second.Body.String(), "duplicate") {
		t.Fatalf("duplicate body = %q", second.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("handler ran %d times, want 1", calls.Load())
	}

	// A different delivery ID is a different event and must run.
	third := doDelivery(h, body, "pull_request", sign(body), "delivery-2")
	if third.Code != http.StatusAccepted || calls.Load() != 2 {
		t.Fatalf("new delivery status = %d calls = %d", third.Code, calls.Load())
	}
}

func TestDeliveryDedupeExpires(t *testing.T) {
	c := newDeliveryCache(time.Minute, 2)
	clock := time.Now()
	c.now = func() time.Time { return clock }

	if !c.claim("a") {
		t.Fatal("first claim must succeed")
	}
	if c.claim("a") {
		t.Fatal("repeat claim must be a duplicate")
	}
	clock = clock.Add(2 * time.Minute)
	if !c.claim("a") {
		t.Fatal("claim after the TTL must succeed")
	}
	// The map is bounded: the oldest entry is shed rather than growing.
	if !c.claim("b") || !c.claim("c") {
		t.Fatal("claims must succeed within the cap")
	}
	if n := c.len(); n > 2 {
		t.Fatalf("cache size = %d, want <= 2", n)
	}
}

func TestQueueFullDeliveryCanBeRetried(t *testing.T) {
	var calls atomic.Int32
	var full atomic.Bool
	full.Store(true)
	s := testServer(t, Handlers{OnPullRequest: func(context.Context, string, int, string, bool) error {
		calls.Add(1)
		if full.Load() {
			return ErrQueueFull
		}
		return nil
	}})
	body := `{"action":"opened","repository":{"full_name":"o/r"},"pull_request":{"number":7,"head":{"sha":"abc"}}}`
	h := s.Handler()

	if rec := doDelivery(h, body, "pull_request", sign(body), "delivery-1"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("queue full status = %d, want 503", rec.Code)
	}
	full.Store(false)
	if rec := doDelivery(h, body, "pull_request", sign(body), "delivery-1"); rec.Code != http.StatusAccepted {
		t.Fatalf("redelivery status = %d, want 202", rec.Code)
	}
	if calls.Load() != 2 {
		t.Fatalf("handler ran %d times, want 2 (the retry must not be swallowed)", calls.Load())
	}
}

func TestReviewListSeverityScansFindingsWithoutDecoding(t *testing.T) {
	s, st := dashboardServer(t, "")
	// A findings blob that is not an array of findings would fail a full
	// unmarshal into []Finding; the list endpoint only scans for severity.
	if err := st.SaveReview(context.Background(), &store.Review{
		Repo: "o/r", PR: 11, Title: "Object-shaped findings", HeadSHA: "sha11",
		Verdict: "changes", Findings: 1,
		FindingsJSON: `{"severity":"critical","title":"nested payload"}`,
	}); err != nil {
		t.Fatal(err)
	}
	// Malformed findings must not fail the list request either.
	if err := st.SaveReview(context.Background(), &store.Review{
		Repo: "o/r", PR: 12, Title: "Broken findings", HeadSHA: "sha12",
		Verdict: "approve", FindingsJSON: `not json at all`,
	}); err != nil {
		t.Fatal(err)
	}

	rec := get(s.Handler(), "/api/reviews?limit=50", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("reviews status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Reviews []struct {
			PR       int    `json:"pr"`
			Severity string `json:"severity"`
		} `json:"reviews"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode reviews: %v", err)
	}
	severity := map[int]string{}
	for _, rv := range body.Reviews {
		severity[rv.PR] = rv.Severity
	}
	if severity[11] != "critical" {
		t.Fatalf("pr 11 severity = %q, want critical", severity[11])
	}
	if severity[12] != "" {
		t.Fatalf("pr 12 severity = %q, want empty", severity[12])
	}
}

// TestReviewListSeverityIgnoresSeverityTextInFindings pins the exact-field scan
// behind the dashboard ranking: a finding whose title, body, or fix text
// contains the literal `"severity":"critical"` fragment must not promote the
// review, because that text is model output and is attacker-influenced through
// the diff.
func TestReviewListSeverityIgnoresSeverityTextInFindings(t *testing.T) {
	s, st := dashboardServer(t, "")
	blob := `[{"title":"docs mention \"severity\":\"critical\" in prose",` +
		`"severity":"low","body":"the config key \"severity\": \"critical\" is documented here",` +
		`"fix":"do not set \"severity\":\"high\""}]`
	if err := st.SaveReview(context.Background(), &store.Review{
		Repo: "o/r", PR: 21, Title: "Injected text", HeadSHA: "sha21",
		Verdict: "changes", Findings: 1, FindingsJSON: blob,
	}); err != nil {
		t.Fatal(err)
	}

	rec := get(s.Handler(), "/api/reviews?limit=50", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("reviews status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Reviews []struct {
			PR       int    `json:"pr"`
			Severity string `json:"severity"`
		} `json:"reviews"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode reviews: %v", err)
	}
	severity := map[int]string{}
	for _, rv := range body.Reviews {
		severity[rv.PR] = rv.Severity
	}
	if severity[21] != "low" {
		t.Fatalf("pr 21 severity = %q, want low (finding text must not rank the review)", severity[21])
	}
}

// TestReviewListPayloadCarriesNoFindingsBlob proves the list response is built
// from summary columns: the stored findings body never reaches the dashboard
// list payload, while the severity it was ranked from still does.
func TestReviewListPayloadCarriesNoFindingsBlob(t *testing.T) {
	s, st := dashboardServer(t, "")
	const sentinel = "SENTINEL_FINDINGS_BODY_TEXT"
	if err := st.SaveReview(context.Background(), &store.Review{
		Repo: "o/r", PR: 31, Title: "Blob check", HeadSHA: "sha31",
		Verdict: "changes", Findings: 1,
		FindingsJSON: `[{"title":"Leak","severity":"medium","body":"` + sentinel + `"}]`,
	}); err != nil {
		t.Fatal(err)
	}

	rec := get(s.Handler(), "/api/reviews?limit=50", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("reviews status = %d body=%s", rec.Code, rec.Body.String())
	}
	payload := rec.Body.String()
	if strings.Contains(payload, sentinel) {
		t.Fatalf("list payload contains the findings body: %s", payload)
	}
	if strings.Contains(payload, "findings_json") {
		t.Fatalf("list payload exposes the findings column: %s", payload)
	}
	if !strings.Contains(payload, `"severity":"medium"`) {
		t.Fatalf("list payload lost the precomputed severity: %s", payload)
	}
}

// TestDashboardRejectsCrossOriginMutations pins the CSRF layer behind
// SameSite=Lax: a state-changing request whose Origin (or Referer) host does
// not match the request host is refused even with a valid session cookie.
func TestDashboardRejectsCrossOriginMutations(t *testing.T) {
	s, _ := dashboardServer(t, "super-secret-token")
	h := s.Handler()
	cookie := login(t, h, "super-secret-token")

	mutate := func(method, origin, referer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/watch", strings.NewReader(`{"all":false,"repos":["o/r"]}`))
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// A valid cookie from another origin is still refused.
	if rec := mutate(http.MethodPut, "https://evil.example", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin PUT = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	// Referer is used when Origin is absent.
	if rec := mutate(http.MethodPut, "", "https://evil.example/page"); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin referer PUT = %d, want 403", rec.Code)
	}
	// "null" (sandboxed iframe, file://) fails closed.
	if rec := mutate(http.MethodPut, "null", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("null-origin PUT = %d, want 403", rec.Code)
	}
	// Every state-changing method is covered.
	for _, method := range []string{http.MethodPost, http.MethodPatch, http.MethodDelete} {
		if rec := mutate(method, "https://evil.example", ""); rec.Code == http.StatusOK {
			t.Fatalf("%s from another origin was accepted", method)
		}
	}
	// The dashboard's own origin (port normalised) is allowed.
	if rec := mutate(http.MethodPut, "http://example.com", ""); rec.Code != http.StatusOK {
		t.Fatalf("same-origin PUT = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	// Safe methods are not affected.
	req := httptest.NewRequest(http.MethodGet, "/api/watch", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cross-origin GET = %d, want 200", rec.Code)
	}
}

func TestSameHostNormalizesPortsAndCase(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"example.com", "example.com", true},
		{"Example.COM", "example.com", true},
		{"example.com:443", "example.com", true},
		{"example.com:80", "example.com", true},
		{"example.com:8080", "example.com:8080", true},
		{"example.com:8080", "example.com:8081", false},
		{"evil.example", "example.com", false},
		{"", "example.com", false},
		{"[::1]:8090", "[::1]:8090", true},
	}
	for _, c := range cases {
		if got := sameHost(c.a, c.b); got != c.want {
			t.Errorf("sameHost(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// TestSessionLoginThrottle pins the per-client failure limiter: a wrong token
// may be tried loginFailureLimit times per window, then POST /api/session
// answers 429 instead of comparing tokens again.
func TestSessionLoginThrottle(t *testing.T) {
	s, _ := dashboardServer(t, "super-secret-token")
	h := s.Handler()

	clock := time.Now()
	s.logins.now = func() time.Time { return clock }

	attempt := func(token string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/session",
			strings.NewReader(`{"token":"`+token+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	for i := 0; i < loginFailureLimit; i++ {
		if code := attempt("wrong"); code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d, want 401", i+1, code)
		}
	}
	if code := attempt("wrong"); code != http.StatusTooManyRequests {
		t.Fatalf("failure past the limit = %d, want 429", code)
	}
	// The limiter blocks the correct token too: it runs before the compare.
	if code := attempt("super-secret-token"); code != http.StatusTooManyRequests {
		t.Fatalf("correct token while throttled = %d, want 429", code)
	}
	if n := s.sessions.len(); n != 0 {
		t.Fatalf("throttled logins created %d sessions", n)
	}

	// The window slides: after it passes, login works again.
	clock = clock.Add(loginFailureWindow + time.Second)
	if code := attempt("super-secret-token"); code != http.StatusOK {
		t.Fatalf("login after the window = %d, want 200", code)
	}
	// A success clears the counter.
	for i := 0; i < loginFailureLimit; i++ {
		if code := attempt("wrong"); code != http.StatusUnauthorized {
			t.Fatalf("post-success failure %d = %d, want 401", i+1, code)
		}
	}
	if code := attempt("super-secret-token"); code != http.StatusTooManyRequests {
		t.Fatalf("counter was not reset by success: got %d, want 429", code)
	}
}

func TestFailureLimiterIsBounded(t *testing.T) {
	l := newFailureLimiter(2, time.Minute)
	clock := time.Now()
	l.now = func() time.Time { return clock }
	for i := 0; i < maxLoginTracked+50; i++ {
		l.fail(string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i/676)))
	}
	if n := len(l.entries); n > maxLoginTracked {
		t.Fatalf("failure map grew to %d entries, want <= %d", n, maxLoginTracked)
	}
}
