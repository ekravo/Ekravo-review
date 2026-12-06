package repocontext

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/diff"
)

// newTarballEngine builds an engine over a fake source that serves one small
// repository tarball, so ensure() exercises the real fetch-and-index path.
func newTarballEngine(t *testing.T, opts Options) (*Engine, *fakeSource) {
	t.Helper()
	if opts.Fetch == "" {
		opts.Fetch = "tarball"
	}
	// Always isolate the on-disk cache: DefaultOptions points it at the process
	// working directory, which would leak between tests.
	opts.CacheDir = t.TempDir()
	opts.Timeout = 5 * time.Second
	src := &fakeSource{tarball: makeTar(t, "repo-sha/", map[string]string{
		"a.go": "package demo\n\nfunc A() int { return 1 }\n",
	})}
	cache, err := OpenCache(opts.CacheDir, 100)
	if err != nil {
		t.Fatal(err)
	}
	eng := New(src, opts, cache, nil)
	t.Cleanup(func() { _ = eng.Close() })
	return eng, src
}

// The in-memory index entries must stay bounded: a long-lived process cannot
// keep one index per reviewed commit forever.
func TestEngineContextEntriesAreBounded(t *testing.T) {
	opts := DefaultOptions()
	opts.MaxContextEntries = 2
	eng, _ := newTarballEngine(t, opts)

	ctx := context.Background()
	first, _, err := eng.ensure(ctx, "o/r", "sha1", nil)
	if err != nil || first == nil {
		t.Fatalf("ensure sha1 = %v, %v", first, err)
	}
	if got := eng.entries.len(); got != 1 {
		t.Fatalf("entries = %d, want 1", got)
	}

	for _, sha := range []string{"sha2", "sha3"} {
		if _, _, err := eng.ensure(ctx, "o/r", sha, nil); err != nil {
			t.Fatalf("ensure %s: %v", sha, err)
		}
	}
	if got := eng.entries.len(); got != 2 {
		t.Fatalf("entries = %d, want 2 (bounded by MaxContextEntries)", got)
	}

	// sha1 was evicted, so asking for it again rebuilds instead of reusing.
	rebuilt, _, err := eng.ensure(ctx, "o/r", "sha1", nil)
	if err != nil || rebuilt == nil {
		t.Fatalf("ensure sha1 again = %v, %v", rebuilt, err)
	}
	if rebuilt == first {
		t.Fatal("evicted entry was reused; the in-memory cache is not bounded")
	}

	// A key that is still cached must be reused, not rebuilt.
	reused, _, err := eng.ensure(ctx, "o/r", "sha1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if reused != rebuilt {
		t.Fatal("repeat ensure rebuilt an entry that was still cached")
	}
	if got := eng.entries.len(); got != 2 {
		t.Fatalf("entries = %d after re-ensure, want 2", got)
	}
}

// An expired in-memory entry must be dropped and rebuilt from the on-disk
// cache rather than reused.
func TestEngineReloadsExpiredContextEntry(t *testing.T) {
	opts := DefaultOptions()
	opts.ContextEntryTTL = time.Minute
	eng, src := newTarballEngine(t, opts)

	now := time.Unix(1_700_000_000, 0)
	eng.entries.now = func() time.Time { return now }

	ctx := context.Background()
	first, _, err := eng.ensure(ctx, "o/r", "sha1", nil)
	if err != nil || first == nil {
		t.Fatalf("ensure = %v, %v", first, err)
	}
	key := "o/r@sha1"

	now = now.Add(30 * time.Second)
	if reused, _, err := eng.ensure(ctx, "o/r", "sha1", nil); err != nil || reused != first {
		t.Fatalf("entry within its TTL should be reused: %v, %v", reused, err)
	}

	now = now.Add(31 * time.Second) // now past the stored entry's deadline
	if _, ok := eng.entries.load(key); ok {
		t.Fatal("expired entry was still returned")
	}
	if got := eng.entries.len(); got != 0 {
		t.Fatalf("entries = %d, want 0 after the expired entry was dropped", got)
	}

	reloaded, _, err := eng.ensure(ctx, "o/r", "sha1", nil)
	if err != nil || reloaded == nil {
		t.Fatalf("ensure after expiry = %v, %v", reloaded, err)
	}
	if reloaded == first {
		t.Fatal("expired entry was reloaded instead of rebuilt")
	}
	if got := eng.entries.len(); got != 1 {
		t.Fatalf("entries = %d, want 1", got)
	}
	// The repository was already fetched, so the rebuild must not re-download.
	if calls := src.calls.Load(); calls != 1 {
		t.Fatalf("tarball calls = %d, want 1 (the rebuild should use the cache)", calls)
	}
}

// Entries that are never requested again are reclaimed by the periodic sweep,
// not only by a lookup.
func TestEngineSweepsExpiredContextEntries(t *testing.T) {
	opts := DefaultOptions()
	opts.ContextEntryTTL = time.Minute
	opts.MaxContextEntries = 8
	eng, _ := newTarballEngine(t, opts)

	now := time.Unix(1_700_000_000, 0)
	eng.entries.now = func() time.Time { return now }

	ctx := context.Background()
	for _, sha := range []string{"sha1", "sha2", "sha3"} {
		if _, _, err := eng.ensure(ctx, "o/r", sha, nil); err != nil {
			t.Fatalf("ensure %s: %v", sha, err)
		}
	}
	if got := eng.entries.len(); got != 3 {
		t.Fatalf("entries = %d, want 3", got)
	}

	now = now.Add(2 * time.Minute)
	// Arrange for the next ensure call to be the one that triggers a sweep.
	eng.ensures.Store(contextSweepInterval - 1)
	if _, _, err := eng.ensure(ctx, "o/r", "sha4", nil); err != nil {
		t.Fatalf("ensure sha4: %v", err)
	}
	if got := eng.entries.len(); got != 1 {
		t.Fatalf("entries = %d after the sweep, want 1 (only the fresh entry)", got)
	}
}

// A size limit that rejects the very first file must still be reported as a
// partial fetch, with nothing written to disk.
func TestFetchAPIFirstFileTooLargeIsPartial(t *testing.T) {
	dir := t.TempDir()
	src := &apiSource{
		tree:  []TreeEntry{{Path: "big.go", Size: 10}},
		files: map[string]string{"big.go": strings.Repeat("q", 2<<20)},
	}
	opts := DefaultOptions()
	opts.MaxFileKB = 512

	err := fetchAPI(context.Background(), src, "o/r", "abc1234", dir, []string{"big.go"}, opts)
	if err == nil {
		t.Fatal("fetchAPI = nil, want a partial size-limit error")
	}
	if !errors.Is(err, errAPITooLarge) {
		t.Fatalf("err = %v, want errAPITooLarge", err)
	}
	if !isPartialFetch(err) {
		t.Fatalf("err = %v, want a partialFetchError", err)
	}
	var partial *partialFetchError
	if !errors.As(err, &partial) {
		t.Fatalf("err = %v, want a partialFetchError", err)
	}
	if partial.Wrote != 0 || partial.Failed == 0 {
		t.Fatalf("partial = %+v, want 0 written and at least 1 failed", partial)
	}
	if !strings.Contains(err.Error(), "big.go") {
		t.Fatalf("err = %v, want it to name big.go", err)
	}
	entries, rerr := os.ReadDir(dir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(entries) != 0 {
		t.Fatalf("dir has %d entries, want 0 (an empty partial index)", len(entries))
	}
}

// The aggregate cap can trip on the first file too, when the per-file cap is
// larger than the aggregate cap.
func TestFetchAPIAggregateLimitOnFirstFileIsPartial(t *testing.T) {
	dir := t.TempDir()
	body := strings.Repeat("q", 2<<20)
	src := &apiSource{
		tree:  []TreeEntry{{Path: "big.go", Size: 10}},
		files: map[string]string{"big.go": body},
	}
	opts := DefaultOptions()
	opts.MaxFileKB = 4096 // the per-file cap passes
	opts.MaxRepoMB = 1    // the aggregate cap becomes 1 MiB

	err := fetchAPI(context.Background(), src, "o/r", "abc1234", dir, []string{"big.go"}, opts)
	if err == nil {
		t.Fatal("fetchAPI = nil, want a partial aggregate-limit error")
	}
	if !errors.Is(err, errAPITooLarge) {
		t.Fatalf("err = %v, want errAPITooLarge", err)
	}
	if !isPartialFetch(err) {
		t.Fatalf("err = %v, want a partialFetchError", err)
	}
	var partial *partialFetchError
	if !errors.As(err, &partial) {
		t.Fatalf("err = %v, want a partialFetchError", err)
	}
	if partial.Wrote != 0 || partial.Failed == 0 {
		t.Fatalf("partial = %+v, want 0 written and at least 1 failed", partial)
	}
	if !strings.Contains(err.Error(), "aggregate limit") {
		t.Fatalf("err = %v, want it to mention the aggregate limit", err)
	}
	entries, rerr := os.ReadDir(dir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if len(entries) != 0 {
		t.Fatalf("dir has %d entries, want 0", len(entries))
	}
}

// When the API fallback rejects every file for size, the engine must return an
// empty partial index rather than failing the review.
func TestEngineKeepsPartialIndexWhenAPIFetchTooLarge(t *testing.T) {
	opts := DefaultOptions()
	opts.CacheDir = t.TempDir()
	opts.Fetch = "tarball" // apiSource has no tarball, so the API fallback runs
	opts.Timeout = 5 * time.Second
	opts.MaxFileKB = 512
	opts.MinDiffChars = 0
	opts.MaxChars = 5000
	opts.RatioMax = 1

	src := &apiSource{
		tree:  []TreeEntry{{Path: "big.go", Size: 10}},
		files: map[string]string{"big.go": strings.Repeat("q", 2<<20)},
	}
	cache, err := OpenCache(opts.CacheDir, 100)
	if err != nil {
		t.Fatal(err)
	}
	eng := New(src, opts, cache, nil)
	defer eng.Close()

	// The changed path is what selects the tree entry to download.
	patch := "@@ -1,1 +1,2 @@\n package demo\n+func Use() { Target() }\n"
	f, perr := diff.ParseFilePatch("big.go", "modified", patch)
	if perr != nil {
		t.Fatal(perr)
	}
	section := []*diff.File{f}

	ix, stats, err := eng.ensure(context.Background(), "o/r", "abc1234", section)
	if err != nil {
		t.Fatalf("ensure should not fail on a size-limited fetch: %v", err)
	}
	if ix == nil {
		t.Fatal("ensure returned a nil index")
	}
	if !ix.Partial {
		t.Fatal("index should be marked partial")
	}
	if len(ix.Files) != 0 {
		t.Fatalf("index files = %d, want 0", len(ix.Files))
	}
	if stats.IndexSource != "api" {
		t.Fatalf("index source = %q, want api", stats.IndexSource)
	}

	// The empty index must be usable end to end: no context, no failure.
	text, cstats := eng.Context(context.Background(), "o/r", "abc1234", section)
	if text != "" {
		t.Fatalf("context = %q, want an empty block", text)
	}
	if !cstats.Partial {
		t.Fatalf("stats = %+v, want Partial", cstats)
	}
	if cstats.Mode != "on" {
		t.Fatalf("stats mode = %q, want on", cstats.Mode)
	}
}

// blockingSource holds every Tarball call until release is closed, so a test
// can keep an index build in flight. It counts fetches per ref.
type blockingSource struct {
	tarball []byte
	release chan struct{}
	started chan string

	mu      sync.Mutex
	fetches map[string]int
}

func newBlockingSource(t *testing.T) *blockingSource {
	t.Helper()
	return &blockingSource{
		tarball: makeTar(t, "repo-sha/", map[string]string{
			"a.go": "package demo\n\nfunc A() int { return 1 }\n",
		}),
		release: make(chan struct{}),
		started: make(chan string, 16),
		fetches: map[string]int{},
	}
}

func (b *blockingSource) RepoSizeKB(context.Context, string) (int, error) { return 10, nil }

func (b *blockingSource) Tarball(ctx context.Context, _, ref string, w io.Writer) error {
	b.mu.Lock()
	b.fetches[ref]++
	b.mu.Unlock()
	select {
	case b.started <- ref:
	default:
	}
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	_, err := w.Write(b.tarball)
	return err
}

func (b *blockingSource) Tree(context.Context, string, string) ([]TreeEntry, error) { return nil, nil }
func (b *blockingSource) FileAt(context.Context, string, string, string) ([]byte, error) {
	return nil, nil
}
func (b *blockingSource) GitAuth(context.Context, string) (string, error) { return "", nil }
func (b *blockingSource) WebBaseURL() string                              { return "https://github.com" }

func (b *blockingSource) fetchCount(ref string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fetches[ref]
}

// An in-flight build must never be evicted: doing so lets a second caller start
// a duplicate build of the same repo@sha into the same directory, and a failing
// build must not delete the entry a newer build installed.
func TestEngineKeepsInFlightBuildsDuringEviction(t *testing.T) {
	opts := DefaultOptions()
	opts.CacheDir = t.TempDir()
	opts.Fetch = "tarball"
	opts.Timeout = 10 * time.Second
	opts.MaxContextEntries = 1

	src := newBlockingSource(t)
	cache, err := OpenCache(opts.CacheDir, 100)
	if err != nil {
		t.Fatal(err)
	}
	eng := New(src, opts, cache, nil)
	defer eng.Close()

	type result struct {
		ix  *Index
		err error
	}
	run := func(sha string) <-chan result {
		ch := make(chan result, 1)
		go func() {
			ix, _, err := eng.ensure(context.Background(), "o/r", sha, nil)
			ch <- result{ix: ix, err: err}
		}()
		return ch
	}
	waitStarted := func(want string) {
		t.Helper()
		select {
		case got := <-src.started:
			if got != want {
				t.Fatalf("fetch started for %q, want %q", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no fetch started for %q", want)
		}
	}

	a := run("shaA")
	waitStarted("shaA")

	// B arrives while A is still building. A is the only entry and it is not
	// ready, so it must survive the eviction pass.
	b := run("shaB")
	waitStarted("shaB")

	if _, ok := eng.entries.load("o/r@shaA"); !ok {
		t.Fatal("the in-flight entry for shaA was evicted")
	}

	// A third request for shaA must join the in-flight build instead of
	// starting a second fetch.
	a2 := run("shaA")

	close(src.release)
	for _, ch := range []<-chan result{a, b, a2} {
		select {
		case r := <-ch:
			if r.err != nil {
				t.Fatalf("ensure failed: %v", r.err)
			}
			if r.ix == nil {
				t.Fatal("ensure returned a nil index")
			}
		case <-time.After(20 * time.Second):
			t.Fatal("ensure did not finish")
		}
	}

	if got := src.fetchCount("shaA"); got != 1 {
		t.Fatalf("shaA fetched %d times, want 1", got)
	}
	if got := src.fetchCount("shaB"); got != 1 {
		t.Fatalf("shaB fetched %d times, want 1", got)
	}
	if got := eng.entries.readyLen(); got > opts.MaxContextEntries {
		t.Fatalf("ready entries = %d, want <= %d", got, opts.MaxContextEntries)
	}
}

// The engine deadline must reach ranking: a tiny Options.Timeout has to cut the
// retrieval short instead of running a full ranking pass over the index.
func TestEngineContextHonoursTimeoutDuringRanking(t *testing.T) {
	opts := DefaultOptions()
	opts.CacheDir = t.TempDir()
	opts.MinDiffChars = 0
	opts.MaxChars = 20_000
	opts.RatioMax = 1
	opts.Timeout = 200 * time.Microsecond

	eng := New(nil, opts, nil, nil)
	defer eng.Close()

	ix := buildLargeIndex(t, 3000, 10)
	entry := &indexEntry{ready: make(chan struct{})}
	entry.ix = ix
	close(entry.ready)
	eng.entries.store("o/r@bigsha", entry)

	section := syntheticSection("changed.go", "\tx := v * 3", "\ty := HotEntry(x)")

	// The fixture must rank slower than the timeout, otherwise the assertion
	// below would prove nothing.
	start := time.Now()
	if text, _ := ix.RetrieveContext(context.Background(), section, opts); text == "" {
		t.Fatal("baseline retrieval produced no context")
	}
	if baseline := time.Since(start); baseline < time.Millisecond {
		t.Fatalf("fixture ranks in %s; it must be slower than the %s timeout", baseline, opts.Timeout)
	}

	start = time.Now()
	text, stats := eng.Context(context.Background(), "o/r", "bigsha", section)
	elapsed := time.Since(start)
	if elapsed > 250*time.Millisecond {
		t.Fatalf("Context took %s with a %s timeout", elapsed, opts.Timeout)
	}
	if text != "" {
		t.Fatalf("a timed-out Context returned %d chars", len(text))
	}
	if stats.Mode != "on" {
		t.Fatalf("stats mode = %q, want on", stats.Mode)
	}
}

// A hand-built Options{} must not silently disable repo context. A zero
// Timeout becomes an already-expired deadline in Engine.Context, so every
// ensure fails and the review proceeds without context; a zero
// MaxContextEntries would let the entry cache fall back to an unbounded count.
func TestEngineDefaultsZeroTimeoutAndEntryLimit(t *testing.T) {
	dir := t.TempDir()
	src := &fakeSource{tarball: makeTar(t, "repo-sha/", map[string]string{
		"a.go": "package demo\n\nfunc A() int { return 1 }\n",
	})}
	cache, err := OpenCache(dir, 100)
	if err != nil {
		t.Fatal(err)
	}
	// Everything the fetch path needs, but deliberately no Timeout and no
	// MaxContextEntries.
	eng := New(src, Options{Fetch: "tarball", CacheDir: dir, MaxFileKB: 512}, cache, nil)
	t.Cleanup(func() { _ = eng.Close() })

	if got, want := eng.Options().Timeout, DefaultOptions().Timeout; got != want {
		t.Fatalf("Timeout = %s, want the default %s", got, want)
	}
	if got := eng.Options().MaxContextEntries; got != defaultMaxContextEntries {
		t.Fatalf("MaxContextEntries = %d, want %d", got, defaultMaxContextEntries)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ix, _, err := eng.ensure(ctx, "o/r", "sha-defaults", nil)
	if err != nil || ix == nil {
		t.Fatalf("ensure with zero-valued options = %v, %v; the defaulted timeout must be usable", ix, err)
	}

	// Negative values are defaulted as well.
	neg := New(nil, Options{Timeout: -time.Second, MaxContextEntries: -1}, nil, nil)
	if got := neg.Options().Timeout; got != DefaultOptions().Timeout {
		t.Fatalf("negative Timeout = %s, want the default", got)
	}
	if got := neg.Options().MaxContextEntries; got != defaultMaxContextEntries {
		t.Fatalf("negative MaxContextEntries = %d, want %d", got, defaultMaxContextEntries)
	}
}
