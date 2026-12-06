package repocontext

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestCacheHitsByContentHash(t *testing.T) {
	c, err := OpenCache(t.TempDir(), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	src := []byte("package demo\nfunc A() {}\n")
	hash := Hash(src)
	fs := &FileSymbols{Path: "a.go", Lang: "go", Defs: []Symbol{{Name: "A", Kind: "function", Line: 2}}}
	if err := c.Put(context.Background(), "o/r", "a.go", hash, fs); err != nil {
		t.Fatal(err)
	}

	got, ok := c.Get(context.Background(), "o/r", "a.go", hash)
	if !ok || len(got.Defs) != 1 || got.Defs[0].Name != "A" {
		t.Fatalf("cache get = %+v, %v", got, ok)
	}
	if _, ok := c.Get(context.Background(), "o/r", "a.go", Hash([]byte("different"))); ok {
		t.Fatal("cache should miss on a different content hash")
	}
	if _, ok := c.Get(context.Background(), "other/r", "a.go", hash); ok {
		t.Fatal("cache must be scoped per repository")
	}
}

func TestHashIsStable(t *testing.T) {
	a := Hash([]byte("x"))
	if a != Hash([]byte("x")) || len(a) != 64 {
		t.Fatalf("hash = %q", a)
	}
}

// A warm cache must round-trip the byte offsets, because the index derives each
// symbol body and its SimHash from them. Dropping the offsets silently disabled
// duplicate detection for every cached file.
func TestCacheRoundTripPreservesOffsets(t *testing.T) {
	c, err := OpenCache(t.TempDir(), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	src := []byte("package demo\n\nfunc Add(a, b int) int {\n\treturn a + b\n}\n")
	hash := Hash(src)
	start := len("package demo\n\n")
	end := len(src) - 1
	fs := &FileSymbols{Path: "a.go", Lang: "go", Defs: []Symbol{{
		Name: "Add", Kind: "function", Line: 3, EndLine: 5,
		StartByte: start, EndByte: end,
		Signature: "func Add(a, b int) int {",
	}}}
	if err := c.Put(context.Background(), "o/r", "a.go", hash, fs); err != nil {
		t.Fatal(err)
	}

	got, ok := c.Get(context.Background(), "o/r", "a.go", hash)
	if !ok {
		t.Fatal("expected a cache hit")
	}
	if len(got.Defs) != 1 {
		t.Fatalf("defs = %+v", got.Defs)
	}
	d := got.Defs[0]
	if d.StartByte != start || d.EndByte != end {
		t.Fatalf("offsets = %d-%d, want %d-%d", d.StartByte, d.EndByte, start, end)
	}
	if body := string(src[d.StartByte:d.EndByte]); SimHash(body) == 0 {
		t.Fatalf("restored offsets do not yield a body: %q", body)
	}
}

// Put must not run an aggregate query. The only COUNT(*) in the cache is the
// one-shot seed at open time; trimming is driven by an incremental counter.
func TestCacheTrimDoesNotCountPerPut(t *testing.T) {
	c, err := OpenCache(t.TempDir(), 5)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	seedQueries := c.countQueries.Load()
	if seedQueries != 1 {
		t.Fatalf("open should seed the counter with exactly one COUNT(*), got %d", seedQueries)
	}

	ctx := context.Background()
	for i := 0; i < 20; i++ {
		path := fmt.Sprintf("f%d.go", i)
		fs := &FileSymbols{Path: path, Lang: "go", Defs: []Symbol{{Name: path, Kind: "function", Line: 1}}}
		if err := c.Put(ctx, "o/r", path, Hash([]byte(path)), fs); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.countQueries.Load(); got != seedQueries {
		t.Fatalf("Put ran %d extra COUNT(*) queries, want 0", got-seedQueries)
	}
	if c.trimRuns.Load() == 0 {
		t.Fatal("expected the cache to trim after exceeding maxRows")
	}
	if got := c.rowCount(); got > 5 {
		t.Fatalf("tracked row count = %d, want <= 5", got)
	}
	if got := countRows(t, c); got > 5 {
		t.Fatalf("stored row count = %d, want <= 5", got)
	}
	// The oldest rows go first, so the most recent writes are still readable.
	if _, ok := c.Get(ctx, "o/r", "f19.go", Hash([]byte("f19.go"))); !ok {
		t.Fatal("newest entry should survive trimming")
	}
	if _, ok := c.Get(ctx, "o/r", "f0.go", Hash([]byte("f0.go"))); ok {
		t.Fatal("oldest entry should have been evicted")
	}
}

// Rewriting an existing key is an update, not an insert: it must not inflate
// the tracked row count or trigger a trim.
func TestCachePutSameKeyDoesNotGrowCount(t *testing.T) {
	c, err := OpenCache(t.TempDir(), 2)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	for i := 0; i < 10; i++ {
		fs := &FileSymbols{Path: "a.go", Lang: "go", Defs: []Symbol{{Name: fmt.Sprintf("F%d", i), Kind: "function", Line: 1}}}
		if err := c.Put(ctx, "o/r", "a.go", Hash([]byte("a.go")), fs); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.rowCount(); got != 1 {
		t.Fatalf("tracked row count = %d, want 1", got)
	}
	if c.trimRuns.Load() != 0 {
		t.Fatalf("trims = %d, want 0", c.trimRuns.Load())
	}
	got, ok := c.Get(ctx, "o/r", "a.go", Hash([]byte("a.go")))
	if !ok || len(got.Defs) != 1 || got.Defs[0].Name != "F9" {
		t.Fatalf("re-put should refresh the payload, got %+v, %v", got, ok)
	}
}

func countRows(t *testing.T, c *Cache) int {
	t.Helper()
	var n int
	if err := c.db.QueryRow(`SELECT COUNT(*) FROM parse_cache`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestIndexEntryCacheEvictsLeastRecentlyUsed(t *testing.T) {
	c := newIndexEntryCache(3, 0, 0)
	for _, k := range []string{"a", "b", "c"} {
		c.store(k, &indexEntry{})
	}
	if c.len() != 3 {
		t.Fatalf("len = %d, want 3", c.len())
	}
	// Touching "a" makes "b" the least recently used entry.
	if _, ok := c.load("a"); !ok {
		t.Fatal("expected a to be present")
	}
	c.store("d", &indexEntry{})
	if c.len() != 3 {
		t.Fatalf("len = %d, want 3 (bounded)", c.len())
	}
	if _, ok := c.load("b"); ok {
		t.Fatal("b should have been evicted")
	}
	for _, k := range []string{"a", "c", "d"} {
		if _, ok := c.load(k); !ok {
			t.Fatalf("%s should still be present", k)
		}
	}
}

func TestIndexEntryCacheStaysBounded(t *testing.T) {
	c := newIndexEntryCache(8, 0, 0)
	for i := 0; i < 200; i++ {
		c.store(fmt.Sprintf("k%d", i), &indexEntry{})
		if got := c.len(); got > 8 {
			t.Fatalf("len = %d after %d stores, want <= 8", got, i+1)
		}
	}
	if got := c.len(); got != 8 {
		t.Fatalf("len = %d, want 8", got)
	}
	if _, ok := c.load("k0"); ok {
		t.Fatal("oldest key should have been evicted")
	}
	if _, ok := c.load("k199"); !ok {
		t.Fatal("newest key should be present")
	}
}

func TestIndexEntryCacheExpiresEntries(t *testing.T) {
	c := newIndexEntryCache(4, 0, time.Minute)
	now := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return now }

	c.store("stale", &indexEntry{})
	now = now.Add(30 * time.Second)
	c.store("fresh", &indexEntry{})

	now = now.Add(31 * time.Second) // "stale" is past its TTL, "fresh" is not.
	if _, ok := c.load("stale"); ok {
		t.Fatal("expired entry should be gone")
	}
	if _, ok := c.load("fresh"); !ok {
		t.Fatal("fresh entry should still be present")
	}
	if got := c.len(); got != 1 {
		t.Fatalf("len = %d, want 1", got)
	}

	c.store("stale2", &indexEntry{})
	now = now.Add(2 * time.Minute)
	if removed := c.sweep(); removed != 2 {
		t.Fatalf("sweep removed %d entries, want 2", removed)
	}
	if got := c.len(); got != 0 {
		t.Fatalf("len = %d, want 0", got)
	}
}

func TestIndexEntryCacheDelete(t *testing.T) {
	c := newIndexEntryCache(2, 0, 0)
	c.store("a", &indexEntry{})
	c.delete("a")
	c.delete("missing")
	if c.len() != 0 {
		t.Fatalf("len = %d, want 0", c.len())
	}
	if _, ok := c.load("a"); ok {
		t.Fatal("deleted entry should be gone")
	}
}

func TestIndexEntryCacheReplacesValueInPlace(t *testing.T) {
	c := newIndexEntryCache(2, 0, 0)
	first := &indexEntry{}
	second := &indexEntry{}
	c.store("a", first)
	c.store("a", second)
	if got := c.len(); got != 1 {
		t.Fatalf("len = %d, want 1", got)
	}
	got, ok := c.load("a")
	if !ok || got != second {
		t.Fatalf("load = %p, %v; want %p", got, ok, second)
	}
}

func TestContextEntryCacheDefaults(t *testing.T) {
	opts := DefaultOptions()
	if opts.MaxContextEntries <= 0 || opts.ContextEntryTTL <= 0 {
		t.Fatalf("context entry defaults = %d entries, ttl %s", opts.MaxContextEntries, opts.ContextEntryTTL)
	}
	if got := newIndexEntryCache(0, 0, 0).max; got != defaultMaxContextEntries {
		t.Fatalf("max = %d, want %d", got, defaultMaxContextEntries)
	}
	if got := newIndexEntryCache(-1, 0, -time.Minute).max; got != defaultMaxContextEntries {
		t.Fatalf("max = %d, want %d", got, defaultMaxContextEntries)
	}
	if opts.MaxContextBytes <= 0 {
		t.Fatalf("MaxContextBytes default = %d, want a positive byte budget", opts.MaxContextBytes)
	}
}

// The SQLite cache is opened with a single connection, so many parse workers
// writing at once must not produce busy/locked errors.
func TestCacheConcurrentPuts(t *testing.T) {
	c, err := OpenCache(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	const goroutines, rounds = 16, 50
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				path := fmt.Sprintf("f%d_%d.go", g, i)
				hash := Hash([]byte(path))
				fs := &FileSymbols{Path: path, Lang: "go", Defs: []Symbol{{Name: path, Kind: "function", Line: 1}}}
				if err := c.Put(context.Background(), "o/r", path, hash, fs); err != nil {
					errs <- fmt.Errorf("put %s: %w", path, err)
					return
				}
				if _, ok := c.Get(context.Background(), "o/r", path, hash); !ok {
					errs <- fmt.Errorf("miss for %s", path)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got, want := countRows(t, c), goroutines*rounds; got != want {
		t.Fatalf("rows = %d, want %d", got, want)
	}
}

// deleteIf must only remove the entry it was given: a failed build cannot be
// allowed to delete the newer entry a later build installed for the same key.
func TestIndexEntryCacheDeleteIfKeepsReplacement(t *testing.T) {
	c := newIndexEntryCache(4, 0, 0)
	stale := &indexEntry{ready: make(chan struct{})}
	c.store("k", stale)
	newer := &indexEntry{ready: make(chan struct{})}
	c.store("k", newer)

	c.deleteIf("k", stale)
	got, ok := c.load("k")
	if !ok || got != newer {
		t.Fatalf("load = %p, %v; want the newer entry %p", got, ok, newer)
	}
	c.deleteIf("k", newer)
	if _, ok := c.load("k"); ok {
		t.Fatal("deleteIf did not remove the stored entry")
	}
}

// A count cap alone is not a memory bound: the cache must also evict by the
// bytes an index retains.
func TestIndexEntryCacheEnforcesByteBudget(t *testing.T) {
	c := newIndexEntryCache(16, 1000, 0)
	for i := 0; i < 4; i++ {
		ix := &Index{Files: []*IndexFile{{
			Path:   fmt.Sprintf("f%d.go", i),
			Source: make([]byte, 300),
		}}}
		entry := &indexEntry{ready: make(chan struct{})}
		entry.ix = ix
		close(entry.ready)
		c.store(fmt.Sprintf("k%d", i), entry)
	}
	if got := c.retainedBytes(); got > 1000 {
		t.Fatalf("retained bytes = %d, want <= 1000", got)
	}
	if got := c.len(); got > 3 {
		t.Fatalf("entries = %d, want the byte budget to evict", got)
	}
	if _, ok := c.load("k3"); !ok {
		t.Fatal("the newest entry should survive the byte budget")
	}
	if _, ok := c.load("k0"); ok {
		t.Fatal("the oldest entry should have been evicted")
	}
}

// readyCacheEntry wraps a finished index in a cache entry for tests that do not
// go through the builder.
func readyCacheEntry(ix *Index) *indexEntry {
	entry := &indexEntry{ready: make(chan struct{})}
	entry.ix = ix
	close(entry.ready)
	return entry
}

// A single entry larger than the whole byte budget must not be retained.
// Evicting every other entry cannot bring the total under budget, so keeping it
// would pin retainedBytes above maxBytes for as long as the entry lives.
func TestIndexEntryCacheRefusesOversizedEntry(t *testing.T) {
	c := newIndexEntryCache(16, 1000, 0)
	small := &Index{Files: []*IndexFile{{Path: "small.go", Source: make([]byte, 100)}}}
	oversized := &Index{Files: []*IndexFile{{Path: "big.go", Source: make([]byte, 4000)}}}

	// A ready entry stored directly (the hand-built path).
	c.store("small", readyCacheEntry(small))
	c.store("big", readyCacheEntry(oversized))
	if got := c.retainedBytes(); got > 1000 {
		t.Fatalf("retained bytes = %d, want <= 1000", got)
	}
	if _, ok := c.load("big"); ok {
		t.Fatal("an entry larger than the byte budget must not be cached")
	}
	if _, ok := c.load("small"); !ok {
		t.Fatal("the in-budget entry should survive")
	}

	// The same rule on the build path, where finish reports the size.
	entry := &indexEntry{ready: make(chan struct{})}
	entry.ix = oversized
	c.store("big2", entry)
	close(entry.ready)
	c.finish("big2", entry, oversized.RetainedBytes())
	if got := c.retainedBytes(); got > 1000 {
		t.Fatalf("retained bytes after finish = %d, want <= 1000", got)
	}
	if _, ok := c.load("big2"); ok {
		t.Fatal("finish cached an entry larger than the byte budget")
	}
}
