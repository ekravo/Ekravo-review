package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
	"github.com/ekravo/Ekravo-review/v2/internal/textutil"
	"github.com/ekravo/Ekravo-review/v2/internal/version"
)

const (
	sessionCookie = "ekravo_dash"
	// sessionTTL bounds how long a dashboard login stays valid. Logging out (or
	// restarting the process) revokes it sooner.
	sessionTTL = 7 * 24 * time.Hour
	// maxSessions caps the in-memory session map so a login flood cannot grow
	// it without bound.
	maxSessions = 4096
)

// errSessionLimit is returned when the session map is full.
var errSessionLimit = errors.New("too many active dashboard sessions")

const (
	// loginFailureLimit is how many failed logins one client may make inside
	// loginFailureWindow before POST /api/session answers 429. A 32-byte random
	// token is not brute-forceable anyway; this bounds the damage from a weak
	// operator-chosen one and keeps the constant-time compare off the hot path.
	loginFailureLimit  = 10
	loginFailureWindow = time.Minute
	// maxLoginTracked caps the failure map so a distributed flood cannot grow
	// it without bound.
	maxLoginTracked = 4096
)

// failureLimiter counts failed login attempts per client key inside a sliding
// window. It is a hardening control, not an authentication boundary: keys come
// from the connection's remote address, never from a spoofable header.
type failureLimiter struct {
	mu      sync.Mutex
	now     func() time.Time
	limit   int
	window  time.Duration
	max     int
	entries map[string]loginWindow
}

type loginWindow struct {
	start time.Time
	count int
}

func newFailureLimiter(limit int, window time.Duration) *failureLimiter {
	if limit <= 0 {
		limit = loginFailureLimit
	}
	if window <= 0 {
		window = loginFailureWindow
	}
	return &failureLimiter{
		now:     time.Now,
		limit:   limit,
		window:  window,
		max:     maxLoginTracked,
		entries: map[string]loginWindow{},
	}
}

// allow reports whether key may attempt a login now.
func (l *failureLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.pruneLocked(now)
	w, ok := l.entries[key]
	if !ok {
		return true
	}
	return w.count < l.limit
}

// fail records a failed attempt for key.
func (l *failureLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.pruneLocked(now)
	w, ok := l.entries[key]
	if !ok || now.Sub(w.start) >= l.window {
		w = loginWindow{start: now}
	}
	w.count++
	l.entries[key] = w
	if len(l.entries) > l.max {
		l.shedLocked()
	}
}

// reset clears the counter for a successful login.
func (l *failureLimiter) reset(key string) {
	l.mu.Lock()
	delete(l.entries, key)
	l.mu.Unlock()
}

func (l *failureLimiter) pruneLocked(now time.Time) {
	for key, w := range l.entries {
		if now.Sub(w.start) >= l.window {
			delete(l.entries, key)
		}
	}
}

// shedLocked drops the oldest window so the map stays bounded.
func (l *failureLimiter) shedLocked() {
	var oldestKey string
	var oldest time.Time
	for key, w := range l.entries {
		if oldestKey == "" || w.start.Before(oldest) {
			oldestKey, oldest = key, w.start
		}
	}
	delete(l.entries, oldestKey)
}

// session is one authenticated dashboard login. The admin token is never sent
// to the browser: the cookie carries an opaque random ID and the token stays
// server-side, bound to that ID and to an expiry.
type session struct {
	token   string
	expires time.Time
}

// sessionStore holds live dashboard sessions in memory. Restarting the process
// revokes every session, which is the safest default for an admin surface.
type sessionStore struct {
	mu       sync.Mutex
	now      func() time.Time
	ttl      time.Duration
	max      int
	sessions map[string]session
}

func newSessionStore(ttl time.Duration, max int) *sessionStore {
	if ttl <= 0 {
		ttl = sessionTTL
	}
	if max <= 0 {
		max = maxSessions
	}
	return &sessionStore{now: time.Now, ttl: ttl, max: max, sessions: map[string]session{}}
}

// create mints an opaque session ID for token and returns its expiry.
func (st *sessionStore) create(token string) (string, time.Time, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", time.Time{}, err
	}
	id := hex.EncodeToString(raw[:])

	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	st.pruneLocked(now)
	if len(st.sessions) >= st.max {
		return "", time.Time{}, errSessionLimit
	}
	expires := now.Add(st.ttl)
	st.sessions[id] = session{token: token, expires: expires}
	return id, expires, nil
}

// lookup returns the live session for id, dropping it when it has expired.
func (st *sessionStore) lookup(id string) (session, bool) {
	if id == "" {
		return session{}, false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	s, ok := st.sessions[id]
	if !ok {
		return session{}, false
	}
	if !st.now().Before(s.expires) {
		delete(st.sessions, id)
		return session{}, false
	}
	return s, true
}

// revoke drops a session so a copied cookie stops working immediately.
func (st *sessionStore) revoke(id string) {
	if id == "" {
		return
	}
	st.mu.Lock()
	delete(st.sessions, id)
	st.mu.Unlock()
}

func (st *sessionStore) len() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.sessions)
}

func (st *sessionStore) pruneLocked(now time.Time) {
	for id, s := range st.sessions {
		if !now.Before(s.expires) {
			delete(st.sessions, id)
		}
	}
}

type runtimeInfo struct {
	Mode                  string   `json:"mode"`
	Provider              string   `json:"provider"`
	ProviderURL           string   `json:"provider_url"`
	Models                []string `json:"models"`
	Handle                string   `json:"handle"`
	RepoURL               string   `json:"repo_url"`
	AutoApprove           bool     `json:"auto_approve"`
	AutoMerge             bool     `json:"auto_merge"`
	AutoMergeMethod       string   `json:"auto_merge_method"`
	WebResearch           bool     `json:"web_research"`
	WebResearchMaxQueries int      `json:"web_research_max_queries"`
	Workers               int      `json:"workers"`
	MaxFiles              int      `json:"max_files"`
	ChunkChars            int      `json:"chunk_chars"`
	ContextMode           string   `json:"context_mode"`
	ContextFetch          string   `json:"context_fetch"`
	ContextMaxChars       int      `json:"context_max_chars"`
	ContextMaxTotalChars  int      `json:"context_max_total_chars"`
	DashboardAuth         bool     `json:"dashboard_auth"`
}

func (s *Server) runtimeInfo() runtimeInfo {
	mode := "polling"
	if s.cfg.WebhookMode() {
		mode = "webhook"
	}
	provider, providerURL := providerFrom(s.cfg.LLM.BaseURL)
	return runtimeInfo{
		Mode:                  mode,
		Provider:              provider,
		ProviderURL:           providerURL,
		Models:                append([]string(nil), s.cfg.LLM.Models...),
		Handle:                s.cfg.Bot.Handle,
		RepoURL:               s.cfg.Bot.RepoURL,
		AutoApprove:           s.cfg.Bot.AutoApprove,
		AutoMerge:             s.cfg.Bot.AutoMerge,
		AutoMergeMethod:       s.cfg.Bot.AutoMergeMethod,
		WebResearch:           s.cfg.Research.Enabled,
		WebResearchMaxQueries: s.cfg.Research.MaxQueries,
		Workers:               s.cfg.Bot.Workers,
		MaxFiles:              s.cfg.Bot.MaxFiles,
		ChunkChars:            s.cfg.LLM.ChunkChars,
		ContextMode:           s.cfg.Context.Mode,
		ContextFetch:          s.cfg.Context.Fetch,
		ContextMaxChars:       s.cfg.Context.MaxChars,
		ContextMaxTotalChars:  s.cfg.Context.MaxTotalChars,
		DashboardAuth:         s.dashboardOn && strings.TrimSpace(s.cfg.Dashboard.Token) != "",
	}
}

// providerFrom labels the configured endpoint. Ekravo is the default and the
// recommended provider; anything else is named by its host.
func providerFrom(baseURL string) (name, link string) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return "Custom endpoint", ""
	}
	host := strings.TrimPrefix(u.Host, "www.")
	if host == "ekravo.com" || strings.HasSuffix(host, ".ekravo.com") {
		return "Ekravo", "https://ekravo.com"
	}
	return host, u.Scheme + "://" + u.Host
}

// authorized reports whether the request may reach an admin endpoint. A bearer
// token is accepted directly (for scripts and /metrics); browsers present the
// opaque session cookie minted by POST /api/session.
func (s *Server) authorized(r *http.Request) bool {
	token := strings.TrimSpace(s.cfg.Dashboard.Token)
	if token == "" {
		// Only reachable when the dashboard is loopback-only; New disables it
		// otherwise.
		return s.dashboardOn
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		supplied := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		if subtle.ConstantTimeCompare([]byte(supplied), []byte(token)) == 1 {
			return true
		}
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	sess, ok := s.sessions.lookup(c.Value)
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(sess.token), []byte(token)) == 1
}

func (s *Server) protect(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !s.dashboardOn {
			http.NotFound(w, r)
			return
		}
		if !s.authorized(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		// Second CSRF layer behind SameSite=Lax: a state-changing request from
		// another origin is refused even if a browser starts sending cookies on
		// it again.
		if !s.sameOriginRequest(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request refused"})
			return
		}
		// Rate limiting runs after authentication so an unauthenticated flood
		// cannot spend an operator's budget, and before the handler so a scripted
		// loop cannot cost GitHub writes or model calls.
		if stateChangingMethod(r.Method) && !s.allowWrite(w, r) {
			return
		}
		h(w, r)
	}
}

// allowWrite spends one limiter token for a state-changing dashboard request
// and answers 429 with Retry-After when the caller is over budget.
func (s *Server) allowWrite(w http.ResponseWriter, r *http.Request) bool {
	return s.allowRequest(w, "api:"+clientKey(r))
}

// allowRequest spends one limiter token for key and answers 429 with a JSON
// error and Retry-After when the caller is over budget. It reports whether the
// request may proceed. A nil limiter allows everything.
func (s *Server) allowRequest(w http.ResponseWriter, key string) bool {
	ok, wait := s.limiter.allow(key)
	if ok {
		return true
	}
	s.metrics.RateLimited.Add(1)
	retryAfter := int((wait + time.Second - 1) / time.Second)
	if retryAfter < 1 {
		retryAfter = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limited"})
	return false
}

// stateChangingMethod reports whether method can mutate dashboard state.
func stateChangingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// requestOrigin is the host and scheme a state-changing request must carry to
// be considered same-origin. An empty scheme means "not asserted".
type requestOrigin struct {
	host   string
	scheme string
}

// sameOriginRequest reports whether a state-changing request comes from the
// dashboard's own origin. The check is skipped for safe methods and for
// requests that carry neither Origin nor Referer (non-browser clients such as
// curl and scripts, which a browser CSRF attack cannot forge).
//
// The expected origin is resolved in this order:
//  1. PUBLIC_ORIGIN, when configured: the only value that is correct behind a
//     TLS-terminating proxy, where r.Host is the internal upstream address.
//  2. X-Forwarded-Host (+ X-Forwarded-Proto), which a trusted proxy sets to the
//     host the browser actually used.
//  3. r.Host, for a direct connection with no proxy in front.
//
// Comparing only to r.Host behind a proxy would refuse every legitimate write,
// so the forwarded headers take precedence over it.
func (s *Server) sameOriginRequest(r *http.Request) bool {
	if !stateChangingMethod(r.Method) {
		return true
	}
	source := r.Header.Get("Origin")
	if source == "" {
		source = r.Header.Get("Referer")
	}
	if source == "" {
		return true
	}
	u, err := url.Parse(source)
	if err != nil || u.Host == "" {
		// "null" (sandboxed iframe, file://) and unparseable values fail closed.
		return false
	}
	expected, ok := s.expectedOrigin(r)
	if !ok {
		return false
	}
	if !sameHost(u.Host, expected.host) {
		return false
	}
	// When the expected scheme is known, a downgrade (https page posting to a
	// plain-http host) is a different origin and must be refused.
	if expected.scheme != "" && u.Scheme != "" && !strings.EqualFold(u.Scheme, expected.scheme) {
		return false
	}
	return true
}

// expectedOrigin resolves the host and scheme a state-changing request must
// carry. ok is false only when nothing usable is available, in which case the
// caller fails closed.
func (s *Server) expectedOrigin(r *http.Request) (requestOrigin, bool) {
	if s.publicOrigin != nil {
		return requestOrigin{host: s.publicOrigin.Host, scheme: s.publicOrigin.Scheme}, true
	}
	proto := forwardedValue(r.Header.Get("X-Forwarded-Proto"))
	if host := forwardedValue(r.Header.Get("X-Forwarded-Host")); host != "" {
		return requestOrigin{host: host, scheme: proto}, true
	}
	if r.Host == "" {
		return requestOrigin{}, false
	}
	// A proxy that forwards the scheme but not the host still tells us the
	// connection is HTTPS; keep r.Host and carry the scheme so a downgrade is
	// caught.
	return requestOrigin{host: r.Host, scheme: proto}, true
}

// forwardedValue returns the first entry of a comma-separated forwarding
// header, trimmed. Proxies append to these headers, so the left-most value is
// the one the client used.
func forwardedValue(raw string) string {
	if i := strings.IndexByte(raw, ','); i >= 0 {
		raw = raw[:i]
	}
	return strings.TrimSpace(raw)
}

// metricsAuthorized reports whether the request may read /metrics. The bearer
// token is compared against METRICS_TOKEN; a dashboard session is also accepted
// when the metrics token is the dashboard token (the fallback).
func (s *Server) metricsAuthorized(r *http.Request) bool {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		supplied := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		if subtle.ConstantTimeCompare([]byte(supplied), []byte(s.metricsToken)) == 1 {
			return true
		}
	}
	dashboardToken := strings.TrimSpace(s.cfg.Dashboard.Token)
	if dashboardToken == "" ||
		subtle.ConstantTimeCompare([]byte(s.metricsToken), []byte(dashboardToken)) != 1 {
		return false
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return false
	}
	sess, ok := s.sessions.lookup(c.Value)
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(sess.token), []byte(dashboardToken)) == 1
}

// sameHost compares two host[:port] values, ignoring case and a default port.
func sameHost(a, b string) bool {
	na, nb := normalizeRequestHost(a), normalizeRequestHost(b)
	return na != "" && na == nb
}

func normalizeRequestHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	host, port, err := net.SplitHostPort(h)
	if err != nil {
		return strings.Trim(h, "[]")
	}
	host = strings.Trim(host, "[]")
	switch port {
	case "80", "443":
		return host
	}
	return host + ":" + port
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.dashboardOn {
		http.NotFound(w, r)
		return
	}

	token := strings.TrimSpace(s.cfg.Dashboard.Token)
	switch r.Method {
	case http.MethodPost:
		// Throttle failed logins per client address before any compare runs.
		client := clientKey(r)
		if !s.logins.allow(client) {
			w.Header().Set("Retry-After", strconv.Itoa(int(loginFailureWindow/time.Second)))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many attempts"})
			return
		}
		var body struct {
			Token string `json:"token"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
			return
		}
		if token != "" &&
			subtle.ConstantTimeCompare([]byte(strings.TrimSpace(body.Token)), []byte(token)) != 1 {
			s.logins.fail(client)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid token"})
			return
		}
		s.logins.reset(client)
		// Re-login replaces any session the browser already holds.
		if c, err := r.Cookie(sessionCookie); err == nil {
			s.sessions.revoke(c.Value)
		}
		id, expires, err := s.sessions.create(token)
		if err != nil {
			s.log.Error("dashboard session could not be created", "err", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "session unavailable"})
			return
		}
		// TLS usually terminates at a reverse proxy, so trust the standard
		// forwarded header as well as a direct TLS connection.
		secure := r.TLS != nil || strings.EqualFold(forwardedValue(r.Header.Get("X-Forwarded-Proto")), "https")
		http.SetCookie(w, &http.Cookie{
			Name:     sessionCookie,
			Value:    id,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			Secure:   secure,
			Expires:  expires,
			MaxAge:   int(sessionTTL / time.Second),
		})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case http.MethodDelete:
		// Logout: revoke server-side so the cookie value is useless even if it
		// was copied before the browser dropped it.
		if c, err := r.Cookie(sessionCookie); err == nil {
			s.sessions.revoke(c.Value)
		}
		http.SetCookie(w, &http.Cookie{
			Name: sessionCookie, Value: "", Path: "/", HttpOnly: true, MaxAge: -1,
		})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	default:
		w.Header().Set("Allow", "POST, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// clientKey identifies the client for the login throttle. It uses the
// connection's remote address only: X-Forwarded-For and friends are attacker
// controlled and are deliberately never read.
func clientKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *Server) handleAPIHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	dbOK := true
	if s.store != nil {
		if err := s.store.Ping(r.Context()); err != nil {
			dbOK = false
		}
	}
	status := http.StatusOK
	if !dbOK {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{
		"ok":      dbOK,
		"db":      dbOK,
		"version": version.Version,
	})
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	days := 14
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 90 {
			days = n
		}
	}
	ov, err := s.store.Overview(r.Context(), days)
	if err != nil {
		s.log.Error("dashboard overview failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "overview failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"totals":  ov.Totals,
		"series":  ov.Series,
		"recent":  ov.Recent,
		"runtime": s.runtimeInfo(),
	})
}

func (s *Server) handleReviews(w http.ResponseWriter, r *http.Request) {
	// POST /api/reviews is the manual trigger: the collection is where a caller
	// expects to create a review, and the response carries the queued id.
	if r.Method == http.MethodPost {
		s.handleReviewCreate(w, r)
		return
	}
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD, POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	q := r.URL.Query()

	// GET /api/reviews?repo=owner/name&pr=42 looks one pull request up by its
	// natural key, for callers that never saw the numeric review id.
	if repo, prRaw := strings.TrimSpace(q.Get("repo")), strings.TrimSpace(q.Get("pr")); repo != "" || prRaw != "" {
		if !config.ValidRepoName(repo) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid repo"})
			return
		}
		n, err := strconv.Atoi(prRaw)
		if err != nil || n <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pr"})
			return
		}
		rv, found, err := s.store.LatestReview(r.Context(), repo, n)
		if err != nil {
			s.log.Error("dashboard review lookup failed", "repo", repo, "pr", n, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "review failed"})
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		status, coverage, machine := machinePayload(rv)
		writeJSON(w, http.StatusOK, map[string]any{
			"review":   rv,
			"findings": findingsOf(s, rv),
			"severity": rv.MaxSeverity,
			"status":   status,
			"coverage": coverage,
			"machine":  machine,
		})
		return
	}

	limit := 25
	if n, err := strconv.Atoi(q.Get("limit")); err == nil && n > 0 && n <= 100 {
		limit = n
	}
	offset := 0
	if n, err := strconv.Atoi(q.Get("offset")); err == nil && n > 0 {
		offset = n
	}
	search := strings.TrimSpace(q.Get("q"))
	if len(search) > 200 {
		search = textutil.TruncateBytes(search, 200)
	}
	sort := strings.ToLower(strings.TrimSpace(q.Get("sort")))
	if sort != "repo" {
		sort = "newest"
	}
	reviews, total, err := s.store.ListReviews(r.Context(), store.ReviewFilter{
		Verdict: q.Get("verdict"),
		Query:   search,
		Sort:    sort,
		Limit:   limit,
		Offset:  offset,
	})
	if err != nil {
		s.log.Error("dashboard reviews failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "reviews failed"})
		return
	}
	counts, err := s.store.ActiveReviewCounts(r.Context(), search)
	if err != nil {
		s.log.Warn("dashboard review counts failed", "err", err)
		counts = map[string]int{}
	}
	stateCounts, err := s.store.ReviewStateCounts(r.Context(), search)
	if err != nil {
		s.log.Warn("dashboard review state counts failed", "err", err)
		stateCounts = map[string]int{}
	}

	items := make([]reviewListItem, 0, len(reviews))
	for _, rv := range reviews {
		// max_severity is precomputed on write, so the list never reads the
		// findings blob for any row.
		status, coverage, _ := machinePayload(&rv)
		items = append(items, reviewListItem{
			Review: rv, Severity: rv.MaxSeverity, Status: status, Coverage: coverage,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"reviews":      items,
		"total":        total,
		"counts":       counts,
		"state_counts": stateCounts,
		"limit":        limit,
		"offset":       offset,
	})
}

// reviewListItem adds the worst finding severity and the machine contract's
// status/coverage to the list payload so the dashboard can rank and gate
// reviews without fetching every finding or re-parsing the PR body.
type reviewListItem struct {
	store.Review
	Severity string                  `json:"severity,omitempty"`
	Status   string                  `json:"status,omitempty"`
	Coverage *review.MachineCoverage `json:"coverage,omitempty"`
}

// findingsOf decodes a stored review's findings blob. A corrupt blob yields an
// empty list rather than an error: the review itself is still worth showing.
func findingsOf(s *Server, rv *store.Review) []review.Finding {
	findings := []review.Finding{}
	if strings.TrimSpace(rv.FindingsJSON) == "" {
		return findings
	}
	if err := json.Unmarshal([]byte(rv.FindingsJSON), &findings); err != nil {
		s.log.Warn("stored findings are not readable", "review", rv.ID, "err", err)
		return []review.Finding{}
	}
	return findings
}

// machinePayload returns the status, coverage, and raw machine object for a
// stored review. Rows written before the machine contract was persisted get a
// minimal object derived from the verdict, so every API response carries the
// same fields an agent gates on.
func machinePayload(rv *store.Review) (string, *review.MachineCoverage, json.RawMessage) {
	if raw := json.RawMessage(rv.MachineJSON); len(raw) > 0 {
		var m review.MachineReview
		if err := json.Unmarshal(raw, &m); err == nil {
			coverage := m.Coverage
			return string(m.Status), &coverage, raw
		}
	}

	status := statusFromVerdict(rv.Verdict)
	coverage := &review.MachineCoverage{
		Complete: status == string(review.StatusPass) ||
			status == string(review.StatusPassSuggestions) ||
			status == string(review.StatusActionRequired),
	}
	m := review.MachineReview{
		Schema:   review.MachineBlockVersion,
		PR:       rv.PR,
		Repo:     rv.Repo,
		HeadSHA:  rv.HeadSHA,
		Status:   review.MachineStatus(status),
		Verdict:  rv.Verdict,
		Coverage: *coverage,
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return status, coverage, nil
	}
	return status, coverage, raw
}

// statusFromVerdict maps a stored verdict to the machine status for legacy rows
// that predate machine-contract persistence. An unknown verdict is incomplete,
// not a pass, so a reader never treats missing data as green.
func statusFromVerdict(verdict string) string {
	switch verdict {
	case "approve":
		return string(review.StatusPass)
	case "suggestions":
		return string(review.StatusPassSuggestions)
	case "changes":
		return string(review.StatusActionRequired)
	default:
		return string(review.StatusIncomplete)
	}
}

func (s *Server) handleReview(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	raw := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/reviews/"), "/")
	// POST /api/reviews/{id}/trigger re-runs one review from the dashboard.
	if id, ok := strings.CutSuffix(raw, "/trigger"); ok {
		n, err := strconv.ParseInt(strings.Trim(id, "/"), 10, 64)
		if err != nil || n <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid review id"})
			return
		}
		s.handleReviewTrigger(w, r, n)
		return
	}
	// GET /api/reviews/{id}/findings, /events, and /sarif expose the durable
	// lifecycle, the audit trail, and a SARIF export rather than the prose blob
	// on the review row.
	if idRaw, sub, ok := strings.Cut(raw, "/"); ok {
		n, err := strconv.ParseInt(idRaw, 10, 64)
		if err != nil || n <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid review id"})
			return
		}
		switch sub {
		case "findings":
			s.handleReviewFindings(w, r, n)
			return
		case "events":
			s.handleReviewEvents(w, r, n)
			return
		case "sarif":
			s.handleReviewSARIF(w, r, n)
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid review id"})
		return
	}

	rv, found, err := s.store.ReviewByID(r.Context(), id)
	if err != nil {
		s.log.Error("dashboard review failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "review failed"})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}

	findings := findingsOf(s, rv)
	status, coverage, machine := machinePayload(rv)
	counts, err := s.store.FindingCountsByReview(r.Context(), rv.ID)
	if err != nil {
		s.log.Warn("dashboard finding counts failed", "review", rv.ID, "err", err)
		counts = map[string]int{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"review":         rv,
		"findings":       findings,
		"finding_counts": counts,
		"status":         status,
		"coverage":       coverage,
		"machine":        machine,
	})
}

// handleReviewFindings serves GET /api/reviews/{id}/findings. The optional
// status query parameter filters the lifecycle rows to open, resolved, or
// waived; counts always describe the whole review so a filtered view still
// shows the totals.
func (s *Server) handleReviewFindings(w http.ResponseWriter, r *http.Request, reviewID int64) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if _, found, err := s.store.ReviewByID(r.Context(), reviewID); err != nil {
		s.log.Error("dashboard review lookup failed", "review", reviewID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "review failed"})
		return
	} else if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}

	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	findings, err := s.store.FindingsByReview(r.Context(), reviewID, status)
	if err != nil {
		if errors.Is(err, store.ErrInvalidFindingStatus) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status"})
			return
		}
		s.log.Error("dashboard review findings failed", "review", reviewID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "findings failed"})
		return
	}
	counts, err := s.store.FindingCountsByReview(r.Context(), reviewID)
	if err != nil {
		s.log.Warn("dashboard finding counts failed", "review", reviewID, "err", err)
		counts = map[string]int{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"review_id": reviewID,
		"findings":  findings,
		"counts":    counts,
	})
}

// handleReviewEvents serves GET /api/reviews/{id}/events, the review-scoped
// audit trail (finding created/updated/resolved/waived/reopened).
func (s *Server) handleReviewEvents(w http.ResponseWriter, r *http.Request, reviewID int64) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if _, found, err := s.store.ReviewByID(r.Context(), reviewID); err != nil {
		s.log.Error("dashboard review lookup failed", "review", reviewID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "review failed"})
		return
	} else if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}

	limit := 100
	if n, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("limit"))); err == nil && n > 0 {
		limit = n
	}
	events, err := s.store.ReviewEvents(r.Context(), reviewID, limit)
	if err != nil {
		s.log.Error("dashboard review events failed", "review", reviewID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "events failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"review_id": reviewID, "events": events})
}

func (s *Server) handleRepos(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "store unavailable"})
		return
	}
	repos, err := s.store.RepoStats(r.Context())
	if err != nil {
		s.log.Error("dashboard repos failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "repos failed"})
		return
	}
	watch, err := s.store.Watch(r.Context())
	if err != nil {
		s.log.Warn("dashboard watch list failed", "err", err)
		watch = store.Watch{All: true, Repos: []string{}}
	}
	available := []string{}
	if s.handlers.AvailableRepos != nil {
		if list, err := s.handlers.AvailableRepos(r.Context()); err != nil {
			s.log.Warn("dashboard could not list github repositories", "err", err)
		} else {
			available = list
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"repos": repos, "watch": watch, "available": available})
}

func (s *Server) handleRuntime(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.runtimeInfo())
}

func (s *Server) registerAPI(mux *http.ServeMux) {
	mux.HandleFunc("/api/health", s.handleAPIHealth)
	mux.HandleFunc("/api/session", s.handleSession)
	mux.HandleFunc("/api/overview", s.protect(s.handleOverview))
	mux.HandleFunc("/api/reviews", s.protect(s.handleReviews))
	mux.HandleFunc("/api/reviews/", s.protect(s.handleReview))
	mux.HandleFunc("/api/review", s.protect(s.handleReviewCreate))
	mux.HandleFunc("/api/waivers", s.protect(s.handleWaivers))
	mux.HandleFunc("/api/waivers/", s.protect(s.handleWaiver))
	mux.HandleFunc("/api/repos", s.protect(s.handleRepos))
	mux.HandleFunc("/api/runtime", s.protect(s.handleRuntime))
	s.registerWatch(mux)
	s.registerLearnings(mux)
}

// handleReviewTrigger re-runs the review behind an existing dashboard row.
func (s *Server) handleReviewTrigger(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	rv, found, err := s.store.ReviewByID(r.Context(), id)
	if err != nil {
		s.log.Error("dashboard review lookup failed", "review", id, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "review failed"})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	s.triggerReview(w, r, rv.Repo, rv.PR, rv.HeadSHA)
}

// handleReviewCreate enqueues a review for an explicit repository and pull
// request, for a caller that has no stored review row yet. It serves both
// POST /api/reviews and the legacy POST /api/review alias.
func (s *Server) handleReviewCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	var body struct {
		Repo    string `json:"repo"`
		PR      int    `json:"pr"`
		Number  int    `json:"number"`
		HeadSHA string `json:"head_sha"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
		return
	}
	repo := strings.TrimSpace(body.Repo)
	number := body.PR
	if number == 0 {
		number = body.Number
	}
	// The repository is interpolated into authenticated GitHub API paths, so
	// only an exact owner/repo is accepted.
	if !config.ValidRepoName(repo) || number <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repo and pr are required"})
		return
	}
	head := strings.TrimSpace(body.HeadSHA)
	if head != "" && !validCommitSHA(head) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid head_sha"})
		return
	}
	s.triggerReview(w, r, repo, number, head)
}

// validCommitSHA accepts an abbreviated or full hexadecimal commit SHA. The
// value is only used to recognise a duplicate request, never interpolated into
// a URL, so a short prefix is enough.
func validCommitSHA(sha string) bool {
	if len(sha) < 7 || len(sha) > 64 {
		return false
	}
	for _, c := range sha {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// triggerReview enqueues a review and answers 202 so the dashboard can fire and
// forget. A review already queued or running for the same head is a 409: the
// caller asked for work that is already in flight.
func (s *Server) triggerReview(w http.ResponseWriter, r *http.Request, repo string, number int, headSHA string) {
	if s.handlers.TriggerReview == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "review trigger unavailable"})
		return
	}
	id, err := s.handlers.TriggerReview(r.Context(), repo, number, headSHA)
	switch {
	case err == nil:
	case errors.Is(err, ErrQueueFull):
		w.Header().Set("Retry-After", "30")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "review queue is full"})
		return
	case errors.Is(err, ErrReviewBusy):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "review already queued for this head"})
		return
	default:
		s.log.Warn("dashboard review trigger failed", "repo", repo, "pr", number, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "review could not be queued"})
		return
	}
	s.metrics.Triggered.Add(1)
	s.log.Info("review requested from dashboard", "repo", repo, "pr", number, "head_sha", headSHA, "review_id", id)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"queued": true, "review_id": id, "repo": repo, "pr": number, "head_sha": headSHA,
	})
}
