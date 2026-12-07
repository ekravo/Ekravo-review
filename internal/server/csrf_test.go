package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

const csrfToken = "csrf-test-token"

// csrfServer builds a dashboard server whose listen address models the
// internal upstream a proxy forwards to (127.0.0.1:8090) and returns it with an
// open store so a state-changing request can actually reach a handler.
func csrfServer(t *testing.T, publicOrigin string) *Server {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "csrf.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		Bot:    config.Bot{Handle: "owlbot", Address: "127.0.0.1:8090"},
		GitHub: config.GitHub{IgnoreRepos: map[string]struct{}{}},
		Dashboard: config.Dashboard{
			Enabled:      true,
			Token:        csrfToken,
			PublicOrigin: publicOrigin,
		},
	}
	return New(cfg, discardLogger(), &Metrics{}, Handlers{Store: st})
}

// postWrite issues an authenticated state-changing request. A 403 means the
// CSRF origin check refused it; anything else means the request reached the
// handler.
func postWrite(t *testing.T, s *Server, origin string, forwarded map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/watch", strings.NewReader(`{"all":false,"repos":[]}`))
	req.Host = "127.0.0.1:8090"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+csrfToken)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	for k, v := range forwarded {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// Behind a TLS-terminating proxy the browser origin is the public host while
// r.Host is the internal upstream, so comparing only to r.Host refuses every
// legitimate write. X-Forwarded-Host must be honoured.
func TestCSRFAllowsProxiedWriteWithForwardedHost(t *testing.T) {
	s := csrfServer(t, "")
	rec := postWrite(t, s, "https://review.example.com", map[string]string{
		"X-Forwarded-Host":  "review.example.com",
		"X-Forwarded-Proto": "https",
	})
	if rec.Code == http.StatusForbidden {
		t.Fatalf("proxied write refused: %d %s", rec.Code, rec.Body.String())
	}
}

// A cross-origin write that forges a different forwarded host is still refused.
func TestCSRFRefusesMismatchedForwardedHost(t *testing.T) {
	s := csrfServer(t, "")
	rec := postWrite(t, s, "https://evil.example.net", map[string]string{
		"X-Forwarded-Host":  "review.example.com",
		"X-Forwarded-Proto": "https",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin write = %d, want 403", rec.Code)
	}
}

// PUBLIC_ORIGIN is authoritative: it is what the operator declared, so a
// forwarded host that disagrees with it cannot widen the check.
func TestCSRFUsesConfiguredPublicOrigin(t *testing.T) {
	s := csrfServer(t, "https://review.example.com")
	if rec := postWrite(t, s, "https://review.example.com", map[string]string{
		"X-Forwarded-Host": "attacker.example.net",
	}); rec.Code == http.StatusForbidden {
		t.Fatalf("write from PUBLIC_ORIGIN refused: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postWrite(t, s, "https://attacker.example.net", map[string]string{
		"X-Forwarded-Host": "attacker.example.net",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("write from a non-public origin = %d, want 403", rec.Code)
	}
}

// A direct connection with no proxy still compares against r.Host, and a
// scheme downgrade (https page, http target) is a different origin.
func TestCSRFDirectHostAndSchemeDowngrade(t *testing.T) {
	s := csrfServer(t, "")
	if rec := postWrite(t, s, "http://127.0.0.1:8090", nil); rec.Code == http.StatusForbidden {
		t.Fatalf("same-host direct write refused: %d %s", rec.Code, rec.Body.String())
	}
	if rec := postWrite(t, s, "https://127.0.0.1:8090", map[string]string{
		"X-Forwarded-Proto": "http",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("https origin against an http forwarded proto = %d, want 403", rec.Code)
	}
}

// A request with no Origin/Referer is a non-browser client (curl, a script);
// a browser CSRF attack cannot forge that, so it stays allowed.
func TestCSRFAllowsRequestsWithoutOrigin(t *testing.T) {
	s := csrfServer(t, "")
	if rec := postWrite(t, s, "", nil); rec.Code == http.StatusForbidden {
		t.Fatalf("origin-less write refused: %d %s", rec.Code, rec.Body.String())
	}
}
