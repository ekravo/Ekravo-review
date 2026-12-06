package repocontext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/diff"
)

const (
	maxIndexFiles = 20_000
	maxIndexBytes = 96 << 20
	manifestName  = ".ekravo-manifest.json"
	// contextSweepInterval is how many ensure calls pass between sweeps of
	// expired in-memory index entries. Expired entries are also dropped when
	// they are looked up; the periodic sweep reclaims the ones that are never
	// requested again.
	contextSweepInterval = 32
)

// Engine owns fetched repositories, indexes, and the parse cache. It is safe
// for concurrent reviews; one index is built per repo@sha.
type Engine struct {
	source Source
	opts   Options
	cache  *Cache
	log    *slog.Logger

	// entries bounds the built indexes kept in memory: one entry per repo@sha,
	// evicted least-recently-used first and expired after Options.ContextEntryTTL.
	entries *indexEntryCache
	// mu serialises the miss path so exactly one build runs per repo@sha while
	// concurrent reviews share the pending entry.
	mu sync.Mutex
	// ensures counts ensure calls so expired entries are swept occasionally
	// instead of on every lookup.
	ensures atomic.Int64
}

type indexEntry struct {
	ready chan struct{}
	ix    *Index
	stats Stats
	err   error
}

// isReady reports whether the build for the entry has finished. A nil ready
// channel is treated as ready, which only happens for entries a test builds by
// hand.
func (e *indexEntry) isReady() bool {
	if e == nil || e.ready == nil {
		return true
	}
	select {
	case <-e.ready:
		return true
	default:
		return false
	}
}

// New builds an engine. A nil logger is allowed.
//
// Zero-valued limits are replaced with the production defaults: a hand-built
// Options{} would otherwise pass a zero timeout to context.WithTimeout, which
// produces an already-expired deadline and silently disables repo context for
// every review.
func New(source Source, opts Options, cache *Cache, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.Default()
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultOptions().Timeout
	}
	if opts.MaxContextEntries <= 0 {
		opts.MaxContextEntries = defaultMaxContextEntries
	}
	return &Engine{
		source:  source,
		opts:    opts,
		cache:   cache,
		log:     log,
		entries: newIndexEntryCache(opts.MaxContextEntries, opts.MaxContextBytes, opts.ContextEntryTTL),
	}
}

// Close releases the cache.
func (e *Engine) Close() error {
	if e.cache != nil {
		return e.cache.Close()
	}
	return nil
}

// Options returns the engine's current options.
func (e *Engine) Options() Options { return e.opts }

// Context retrieves a bounded reference block for one diff section. A failure
// is reported as an empty block, never as a review failure.
func (e *Engine) Context(ctx context.Context, repo, sha string, section []*diff.File) (string, Stats) {
	if e == nil || sha == "" || len(section) == 0 {
		return "", Stats{Mode: "off"}
	}
	diffChars := sectionDiff(section)
	if e.opts.Budget(diffChars) == 0 {
		return "", Stats{Mode: "on"}
	}

	buildCtx, cancel := context.WithTimeout(ctx, e.opts.Timeout)
	defer cancel()

	ix, buildStats, err := e.ensure(buildCtx, repo, sha, section)
	if err != nil {
		e.log.Warn("repository context unavailable; reviewing diff only",
			"repo", repo, "sha", sha, "err", err)
		return "", Stats{Partial: true, IndexSource: buildStats.IndexSource}
	}

	text, stats := ix.RetrieveContext(buildCtx, section, e.opts)
	stats.Partial = ix.Partial
	stats.IndexMS = buildStats.IndexMS
	stats.Fetched = buildStats.Fetched
	stats.Cached = buildStats.Cached
	stats.Symbols = buildStats.Symbols
	stats.IndexSource = ix.Source
	stats.Mode = "on"
	return text, stats
}

func (e *Engine) ensure(ctx context.Context, repo, sha string, section []*diff.File) (*Index, Stats, error) {
	key := repo + "@" + sha
	if e.ensures.Add(1)%contextSweepInterval == 0 {
		e.entries.sweep()
	}
	e.mu.Lock()
	if entry, ok := e.entries.load(key); ok {
		e.mu.Unlock()
		select {
		case <-entry.ready:
			return entry.ix, entry.stats, entry.err
		case <-ctx.Done():
			return nil, Stats{}, ctx.Err()
		}
	}
	entry := &indexEntry{ready: make(chan struct{})}
	e.entries.store(key, entry)
	e.mu.Unlock()

	e.buildEntry(ctx, key, entry, repo, sha, section)
	return entry.ix, entry.stats, entry.err
}

// buildEntry fills entry and publishes it. The ready channel is closed exactly
// once, even when the build panics, so a failed build can never leave every
// later ensure for the same repo@sha blocked until its own context expires.
func (e *Engine) buildEntry(ctx context.Context, key string, entry *indexEntry, repo, sha string, section []*diff.File) {
	defer func() {
		if r := recover(); r != nil {
			entry.ix, entry.stats = nil, Stats{}
			entry.err = fmt.Errorf("context: index build panicked: %v", r)
			e.log.Error("context: index build panicked", "repo", repo, "sha", sha, "panic", r)
		}
		close(entry.ready)
		// Account for the retained size before eviction runs: the entry now
		// counts toward both the entry cap and the byte budget.
		e.entries.finish(key, entry, entry.ix.RetainedBytes())
		if entry.err != nil {
			// Only remove this build's entry; a newer one for the same key may
			// have replaced it while the build ran.
			e.entries.deleteIf(key, entry)
		}
	}()
	entry.ix, entry.stats, entry.err = e.build(ctx, repo, sha, changedDirs(section))
}

func (e *Engine) build(ctx context.Context, repo, sha string, changed []string) (*Index, Stats, error) {
	// The SHA is attacker-influenced (it comes from the pull request), so it is
	// validated before it is ever joined into a filesystem path.
	dir, err := e.repoDir(repo, sha)
	if err != nil {
		return nil, Stats{}, err
	}
	stats := Stats{}

	if ok, _ := e.cached(dir); ok {
		files, err := collectFiles(dir, e.opts, changed)
		if err == nil && len(files) > 0 {
			ix, bs := (&Builder{Cache: e.cache, Opts: e.opts, Log: e.log}).
				Build(ctx, repo, sha, files, "cache")
			return ix, bs, nil
		}
		// A corrupt cache must not poison every later review.
		if err := e.removeRepoDir(dir); err != nil {
			e.log.Warn("context: refusing to clear cached repo", "dir", dir, "err", err)
		}
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, stats, err
	}

	strategy := e.opts.Fetch
	sizeKB := 0
	if e.source != nil {
		if n, err := e.source.RepoSizeKB(ctx, repo); err == nil {
			sizeKB = n
		}
	}
	if strategy == "" || strategy == "auto" {
		if sizeKB > 150*1024 {
			strategy = "git"
		} else {
			strategy = "tarball"
		}
	}

	var fetchErr error
	// partialFetch records that some files could not be fetched, so an empty
	// result still yields a partial index instead of failing the review.
	partialFetch := false
	switch strategy {
	case "tarball":
		fetchErr = fetchTarball(ctx, e.source, repo, sha, dir, e.opts)
	case "git":
		fetchErr = fetchGit(ctx, e.source, repo, sha, dir, changed)
	case "api":
		fetchErr = fetchAPI(ctx, e.source, repo, sha, dir, changed, e.opts)
	default:
		fetchErr = fmt.Errorf("unknown CONTEXT_FETCH %q", strategy)
	}
	if fetchErr != nil {
		e.log.Warn("context fetch failed; trying GitHub tree API",
			"repo", repo, "sha", sha, "strategy", strategy, "err", fetchErr)
		err := fetchAPI(ctx, e.source, repo, sha, dir, changed, e.opts)
		switch {
		case err == nil:
			strategy = "api"
		case isPartialFetch(err):
			// Keep the files that did arrive; a partial index beats no index.
			e.log.Warn("context: some files could not be fetched; indexing the rest",
				"repo", repo, "sha", sha, "err", err)
			partialFetch = true
			strategy = "api"
		default:
			return nil, stats, fmt.Errorf("%s: %w; api: %v", strategy, fetchErr, err)
		}
	}

	if err := writeManifest(dir, manifest{
		Repo: repo, SHA: sha, Strategy: strategy, BuiltAt: time.Now().UTC(),
	}); err != nil {
		e.log.Debug("context manifest write failed", "err", err)
	}

	files, err := collectFiles(dir, e.opts, changed)
	if err != nil {
		return nil, stats, err
	}
	if len(files) == 0 {
		if partialFetch {
			// The fetch was only partially successful and nothing landed on
			// disk, e.g. the very first file exceeded a size limit. Return an
			// empty partial index: the review proceeds without context instead
			// of failing on a repository the API refused to hand over.
			ix, bs := (&Builder{Cache: e.cache, Opts: e.opts, Log: e.log}).
				Build(ctx, repo, sha, nil, strategy)
			ix.Partial = true
			return ix, bs, nil
		}
		return nil, stats, errors.New("context: repository produced no indexable files")
	}
	ix, bs := (&Builder{Cache: e.cache, Opts: e.opts, Log: e.log}).
		Build(ctx, repo, sha, files, strategy)
	ix.Partial = strategy == "api"
	return ix, bs, nil
}

// cacheRoot is the directory every fetched repository lives under. Nothing
// outside it may be created or deleted by the engine.
func (e *Engine) cacheRoot() string {
	return filepath.Clean(filepath.Join(e.opts.CacheDir, "repos"))
}

// repoDir returns the on-disk directory for repo@sha. It fails closed when the
// ref is not a plausible SHA or branch name, or when the joined path escapes
// the cache root.
func (e *Engine) repoDir(repo, sha string) (string, error) {
	if err := validateRef(sha); err != nil {
		return "", err
	}
	root := e.cacheRoot()
	dir := filepath.Join(root, safeRepoName(repo), sha)
	if !within(root, dir) {
		return "", fmt.Errorf("context: repo path %q escapes cache root", dir)
	}
	return dir, nil
}

// removeRepoDir deletes a repository directory, but only when it resolves
// inside the cache root.
func (e *Engine) removeRepoDir(dir string) error {
	root := e.cacheRoot()
	target := filepath.Clean(dir)
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return fmt.Errorf("context: cannot resolve %q against cache root: %w", dir, err)
	}
	if rel == "." || rel == ".." || filepath.IsAbs(rel) ||
		strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("context: refusing to remove %q outside cache root %q", target, root)
	}
	return os.RemoveAll(target)
}

var (
	// hexRef matches a full or abbreviated commit SHA.
	hexRef = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)
	// namedRef matches a branch, tag, or "owner/repo" style ref. Anything
	// outside this alphabet (spaces, "=", ":", globs) is rejected.
	namedRef = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
)

// validateRef accepts only a hex commit SHA or a conservative branch/tag name.
// It is applied to every ref before the ref reaches a filesystem path or a git
// command line.
func validateRef(ref string) error {
	if ref == "" {
		return errors.New("context: empty git ref")
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("context: refusing git ref %q: must not start with '-'", ref)
	}
	if len(ref) > 255 {
		return fmt.Errorf("context: refusing git ref of length %d", len(ref))
	}
	if strings.Contains(ref, "..") {
		return fmt.Errorf("context: refusing git ref %q: contains '..'", ref)
	}
	if strings.ContainsAny(ref, "\\\x00\n\r\t") {
		return fmt.Errorf("context: refusing git ref %q: invalid character", ref)
	}
	if hexRef.MatchString(ref) {
		return nil
	}
	if !namedRef.MatchString(ref) {
		return fmt.Errorf("context: refusing git ref %q: invalid characters", ref)
	}
	if strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") {
		return fmt.Errorf("context: refusing git ref %q: invalid path shape", ref)
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("context: refusing git ref %q: invalid path segment", ref)
		}
	}
	return nil
}

// safeRepoName flattens "owner/repo" into a single path element.
func safeRepoName(repo string) string {
	repo = strings.ReplaceAll(repo, "\\", "/")
	repo = strings.ReplaceAll(repo, "/", "__")
	repo = strings.ReplaceAll(repo, "..", "_")
	repo = strings.TrimPrefix(repo, ".")
	if repo == "" {
		return "unknown"
	}
	return repo
}

func (e *Engine) cached(dir string) (bool, error) {
	if _, err := os.Stat(filepath.Join(dir, manifestName)); err != nil {
		return false, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return false, err
	}
	return true, nil
}

type manifest struct {
	Repo     string    `json:"repo"`
	SHA      string    `json:"sha"`
	Strategy string    `json:"strategy"`
	BuiltAt  time.Time `json:"built_at"`
}

func writeManifest(dir string, m manifest) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, manifestName), data, 0o600)
}

func collectFiles(dir string, opts Options, changed []string) ([]FileInput, error) {
	changedRank := map[string]int{}
	for _, p := range changed {
		changedRank[p] = 0
		dir := filepath.ToSlash(filepath.Dir(p))
		if dir != "." {
			changedRank[dir] = 1
		}
	}

	type item struct {
		path string
		rank int
	}
	var items []item
	var total int64
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			if skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if skipFile(rel, d.Name(), opts.MaxFileKB) {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || info.Size() == 0 || info.Size() > int64(opts.MaxFileKB)*1024 {
			return nil
		}
		total += info.Size()
		if total > maxIndexBytes || len(items) >= maxIndexFiles {
			return filepath.SkipAll
		}
		rank := 2
		if r, ok := changedRank[rel]; ok {
			rank = r
		} else if r, ok := changedRank[filepath.ToSlash(filepath.Dir(rel))]; ok {
			rank = r + 1
		}
		items = append(items, item{path: rel, rank: rank})
		return nil
	})
	if err != nil {
		return nil, err
	}

	sort.SliceStable(items, func(i, j int) bool {
		if items[i].rank != items[j].rank {
			return items[i].rank < items[j].rank
		}
		return items[i].path < items[j].path
	})

	out := make([]FileInput, 0, len(items))
	for _, it := range items {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(it.path)))
		if err != nil {
			continue
		}
		if isBinary(data) {
			continue
		}
		out = append(out, FileInput{Path: it.path, Source: data})
	}
	return out, nil
}

func changedDirs(section []*diff.File) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range section {
		if f == nil {
			continue
		}
		if !seen[f.Path] {
			seen[f.Path] = true
			out = append(out, f.Path)
		}
		dir := filepath.ToSlash(filepath.Dir(f.Path))
		if dir != "." && !seen[dir] {
			seen[dir] = true
			out = append(out, dir)
		}
	}
	return out
}

var skippedDirs = map[string]bool{
	".git": true, "node_modules": true, "vendor": true, "dist": true,
	"build": true, "target": true, ".venv": true, "venv": true,
	"__pycache__": true, ".idea": true, ".vscode": true, ".next": true,
	"coverage": true, "bin": true, "obj": true, "Pods": true,
}

func skipDir(name string) bool { return skippedDirs[name] }

var skippedExt = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".ico": true, ".pdf": true, ".zip": true, ".gz": true, ".tar": true,
	".jar": true, ".exe": true, ".dll": true, ".so": true, ".dylib": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".mp4": true,
	".mp3": true, ".lock": true, ".min.js": true, ".map": true,
}

func skipFile(path, name string, maxKB int) bool {
	lower := strings.ToLower(path)
	for ext := range skippedExt {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	if name == ".DS_Store" || strings.HasPrefix(name, ".env") || strings.HasPrefix(name, ".ekravo-") {
		return true
	}
	return false
}

func isBinary(src []byte) bool {
	n := len(src)
	if n > 8000 {
		n = 8000
	}
	for i := 0; i < n; i++ {
		if src[i] == 0 {
			return true
		}
	}
	return false
}
