package githubx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
)

// TestGetPermissionEscapesPathSegments pins the round-2 security finding: the
// collaborator permission path interpolated repo and user unescaped, so a login
// containing "/" or "?" could steer the request to another endpoint.
func TestGetPermissionEscapesPathSegments(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.RequestURI())
		mu.Unlock()
		if r.URL.Path != "/repos/o/r/collaborators/alice/permission" || r.URL.RawQuery != "" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"permission":"write"}`))
	}))
	defer srv.Close()

	c, err := New(config.GitHub{Token: "t", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	perm, err := c.GetPermission(context.Background(), "o/r", "alice")
	if err != nil {
		t.Fatalf("GetPermission: %v", err)
	}
	if perm != "write" {
		t.Fatalf("permission = %q, want write", perm)
	}

	// A user or repo that could change the path or the query is rejected before
	// any request is made.
	hostile := []struct{ repo, user string }{
		{"o/r", "a/b?x=1"},
		{"o/r", "a/b"},
		{"o/r", "a?x=1"},
		{"o/r", "a#frag"},
		{"o/r", "a%2f.."},
		{"o/r", "a b"},
		{"o/r", "a\x01"},
		{"o/r?x=1", "alice"},
		{"o/r#frag", "alice"},
		{"o/../r", "alice"},
		{"", "alice"},
	}
	before := len(seen)
	for _, tc := range hostile {
		perm, err := c.GetPermission(context.Background(), tc.repo, tc.user)
		if err == nil && tc.repo != "" && tc.user != "" {
			t.Errorf("GetPermission(%q, %q) = %q, nil; want an error", tc.repo, tc.user, perm)
		}
	}
	mu.Lock()
	after := len(seen)
	mu.Unlock()
	if after != before {
		t.Fatalf("invalid arguments produced %d requests: %v", after-before, seen[before:])
	}
	for _, uri := range seen {
		if !strings.HasSuffix(uri, "/permission") || strings.Contains(uri, "?") {
			t.Fatalf("request URI %q changed the path or query", uri)
		}
	}
}

// TestClientRefusesPlaintextRedirect pins the CheckRedirect guard: a 30x from
// the API host must not carry the installation token to an http:// host.
func TestClientRefusesPlaintextRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://ghe.example/api/v3/repos/o/r/pulls/1", http.StatusFound)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.GetPullRequest(context.Background(), "o/r", 1)
	if err == nil {
		t.Fatal("plaintext redirect was followed")
	}
	if !strings.Contains(err.Error(), "refusing redirect") {
		t.Fatalf("err = %v, want a redirect refusal", err)
	}
}

// TestClientFollowsLoopbackRedirect documents that a loopback http hop (the
// test-double case) is still allowed.
func TestClientFollowsLoopbackRedirect(t *testing.T) {
	var target *httptest.Server
	target = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"number":1,"title":"moved","head":{"sha":"abc"},"base":{"ref":"main"}}`))
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	pr, err := c.GetPullRequest(context.Background(), "o/r", 1)
	if err != nil {
		t.Fatalf("loopback redirect refused: %v", err)
	}
	if pr.Title != "moved" {
		t.Fatalf("pr title = %q", pr.Title)
	}
}
