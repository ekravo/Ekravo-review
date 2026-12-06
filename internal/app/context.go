package app

import (
	"context"
	"io"
	"log/slog"
	"net/url"
	"strings"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/repocontext"
)

// defaultWebBase is the public GitHub web host used when no API base is set.
const defaultWebBase = "https://github.com"

type ghSource struct {
	c       *githubx.Client
	webBase string
}

func (g ghSource) RepoSizeKB(ctx context.Context, repo string) (int, error) {
	return g.c.RepoSizeKB(ctx, repo)
}

func (g ghSource) Tarball(ctx context.Context, repo, ref string, w io.Writer) error {
	return g.c.DownloadTarball(ctx, repo, ref, w)
}

func (g ghSource) Tree(ctx context.Context, repo, ref string) ([]repocontext.TreeEntry, error) {
	entries, err := g.c.ListTree(ctx, repo, ref)
	if err != nil {
		return nil, err
	}
	out := make([]repocontext.TreeEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, repocontext.TreeEntry{Path: e.Path, Size: e.Size, Dir: e.Dir})
	}
	return out, nil
}

func (g ghSource) FileAt(ctx context.Context, repo, path, ref string) ([]byte, error) {
	return g.c.FileAt(ctx, repo, path, ref)
}

func (g ghSource) GitAuth(ctx context.Context, repo string) (string, error) {
	return g.c.GitAuthHeader(ctx, repo)
}

func (g ghSource) WebBaseURL() string { return g.webBase }

// webBaseURL maps an API base to the web host used for git clones. GitHub.com
// serves the API from api.github.com; Enterprise serves /api/v3 on the same
// host as its web UI, so the GHES host is preserved. Falling back to
// github.com would clone a same-named public repository (and send the
// enterprise credential to the wrong host), so an unparsable base keeps the
// operator's value and fails loudly instead.
func webBaseURL(apiBase string) string {
	raw := strings.TrimSpace(apiBase)
	if raw == "" {
		return defaultWebBase
	}
	base := raw
	if !strings.Contains(base, "://") {
		// GITHUB_API_URL is sometimes set to "ghe.example.com/api/v3".
		base = "https://" + base
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	if strings.EqualFold(u.Host, "api.github.com") {
		return defaultWebBase
	}
	scheme := u.Scheme
	if scheme == "" {
		scheme = "https"
	}
	return scheme + "://" + u.Host
}

// contextOptions merges the configured context settings onto the engine
// defaults. Zero values mean "not configured", so a Config literal built by a
// test or an embedder keeps the production defaults instead of clobbering them
// with zeros.
func contextOptions(c config.Context) repocontext.Options {
	c = c.WithDefaults()
	opts := repocontext.DefaultOptions()
	opts.Fetch = c.Fetch
	opts.CacheDir = c.CacheDir
	opts.MaxChars = c.MaxChars
	opts.MaxTotalChars = c.MaxTotalChars
	opts.MaxFiles = c.MaxFiles
	opts.MaxFileKB = c.MaxFileKB
	opts.MaxRepoMB = c.MaxRepoMB
	opts.CacheRows = c.CacheRows
	opts.RatioMax = c.RatioMax
	opts.MinDiffChars = c.MinDiffChars
	opts.Timeout = c.Timeout
	opts.Workers = c.Workers
	opts.Languages = c.Languages
	opts.Learnings = c.LearningsEnabled()
	opts.SimHash = c.SimHashEnabled()
	return opts
}

func newContextEngine(cfg *config.Config, gh *githubx.Client, log *slog.Logger) (*repocontext.Engine, error) {
	// An unset mode means "off": a hand-built Config must not open a cache
	// directory for a feature it never enabled.
	if cfg.Context.Mode == "" || cfg.Context.Mode == "off" {
		return nil, nil
	}
	opts := contextOptions(cfg.Context)
	cache, err := repocontext.OpenCache(opts.CacheDir, opts.CacheRows)
	if err != nil {
		return nil, err
	}
	return repocontext.New(ghSource{c: gh, webBase: webBaseURL(cfg.GitHub.BaseURL)}, opts, cache, log), nil
}
