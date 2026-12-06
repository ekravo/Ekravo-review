package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

func TestWatchedReposFollowsWatchList(t *testing.T) {
	cfg := &config.Config{GitHub: config.GitHub{
		Repos:       []string{"o/configured"},
		IgnoreRepos: map[string]struct{}{},
	}}
	p := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	ctx := context.Background()

	got := p.watchedRepos(ctx)
	if len(got) != 1 || got[0] != "o/configured" {
		t.Fatalf("without a watch list = %v", got)
	}

	p.SetWatch(func(context.Context) (bool, []string, error) {
		return false, []string{"o/one", "o/two"}, nil
	})
	if got = p.watchedRepos(ctx); len(got) != 2 || got[1] != "o/two" {
		t.Fatalf("selected watch list = %v", got)
	}

	p.SetWatch(func(context.Context) (bool, []string, error) { return true, nil, nil })
	if got = p.watchedRepos(ctx); len(got) != 1 || got[0] != "o/configured" {
		t.Fatalf("watch-all should fall back to configured repos = %v", got)
	}

	p.SetWatch(func(context.Context) (bool, []string, error) { return false, nil, errors.New("db down") })
	if got = p.watchedRepos(ctx); len(got) != 1 || got[0] != "o/configured" {
		t.Fatalf("read errors must fail open = %v", got)
	}

	p.SetWatch(func(context.Context) (bool, []string, error) { return false, nil, nil })
	if got = p.watchedRepos(ctx); len(got) != 0 {
		t.Fatalf("empty selection should poll nothing = %v", got)
	}
}

func TestWatchedReposFailsClosedOnCorruptWatch(t *testing.T) {
	cfg := &config.Config{GitHub: config.GitHub{
		Repos:       []string{"o/configured"},
		IgnoreRepos: map[string]struct{}{},
	}}
	p := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	p.SetWatch(func(context.Context) (bool, []string, error) {
		return false, []string{}, fmt.Errorf("%w: bad json", store.ErrCorruptWatch)
	})

	if got := p.watchedRepos(context.Background()); len(got) != 0 {
		t.Fatalf("a corrupt watch row must poll nothing, got %v", got)
	}
}

func TestPullNumberParsesRESTShapes(t *testing.T) {
	cases := []struct {
		url  string
		n    int
		want bool
	}{
		{"https://api.github.com/repos/o/r/issues/42", 42, true},
		{"https://api.github.com/repos/o/r/pull/42", 42, true},
		{"https://api.github.com/repos/o/r/issues/42?x=1", 42, true},
		{"https://api.github.com/repos/o/r/issues/42/", 42, true},
		{"https://api.github.com/repos/o/r/issues/abc", 0, false},
		{"https://api.github.com/repos/o/r", 0, false},
		{"", 0, false},
	}
	for _, c := range cases {
		n, ok := pullNumber(c.url)
		if ok != c.want || (ok && n != c.n) {
			t.Errorf("pullNumber(%q) = (%d, %v), want (%d, %v)", c.url, n, ok, c.n, c.want)
		}
	}
}

func TestScanCommentsSkipsOwnIdentityOnly(t *testing.T) {
	now := time.Now().UTC()
	comments := []githubx.IssueComment{}
	nextID := int64(1)
	add := func(login string) {
		c := githubx.IssueComment{
			ID:   nextID,
			Body: "@ekravo-review review",
			// GitHub's REST API returns /issues/{n} for PR conversation
			// comments; /pull/{n} is the legacy shape.
			IssueURL:  "https://api.github.com/repos/o/r/issues/7",
			CreatedAt: now,
			UpdatedAt: now,
		}
		nextID++
		c.User.Login = login
		comments = append(comments, c)
	}
	add("ekravo-review")      // our PAT identity: skip
	add("ekravo-review[bot]") // our App identity: skip
	add("Ekravo-Review[Bot]") // case-insensitive: skip
	add("other-agent[bot]")   // a different bot may command us: accept
	add("some-human")         // humans: accept

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/issues/comments") {
			json.NewEncoder(w).Encode(comments)
			return
		}
		json.NewEncoder(w).Encode([]githubx.PullRequest{})
	}))
	defer srv.Close()

	gh, err := githubx.New(config.GitHub{BaseURL: srv.URL, Token: "test-token"})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	cfg := &config.Config{GitHub: config.GitHub{
		Repos:       []string{"o/r"},
		IgnoreRepos: map[string]struct{}{},
	}}
	cfg.Bot.Handle = "ekravo-review"

	var cmds []string
	var prs []int
	p := New(cfg, gh, slog.New(slog.NewTextHandler(io.Discard, nil)), nil,
		func(_ context.Context, _ string, number int, command string, _ Sender) {
			cmds = append(cmds, command)
			prs = append(prs, number)
		})

	ctx := context.Background()
	p.cycle(ctx) // first pass only sets the watermark
	p.cycle(ctx)

	if len(cmds) != 2 || cmds[0] != "review" || cmds[1] != "review" {
		t.Fatalf("commands = %v, want two reviews from other-agent[bot] and some-human only", cmds)
	}
	for _, n := range prs {
		if n != 7 {
			t.Fatalf("pull numbers = %v, want 7 from the /issues/7 REST shape", prs)
		}
	}
}

func TestScanCommentsFallsBackToPullURL(t *testing.T) {
	now := time.Now().UTC()
	c := githubx.IssueComment{
		ID:        77,
		Body:      "@ekravo-review summarize",
		IssueURL:  "https://api.github.com/repos/o/r/pull/7",
		CreatedAt: now,
		UpdatedAt: now,
	}
	c.User.Login = "some-human"
	comments := []githubx.IssueComment{c}

	var prs []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/issues/comments") {
			json.NewEncoder(w).Encode(comments)
			return
		}
		json.NewEncoder(w).Encode([]githubx.PullRequest{})
	}))
	defer srv.Close()

	gh, err := githubx.New(config.GitHub{BaseURL: srv.URL, Token: "test-token"})
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	cfg := &config.Config{GitHub: config.GitHub{
		Repos:       []string{"o/r"},
		IgnoreRepos: map[string]struct{}{},
	}}
	cfg.Bot.Handle = "ekravo-review"
	p := New(cfg, gh, slog.New(slog.NewTextHandler(io.Discard, nil)), nil,
		func(_ context.Context, _ string, number int, _ string, _ Sender) { prs = append(prs, number) })

	ctx := context.Background()
	p.cycle(ctx)
	p.cycle(ctx)

	if len(prs) != 1 || prs[0] != 7 {
		t.Fatalf("pull numbers = %v, want [7] from the legacy /pull/7 shape", prs)
	}
}
