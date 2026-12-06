// Package poller reviews open PRs on a timer. It also scans PR comments for
// @handle commands, which the previous Python bot only supported via webhooks.
package poller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

const (
	// commentQuerySlack widens the `since` window so same-second updates and
	// small clock skew between GitHub and the poller are not missed.
	commentQuerySlack = time.Minute
	// seenRetention is how long a processed comment ID is remembered. Commands
	// are deduplicated by comment ID, so an entry must outlive any realistic
	// edit window. Entries older than this are dropped to keep the persisted
	// state small.
	seenRetention = 30 * 24 * time.Hour
	// maxSeenEntries is a hard cap on the dedupe set; the oldest entries are
	// evicted first once it is exceeded.
	maxSeenEntries = 50_000
)

// WatchFunc resolves the dashboard watch list: all reports that every
// repository should be polled, otherwise repos is the selected subset.
type WatchFunc func(ctx context.Context) (all bool, repos []string, err error)

// Sender carries the comment author through to the command handler so the
// app can authorize the request.
type Sender struct {
	Login             string
	AuthorAssociation string
	IsBot             bool
}

// Poller runs the polling loop.
type Poller struct {
	cfg     *config.Config
	gh      *githubx.Client
	log     *slog.Logger
	onPR    func(ctx context.Context, repo string, number int, sha string)
	onCmd   func(ctx context.Context, repo string, number int, command string, sender Sender)
	command *regexp.Regexp
	watch   WatchFunc

	mu          sync.Mutex
	watermarkIO string
	watermarks  map[string]time.Time
	// seen maps "<repo>#<comment id>" to the last updated_at that was
	// processed. The ID alone decides deduplication; the timestamp is only
	// used to age entries out.
	seen map[string]time.Time
	// writes counts completed watermark-file writes: the counter is bumped only
	// after a successful rename, so a failed write is not reported as a write.
	// The poller persists the whole state at most once per cycle; tests assert
	// that invariant.
	writes int
}

// New builds a poller. Persistence is off until SetWatermarkFile is called;
// call it before Run so the previous process's watermark and dedupe set are
// restored before the first cycle.
func New(cfg *config.Config, gh *githubx.Client, log *slog.Logger,
	onPR func(context.Context, string, int, string),
	onCmd func(context.Context, string, int, string, Sender)) *Poller {
	if log == nil {
		log = slog.Default()
	}
	return &Poller{
		cfg:        cfg,
		gh:         gh,
		log:        log,
		onPR:       onPR,
		onCmd:      onCmd,
		command:    regexp.MustCompile(`(?i)@` + regexp.QuoteMeta(cfg.Bot.Handle) + `\s+(review|explain|summarize|recheck|learn|forget|learnings)\b([^\n]*)`),
		watermarks: map[string]time.Time{},
		seen:       map[string]time.Time{},
	}
}

// SetWatermarkFile configures a path used to persist the polling watermark and
// the processed-comment dedupe set so they survive process restarts. It reads
// any existing state immediately: the path must be set before Run, otherwise
// the first cycle has no watermark to restore from. An empty path disables
// persistence.
func (p *Poller) SetWatermarkFile(path string) {
	path = strings.TrimSpace(path)
	p.mu.Lock()
	p.watermarkIO = path
	p.mu.Unlock()
	if path == "" {
		return
	}
	if err := p.loadWatermark(); err != nil {
		p.log.Debug("poller state not restored", "path", path, "err", err)
		return
	}
	p.mu.Lock()
	repos, seen := len(p.watermarks), len(p.seen)
	p.mu.Unlock()
	p.log.Info("poller state restored", "path", path, "repos", repos, "seen", seen)
}

// SetWatch overrides the configured GITHUB_REPO list with the watch list the
// dashboard stores. Without it the poller keeps using the configuration.
func (p *Poller) SetWatch(fn WatchFunc) { p.watch = fn }

// Run blocks until ctx is cancelled.
func (p *Poller) Run(ctx context.Context) {
	interval := p.cfg.Bot.PollInterval
	if interval < 10*time.Second {
		interval = 10 * time.Second
	}
	p.log.Info("polling mode started", "interval", interval.String(), "repos", len(p.cfg.GitHub.Repos))

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	p.cycle(ctx)
	for {
		select {
		case <-ctx.Done():
			p.log.Info("poller stopped")
			return
		case <-ticker.C:
			p.cycle(ctx)
		}
	}
}

// cycle polls every watched repository and then persists the watermark and
// dedupe set exactly once. Persisting per repository would rewrite the whole
// state (up to maxSeenEntries entries plus an fsync) once per repo per cycle;
// the in-memory updates are cheap, the flush is not.
//
// The dedupe set is aged in one global pass here rather than per repository:
// seenRetention is 30 days for every entry, so a per-repo prefix scan bought
// nothing and cost a full walk of up to maxSeenEntries keys per repository per
// cycle, with the mutex held.
func (p *Poller) cycle(ctx context.Context) {
	for _, repo := range p.watchedRepos(ctx) {
		if _, ignored := p.cfg.GitHub.IgnoreRepos[strings.ToLower(repo)]; ignored {
			continue
		}
		p.pollRepo(ctx, repo)
	}
	p.pruneSeen(time.Now().UTC())
	p.flush()
}

// watchedRepos prefers the dashboard watch list. A corrupt watch row fails
// closed: the poller polls nothing rather than widening to every configured
// repository, because the stored selection is the operator's intent and must
// not be overridden by a bad settings write. Other read errors (a transient
// database problem) fall back to the configured repositories so a hiccup
// cannot stop polling.
func (p *Poller) watchedRepos(ctx context.Context) []string {
	if p.watch == nil {
		return p.cfg.GitHub.Repos
	}
	all, repos, err := p.watch(ctx)
	if err != nil {
		if errors.Is(err, store.ErrCorruptWatch) {
			p.log.Error("watch list is corrupt; polling nothing until it is rewritten", "err", err)
			return nil
		}
		p.log.Warn("could not read watch list; using configured repositories", "err", err)
		return p.cfg.GitHub.Repos
	}
	if all {
		return p.cfg.GitHub.Repos
	}
	if len(repos) == 0 {
		p.log.Debug("watch list is empty; nothing to poll")
	}
	return repos
}

func (p *Poller) pollRepo(ctx context.Context, repo string) {
	prs, err := p.gh.ListOpenPullRequests(ctx, repo)
	if err != nil {
		p.log.Error("list pull requests failed", "repo", repo, "err", err)
		return
	}
	for _, pr := range prs {
		if p.cfg.Bot.SkipDrafts && pr.Draft {
			continue
		}
		if p.onPR != nil {
			p.onPR(ctx, repo, pr.Number, pr.Head.SHA)
		}
	}
	p.scanComments(ctx, repo)
}

func (p *Poller) scanComments(ctx context.Context, repo string) {
	if p.onCmd == nil {
		return
	}
	p.mu.Lock()
	since, hasWatermark := p.watermarks[repo]
	p.mu.Unlock()

	if !hasWatermark {
		// First pass: remember the watermark so old comments are not replayed.
		// The cycle flush persists it so the next process restart still has it.
		p.setWatermark(repo, time.Now().UTC().Add(-commentQuerySlack))
		return
	}

	comments, err := p.gh.ListIssueComments(ctx, repo, since.Add(-commentQuerySlack))
	if err != nil {
		p.log.Error("list comments failed", "repo", repo, "err", err)
		return
	}
	watermark := since
	for _, c := range comments {
		if c.CreatedAt.After(watermark) {
			watermark = c.CreatedAt
		}
		if c.UpdatedAt.After(watermark) {
			watermark = c.UpdatedAt
		}
		if strings.EqualFold(c.User.Login, p.cfg.Bot.Handle) ||
			strings.EqualFold(c.User.Login, p.cfg.Bot.Handle+"[bot]") {
			continue // never execute our own comments (App logins end in [bot])
		}
		number, ok := pullNumber(c.IssueURL)
		if !ok {
			continue // regular issue, not a PR
		}
		// Deduplicate on the comment ID alone. GitHub fires the webhook again
		// when a comment is edited and returns the comment from the `since`
		// query with a new updated_at; keying on ID means an edited command
		// never runs a second time.
		key := seenKey(repo, c.ID)
		p.mu.Lock()
		_, dup := p.seen[key]
		p.mu.Unlock()
		if dup {
			continue
		}
		m := p.command.FindStringSubmatch(c.Body)
		if len(m) < 2 {
			continue
		}
		cmd := strings.ToLower(m[1])
		if args := strings.TrimSpace(m[2]); args != "" && (cmd == "learn" || cmd == "forget") {
			cmd += " " + args
		}
		p.mu.Lock()
		p.seen[key] = c.UpdatedAt.UTC()
		p.mu.Unlock()
		p.log.Info("comment command", "repo", repo, "pr", number, "command", m[1])
		p.onCmd(ctx, repo, number, cmd, Sender{
			Login:             c.User.Login,
			AuthorAssociation: c.AuthorAssociation,
			IsBot: strings.EqualFold(c.User.Login, p.cfg.Bot.Handle+"[bot]") ||
				strings.HasSuffix(c.User.Login, "[bot]"),
		})
	}
	p.setWatermark(repo, watermark)
}

// flush persists the watermark and dedupe set once per cycle, after every
// repository has been scanned and pruned, so evictions are written in the same
// pass as the new watermarks.
func (p *Poller) flush() { p.saveWatermark() }

// writeCount reports how many times the watermark file has been written. It is
// used by tests to assert the once-per-cycle invariant.
func (p *Poller) writeCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writes
}

// seenKey scopes a comment ID to its repository so two repos with overlapping
// ID ranges cannot suppress each other's commands.
func seenKey(repo string, id int64) string {
	return strings.ToLower(repo) + "#" + strconv.FormatInt(id, 10)
}

// pullNumber extracts the PR/issue number from a GitHub REST `issue_url`. The
// REST API returns `/issues/{n}` for PR conversation comments (PRs are issues
// in the REST model) and the legacy `/pull/{n}` shape for older clients. Try
// `/issues/` first, then fall back to `/pull/`.
func pullNumber(issueURL string) (int, bool) {
	for _, marker := range []string{"/issues/", "/pull/"} {
		i := strings.LastIndex(issueURL, marker)
		if i < 0 {
			continue
		}
		rest := issueURL[i+len(marker):]
		// Stop at any query string or trailing slash so we don't pull "/42/foo"
		// into "42/foo".
		if j := strings.IndexAny(rest, "?#/"); j >= 0 {
			rest = rest[:j]
		}
		n, err := strconv.Atoi(rest)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// watermarkState is the on-disk shape for the persisted watermark and dedupe
// set. It survives process restarts so the first poll cycle does not replay
// every historical command and the same edited comment does not run twice.
type watermarkState struct {
	Watermarks map[string]time.Time `json:"watermarks"`
	Seen       map[string]time.Time `json:"seen"`
}

// loadWatermark merges the persisted state into memory. It is safe to call
// more than once: entries keep the newest timestamp seen.
func (p *Poller) loadWatermark() error {
	p.mu.Lock()
	path := p.watermarkIO
	p.mu.Unlock()
	if path == "" {
		return errors.New("no watermark file configured")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("empty watermark file")
	}
	var state watermarkState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("decode watermark: %w", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.watermarks == nil {
		p.watermarks = map[string]time.Time{}
	}
	for repo, ts := range state.Watermarks {
		if cur, ok := p.watermarks[repo]; !ok || ts.After(cur) {
			p.watermarks[repo] = ts
		}
	}
	if p.seen == nil {
		p.seen = map[string]time.Time{}
	}
	for key, ts := range state.Seen {
		if cur, ok := p.seen[key]; !ok || ts.After(cur) {
			p.seen[key] = ts
		}
	}
	return nil
}

// setWatermark records the poll position for repo in memory. It deliberately
// does not touch the disk: Poller.cycle flushes once at the end so a cycle over
// N repositories costs one state write instead of N.
func (p *Poller) setWatermark(repo string, ts time.Time) {
	p.mu.Lock()
	if p.watermarks == nil {
		p.watermarks = map[string]time.Time{}
	}
	p.watermarks[repo] = ts
	p.mu.Unlock()
}

// pruneSeen drops dedupe entries older than the retention window, then
// enforces the hard cap by evicting the oldest entries. It is one global pass
// per cycle, so the cost no longer scales with the number of watched
// repositories. A command comment edited after the retention window can replay
// once; that is the deliberate trade-off for keeping the persisted state
// bounded.
//
// Both phases are a single pass over the set: the cap is enforced by collecting
// the entries once and sorting them, not by re-scanning the whole map per
// eviction (which was O(n*k) with the mutex held).
func (p *Poller) pruneSeen(now time.Time) {
	cutoff := now.Add(-seenRetention)
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, ts := range p.seen {
		if ts.Before(cutoff) {
			delete(p.seen, key)
		}
	}
	excess := len(p.seen) - maxSeenEntries
	if excess <= 0 {
		return
	}
	type seenEntry struct {
		key string
		ts  time.Time
	}
	entries := make([]seenEntry, 0, len(p.seen))
	for key, ts := range p.seen {
		entries = append(entries, seenEntry{key: key, ts: ts})
	}
	slices.SortFunc(entries, func(a, b seenEntry) int { return a.ts.Compare(b.ts) })
	for _, e := range entries[:excess] {
		delete(p.seen, e.key)
	}
}

// saveWatermark writes the watermark and dedupe set atomically: the state is
// deep-copied under the lock, encoded, written to a temp file in the same
// directory, fsynced, and renamed over the target. A crash therefore leaves
// either the old or the new file, never a truncated one.
func (p *Poller) saveWatermark() {
	p.mu.Lock()
	path := p.watermarkIO
	if path == "" {
		p.mu.Unlock()
		return
	}
	state := watermarkState{
		Watermarks: make(map[string]time.Time, len(p.watermarks)),
		Seen:       make(map[string]time.Time, len(p.seen)),
	}
	for repo, ts := range p.watermarks {
		state.Watermarks[repo] = ts
	}
	for key, ts := range p.seen {
		state.Seen[key] = ts
	}
	p.mu.Unlock()

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		p.log.Warn("could not encode watermark", "err", err)
		return
	}
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			p.log.Warn("could not create watermark directory", "dir", dir, "err", err)
			return
		}
	}
	tmp, err := os.CreateTemp(dir, ".poller-watermark-*.tmp")
	if err != nil {
		p.log.Warn("could not create watermark temp file", "err", err)
		return
	}
	tmpName := tmp.Name()
	// Best effort: after a successful rename this removes nothing.
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		p.log.Warn("could not set watermark permissions", "err", err)
		return
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		p.log.Warn("could not write watermark", "err", err)
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		p.log.Warn("could not flush watermark", "err", err)
		return
	}
	if err := tmp.Close(); err != nil {
		p.log.Warn("could not close watermark", "err", err)
		return
	}
	if err := os.Rename(tmpName, path); err != nil {
		p.log.Warn("could not persist watermark", "path", path, "err", err)
		return
	}
	// Only a completed rename counts as a write.
	p.mu.Lock()
	p.writes++
	p.mu.Unlock()
}
