package repocontext

import (
	"container/list"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// defaultMaxContextEntries bounds the engine's in-memory index entries when no
// limit is configured.
const defaultMaxContextEntries = 256

// defaultMaxContextBytes bounds the bytes retained by the engine's in-memory
// index entries. A count cap alone allows MaxContextEntries x maxIndexBytes of
// resident memory, which is tens of gigabytes.
const defaultMaxContextBytes = 1 << 30 // 1 GiB

// Cache persists parse results by content hash. A new base SHA normally changes
// a handful of files, so only those are re-parsed.
type Cache struct {
	db      *sql.DB
	maxRows int

	// rows is an incremental count of stored rows. It is seeded once from the
	// table and then maintained by Put/trim, so the hot write path never runs
	// COUNT(*).
	rows atomic.Int64
	// countQueries and trimRuns are diagnostics used by tests to prove the
	// write path does not scan the table.
	countQueries atomic.Int64
	trimRuns     atomic.Int64
	trimMu       sync.Mutex
}

// OpenCache creates the cache directory and database.
func OpenCache(dir string, maxRows int) (*Cache, error) {
	if dir == "" {
		dir = ".ekravo-context"
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create context cache: %w", err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "index.db")+
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	// SQLite serialises writers, and Builder.Build runs up to eight parse
	// workers that each Get and Put. An unbounded pool turns that into
	// connection churn and SQLITE_BUSY waits, so the cache uses one connection
	// (the store uses a small pool of its own).
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	c := &Cache{db: db, maxRows: maxRows}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	_, err = db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS parse_cache (
  repo         TEXT NOT NULL,
  path         TEXT NOT NULL,
  content_hash TEXT NOT NULL,
  lang         TEXT NOT NULL,
  data         TEXT NOT NULL,
  parsed_at    TEXT NOT NULL,
  PRIMARY KEY (repo, path, content_hash)
);
CREATE INDEX IF NOT EXISTS idx_parse_cache_age ON parse_cache(parsed_at);
`)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate context cache: %w", err)
	}
	// Seed the incremental row counter once, at open time.
	var n int64
	c.countQueries.Add(1)
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM parse_cache`).Scan(&n); err == nil {
		c.rows.Store(n)
	}
	return c, nil
}

// Close releases the cache handle.
func (c *Cache) Close() error { return c.db.Close() }

// Hash returns the cache key for a file body.
func Hash(src []byte) string {
	sum := sha256.Sum256(src)
	return hex.EncodeToString(sum[:])
}

// Get returns a cached parse result.
func (c *Cache) Get(ctx context.Context, repo, path, hash string) (*FileSymbols, bool) {
	var data string
	err := c.db.QueryRowContext(ctx,
		`SELECT data FROM parse_cache WHERE repo = ? AND path = ? AND content_hash = ?`,
		repo, path, hash).Scan(&data)
	if err != nil {
		return nil, false
	}
	var fs FileSymbols
	if json.Unmarshal([]byte(data), &fs) != nil {
		return nil, false
	}
	return &fs, true
}

// Put stores one parse result and trims the table when it grows past maxRows.
// The row count is tracked incrementally so Put never scans the table.
func (c *Cache) Put(ctx context.Context, repo, path, hash string, fs *FileSymbols) error {
	data, err := json.Marshal(fs)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := c.db.ExecContext(ctx, `
INSERT INTO parse_cache (repo, path, content_hash, lang, data, parsed_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(repo, path, content_hash) DO NOTHING`,
		repo, path, hash, fs.Lang, string(data), now)
	if err != nil {
		return err
	}
	added, rerr := res.RowsAffected()
	switch {
	case rerr != nil:
		// The driver could not report the row count, so fall back to a plain
		// upsert: correctness first, the counter stays approximate.
		if _, err := c.db.ExecContext(ctx, `
INSERT INTO parse_cache (repo, path, content_hash, lang, data, parsed_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(repo, path, content_hash) DO UPDATE SET
  data = excluded.data, lang = excluded.lang, parsed_at = excluded.parsed_at`,
			repo, path, hash, fs.Lang, string(data), now); err != nil {
			return err
		}
	case added > 0:
		c.rows.Add(added)
	default:
		// The row already existed, so refresh the payload and its age instead
		// of counting it twice.
		if _, err := c.db.ExecContext(ctx, `
UPDATE parse_cache SET data = ?, lang = ?, parsed_at = ?
WHERE repo = ? AND path = ? AND content_hash = ?`,
			string(data), fs.Lang, now, repo, path, hash); err != nil {
			return err
		}
	}
	return c.trim(ctx)
}

// trim deletes the oldest rows once the table exceeds maxRows. It is a no-op
// unless the incremental counter shows the limit was crossed, so a normal Put
// costs one indexed insert and no aggregate query.
func (c *Cache) trim(ctx context.Context) error {
	if c.maxRows <= 0 {
		return nil
	}
	over := c.rows.Load() - int64(c.maxRows)
	if over <= 0 {
		return nil
	}
	if !c.trimMu.TryLock() {
		// Another writer is already trimming; it will observe the same excess.
		return nil
	}
	defer c.trimMu.Unlock()
	if over = c.rows.Load() - int64(c.maxRows); over <= 0 {
		return nil
	}
	c.trimRuns.Add(1)
	res, err := c.db.ExecContext(ctx, `
DELETE FROM parse_cache WHERE rowid IN (
  SELECT rowid FROM parse_cache ORDER BY parsed_at ASC, rowid ASC LIMIT ?
)`, over)
	if err != nil {
		return err
	}
	if n, rerr := res.RowsAffected(); rerr == nil {
		c.rows.Add(-n)
	} else {
		c.rows.Store(int64(c.maxRows))
	}
	return nil
}

// rowCount returns the tracked row count. It never queries the table.
func (c *Cache) rowCount() int64 { return c.rows.Load() }

// indexEntryCache bounds the engine's in-memory index entries. Entries are
// evicted least-recently-used first once max is reached, and entries older
// than ttl are dropped on access, so a long-lived process cannot accumulate one
// index per reviewed pull request forever.
//
// A count cap alone is not a memory bound: one entry can retain an entire
// repository, so the cache also enforces a byte budget on the sizes reported by
// Index.RetainedBytes.
//
// Entries are published before their build finishes, so an entry whose build is
// still running is never evicted and never counts toward the cap: evicting it
// would let a second caller start a duplicate build of the same repo@sha into
// the same directory. Only ready entries are reclaimed.
type indexEntryCache struct {
	mu       sync.Mutex
	max      int
	maxBytes int64
	ttl      time.Duration
	now      func() time.Time
	order    *list.List
	entries  map[string]*list.Element
	// ready counts the entries whose build has finished; bytes is the retained
	// size they account for.
	ready int
	bytes int64
}

// indexEntryRef is the value stored in one LRU slot.
type indexEntryRef struct {
	key     string
	entry   *indexEntry
	expires time.Time
	bytes   int64
	ready   bool
}

// newIndexEntryCache returns a bounded LRU with an optional TTL and byte
// budget. A max of zero or less falls back to defaultMaxContextEntries, a
// non-positive maxBytes disables the byte budget, and a non-positive ttl
// disables expiry.
func newIndexEntryCache(max int, maxBytes int64, ttl time.Duration) *indexEntryCache {
	if max <= 0 {
		max = defaultMaxContextEntries
	}
	return &indexEntryCache{
		max:      max,
		maxBytes: maxBytes,
		ttl:      ttl,
		now:      time.Now,
		order:    list.New(),
		entries:  map[string]*list.Element{},
	}
}

// load returns the entry for key and marks it most recently used. Expired
// entries are dropped and reported as missing, unless their build is still in
// flight: a waiter must keep sharing that build.
func (c *indexEntryCache) load(key string) (*indexEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	ref := el.Value.(*indexEntryRef)
	if !ref.ready && ref.entry != nil && ref.entry.isReady() {
		// The build finished without finish being called; account for it now
		// so eviction can reclaim it.
		c.markReadyLocked(ref)
	}
	if c.expired(ref) && ref.ready {
		c.removeLocked(el)
		return nil, false
	}
	c.order.MoveToFront(el)
	return ref.entry, true
}

// store inserts or replaces a pending entry. Pending entries are not evicted,
// so they do not count toward the cap until finish reports them ready.
func (c *indexEntryCache) store(key string, entry *indexEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		ref := el.Value.(*indexEntryRef)
		c.unmarkReadyLocked(ref)
		ref.entry = entry
		ref.expires = c.deadline()
		ref.bytes = 0
		ref.ready = false
		c.order.MoveToFront(el)
		c.markStoredLocked(ref)
		if c.oversizedLocked(ref.bytes) {
			c.removeLocked(el)
		}
		return
	}
	el := c.order.PushFront(&indexEntryRef{key: key, entry: entry, expires: c.deadline()})
	c.entries[key] = el
	ref := el.Value.(*indexEntryRef)
	c.markStoredLocked(ref)
	if c.oversizedLocked(ref.bytes) {
		c.removeLocked(el)
		return
	}
	c.evictLocked(key)
}

// markStoredLocked accounts for an entry that is already complete when it is
// stored (a hand-built entry, or one whose build finished before the store).
// Engine-built entries stay pending until finish reports them ready.
func (c *indexEntryCache) markStoredLocked(ref *indexEntryRef) {
	if !ref.entry.isReady() {
		return
	}
	ref.bytes = ref.entry.ix.RetainedBytes()
	c.markReadyLocked(ref)
}

// finish records the retained size of a completed build and evicts entries
// until the count and byte budgets hold. The key that just finished is kept:
// evicting it would immediately rebuild an index that was just paid for. The
// one exception is an entry that alone exceeds the byte budget: keeping it
// would pin retainedBytes above maxBytes for as long as it lives, and evicting
// every other entry would not fix that, so it is not cached at all.
func (c *indexEntryCache) finish(key string, entry *indexEntry, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return
	}
	ref := el.Value.(*indexEntryRef)
	if ref.entry != entry {
		// A newer entry for the same key replaced this one.
		return
	}
	c.unmarkReadyLocked(ref)
	if c.oversizedLocked(bytes) {
		c.removeLocked(el)
		return
	}
	ref.bytes = bytes
	c.markReadyLocked(ref)
	c.evictLocked(key)
}

// oversizedLocked reports whether a single entry is larger than the whole byte
// budget, in which case it can never be retained.
func (c *indexEntryCache) oversizedLocked(bytes int64) bool {
	return c.maxBytes > 0 && bytes > c.maxBytes
}

// deleteIf drops key only when it still maps to entry. A build that failed must
// not delete the entry a later build installed for the same key.
func (c *indexEntryCache) deleteIf(key string, entry *indexEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		return
	}
	if el.Value.(*indexEntryRef).entry != entry {
		return
	}
	c.removeLocked(el)
}

// delete drops one key.
func (c *indexEntryCache) delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[key]; ok {
		c.removeLocked(el)
	}
}

// sweep drops every expired entry whose build has finished and returns how many
// were removed.
func (c *indexEntryCache) sweep() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ttl <= 0 {
		return 0
	}
	removed := 0
	for el := c.order.Back(); el != nil; {
		prev := el.Prev()
		ref := el.Value.(*indexEntryRef)
		if ref.ready && c.expired(ref) {
			c.removeLocked(el)
			removed++
		}
		el = prev
	}
	return removed
}

// len returns the number of live entries without dropping expired ones.
func (c *indexEntryCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// readyLen returns the number of entries that count toward the entry cap.
func (c *indexEntryCache) readyLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ready
}

// retainedBytes returns the bytes accounted for by ready entries.
func (c *indexEntryCache) retainedBytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}

func (c *indexEntryCache) deadline() time.Time {
	if c.ttl <= 0 {
		return time.Time{}
	}
	return c.now().Add(c.ttl)
}

func (c *indexEntryCache) expired(ref *indexEntryRef) bool {
	return !ref.expires.IsZero() && !c.now().Before(ref.expires)
}

func (c *indexEntryCache) markReadyLocked(ref *indexEntryRef) {
	if ref.ready {
		return
	}
	ref.ready = true
	c.ready++
	c.bytes += ref.bytes
}

func (c *indexEntryCache) unmarkReadyLocked(ref *indexEntryRef) {
	if !ref.ready {
		return
	}
	ref.ready = false
	c.ready--
	c.bytes -= ref.bytes
}

func (c *indexEntryCache) removeLocked(el *list.Element) {
	ref := el.Value.(*indexEntryRef)
	c.unmarkReadyLocked(ref)
	delete(c.entries, ref.key)
	c.order.Remove(el)
}

// evictLocked reclaims least-recently-used ready entries until both budgets
// hold. keep is never evicted, and an in-flight build is skipped rather than
// dropped; the next finish retries.
func (c *indexEntryCache) evictLocked(keep string) {
	for c.ready > c.max || (c.maxBytes > 0 && c.bytes > c.maxBytes) {
		victim := c.oldestReadyLocked(keep)
		if victim == nil {
			return
		}
		c.removeLocked(victim)
	}
}

func (c *indexEntryCache) oldestReadyLocked(keep string) *list.Element {
	for el := c.order.Back(); el != nil; el = el.Prev() {
		ref := el.Value.(*indexEntryRef)
		if !ref.ready || ref.key == keep {
			continue
		}
		return el
	}
	return nil
}
