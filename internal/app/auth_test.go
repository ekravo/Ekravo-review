package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/queue"
	"github.com/ekravo/Ekravo-review/v2/internal/server"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

// authFixture wires an App against a stub GitHub API so authorization can be
// exercised without network access. The stub answers the collaborator
// permission endpoint and records posted comment replies.
type authFixture struct {
	app      *App
	srv      *httptest.Server
	mu       sync.Mutex
	replies  []string
	permHits []string
	perm     map[string]string
	permFail bool
}

func newAuthFixture(t *testing.T, trusted ...string) *authFixture {
	t.Helper()
	f := &authFixture{perm: map[string]string{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)

	gh, err := githubx.New(config.GitHub{BaseURL: f.srv.URL, Token: "test-token"})
	if err != nil {
		t.Fatalf("github client: %v", err)
	}
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{
		Bot: config.Bot{
			Handle:        "owlbot",
			Workers:       1,
			QueueSize:     8,
			TrustedLogins: trusted,
		},
		GitHub: config.GitHub{Repos: []string{"o/r"}, IgnoreRepos: map[string]struct{}{}},
		Store:  config.Store{Path: dbPath},
	}
	f.app = &App{
		cfg:     cfg,
		log:     log,
		gh:      gh,
		st:      st,
		pool:    queue.New(1, 8, log),
		metrics: &server.Metrics{},
	}
	return f
}

func (f *authFixture) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.Contains(r.URL.Path, "/collaborators/") && strings.HasSuffix(r.URL.Path, "/permission"):
		parts := strings.Split(r.URL.Path, "/")
		login := parts[len(parts)-2]
		f.permHits = append(f.permHits, login)
		if f.permFail {
			// 422 is returned verbatim: 5xx responses are retried with backoff.
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"permission lookup failed"}`))
			return
		}
		perm, ok := f.perm[login]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"permission": perm})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments"):
		var body struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.replies = append(f.replies, body.Body)
		_, _ = w.Write([]byte(`{"id":1}`))
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"not found"}`))
	}
}

func (f *authFixture) replyList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.replies...)
}

func (f *authFixture) permissionHits() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.permHits...)
}

func TestAuthorizeSenderAllowsAssociations(t *testing.T) {
	for _, assoc := range []string{"OWNER", "MEMBER", "COLLABORATOR", "owner"} {
		f := newAuthFixture(t)
		ok, reason, err := f.app.authorizeSender(context.Background(), "o/r",
			server.CommandSender{Login: "alice", AuthorAssociation: assoc})
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", assoc, err)
		}
		if !ok {
			t.Fatalf("%s rejected: %s", assoc, reason)
		}
		if hits := f.permissionHits(); len(hits) != 0 {
			t.Errorf("%s: author_association must short-circuit the permission API, got hits %v", assoc, hits)
		}
	}
}

func TestAuthorizeSenderDeniesOutsider(t *testing.T) {
	f := newAuthFixture(t)
	f.perm["mallory"] = "read"

	ok, reason, err := f.app.authorizeSender(context.Background(), "o/r",
		server.CommandSender{Login: "mallory", AuthorAssociation: "NONE"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Fatal("read-only user must be rejected")
	}
	if !strings.Contains(reason, "write access") {
		t.Fatalf("reason = %q, want an explanation about write access", reason)
	}
	if hits := f.permissionHits(); len(hits) != 1 || hits[0] != "mallory" {
		t.Fatalf("permission lookups = %v, want one for mallory", hits)
	}
}

func TestAuthorizeSenderAllowsWritePermissions(t *testing.T) {
	for _, perm := range []string{"admin", "write"} {
		f := newAuthFixture(t)
		f.perm["carol"] = perm
		ok, reason, err := f.app.authorizeSender(context.Background(), "o/r",
			server.CommandSender{Login: "carol", AuthorAssociation: "CONTRIBUTOR"})
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", perm, err)
		}
		if !ok {
			t.Fatalf("%s permission rejected: %s", perm, reason)
		}
	}
}

func TestAuthorizeSenderRejectsOnPermissionError(t *testing.T) {
	f := newAuthFixture(t)
	f.permFail = true

	ok, _, err := f.app.authorizeSender(context.Background(), "o/r",
		server.CommandSender{Login: "dave", AuthorAssociation: "NONE"})
	if ok {
		t.Fatal("a failed permission lookup must not authorize the sender")
	}
	if err == nil {
		t.Fatal("permission errors must be reported to the caller")
	}
}

func TestAuthorizeSenderAllowsTrustedLogin(t *testing.T) {
	f := newAuthFixture(t, "Deploy-Bot")

	ok, reason, err := f.app.authorizeSender(context.Background(), "o/r",
		server.CommandSender{Login: "deploy-bot", AuthorAssociation: "NONE"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatalf("trusted login rejected: %s", reason)
	}
	if hits := f.permissionHits(); len(hits) != 0 {
		t.Fatalf("trusted login must not hit the permission API, got %v", hits)
	}
}

func TestAuthorizeSenderRejectsBots(t *testing.T) {
	f := newAuthFixture(t)
	f.perm["owlbot[bot]"] = "admin"

	ok, reason, err := f.app.authorizeSender(context.Background(), "o/r",
		server.CommandSender{Login: "owlbot[bot]", IsBot: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Fatal("bot senders must never be authorized")
	}
	if reason == "" {
		t.Fatal("bot rejection must carry a reason")
	}
	if hits := f.permissionHits(); len(hits) != 0 {
		t.Fatalf("bot senders must not trigger a permission lookup, got %v", hits)
	}
}

func TestHandleCommandRejectsBotWithoutEnqueueing(t *testing.T) {
	f := newAuthFixture(t)

	if err := f.app.handleCommand(context.Background(), "o/r", 7, "review",
		server.CommandSender{Login: "owlbot[bot]", IsBot: true}); err != nil {
		t.Fatalf("handleCommand: %v", err)
	}
	if n := f.app.pool.Inflight(); n != 0 {
		t.Fatalf("bot command was enqueued (%d inflight)", n)
	}
	if replies := f.replyList(); len(replies) != 0 {
		t.Fatalf("bot commands must not get a reply (loop risk): %v", replies)
	}
	if hits := f.permissionHits(); len(hits) != 0 {
		t.Fatalf("bot commands must not run authorization, got permission lookups %v", hits)
	}
}

func TestHandleCommandRejectsOutsiderWithReply(t *testing.T) {
	f := newAuthFixture(t)
	f.perm["mallory"] = "read"

	if err := f.app.handleCommand(context.Background(), "o/r", 7, "learn use tabs",
		server.CommandSender{Login: "mallory", AuthorAssociation: "NONE"}); err != nil {
		t.Fatalf("handleCommand: %v", err)
	}
	if n := f.app.pool.Inflight(); n != 0 {
		t.Fatalf("unauthorized command was enqueued (%d inflight)", n)
	}
	replies := f.replyList()
	if len(replies) != 1 {
		t.Fatalf("replies = %v, want one rejection notice", replies)
	}
	if !strings.Contains(replies[0], "@owlbot") || !strings.Contains(replies[0], "can't run that command") {
		t.Fatalf("rejection reply = %q, want a clear explanation", replies[0])
	}
	// R1: a rejected learn stores nothing, whether or not it was enqueued.
	learnings, err := f.app.st.ListLearnings(context.Background(), "o/r", true)
	if err != nil {
		t.Fatalf("ListLearnings: %v", err)
	}
	if len(learnings) != 0 {
		t.Fatalf("rejected learn stored %d learnings: %+v", len(learnings), learnings)
	}
}

func TestHandleCommandAllowsCollaborator(t *testing.T) {
	f := newAuthFixture(t)

	if err := f.app.handleCommand(context.Background(), "o/r", 7, "learn use tabs",
		server.CommandSender{Login: "alice", AuthorAssociation: "MEMBER"}); err != nil {
		t.Fatalf("handleCommand: %v", err)
	}
	if n := f.app.pool.Inflight(); n != 1 {
		t.Fatalf("collaborator command was not enqueued (%d inflight)", n)
	}
	if replies := f.replyList(); len(replies) != 0 {
		t.Fatalf("authorized commands must not get a rejection reply: %v", replies)
	}
}

func TestHandleCommandAuthorizesEveryCommand(t *testing.T) {
	for _, command := range []string{"learn use tabs", "forget use tabs", "review"} {
		f := newAuthFixture(t)
		f.perm["mallory"] = "read"

		if err := f.app.handleCommand(context.Background(), "o/r", 7, command,
			server.CommandSender{Login: "mallory", AuthorAssociation: "NONE"}); err != nil {
			t.Fatalf("%s: handleCommand: %v", command, err)
		}
		if n := f.app.pool.Inflight(); n != 0 {
			t.Fatalf("%s: unauthorized command was enqueued (%d inflight)", command, n)
		}
		if replies := f.replyList(); len(replies) != 1 {
			t.Fatalf("%s: replies = %v, want one rejection notice", command, replies)
		}
	}
}

func TestHandleCommandRepliesOnPermissionError(t *testing.T) {
	f := newAuthFixture(t)
	f.permFail = true

	if err := f.app.handleCommand(context.Background(), "o/r", 7, "forget x",
		server.CommandSender{Login: "dave", AuthorAssociation: "NONE"}); err != nil {
		t.Fatalf("handleCommand: %v", err)
	}
	if n := f.app.pool.Inflight(); n != 0 {
		t.Fatalf("command enqueued despite a failed permission check (%d inflight)", n)
	}
	replies := f.replyList()
	if len(replies) != 1 || !strings.Contains(replies[0], "please retry") {
		t.Fatalf("replies = %v, want a retry notice", replies)
	}
}

func TestWatermarkPathDerivedFromStorePath(t *testing.T) {
	a := &App{cfg: &config.Config{Store: config.Store{Path: "/var/lib/ekravo/bot.db"}}}
	if got := a.watermarkPath(); got != "/var/lib/ekravo/poller-watermark.json" {
		t.Fatalf("watermarkPath = %q", got)
	}

	a.cfg.Bot.WatermarkFile = "/tmp/custom.json"
	if got := a.watermarkPath(); got != "/tmp/custom.json" {
		t.Fatalf("configured watermarkPath = %q", got)
	}

	a.cfg.Bot.WatermarkFile = ""
	a.cfg.Store.Path = ""
	if got := a.watermarkPath(); got != "" {
		t.Fatalf("watermarkPath without a store path = %q, want empty", got)
	}
}
