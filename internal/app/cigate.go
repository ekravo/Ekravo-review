package app

import (
	"sync"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
)

// ciCacheTTL bounds how long one head SHA's CI verdict is reused. The gate
// exists so a single merge decision never asks GitHub twice for the same SHA,
// and so the handful of merge decisions the bot makes per minute cannot burn
// the REST budget on the same commit. It is short on purpose: CI can flip from
// pending to green within a minute and the next decision must see that.
const ciCacheTTL = 60 * time.Second

// ciGate memoises each head SHA's CI verdict for the duration of a merge
// decision. It is safe for concurrent use.
type ciGate struct {
	mu      sync.Mutex
	now     func() time.Time
	ttl     time.Duration
	entries map[string]ciEntry
}

type ciEntry struct {
	status  githubx.CIStatus
	expires time.Time
}

func newCIGate(ttl time.Duration) *ciGate {
	if ttl <= 0 {
		ttl = ciCacheTTL
	}
	return &ciGate{now: time.Now, ttl: ttl, entries: map[string]ciEntry{}}
}

// get returns the cached verdict for key when it has not expired.
func (g *ciGate) get(key string) (githubx.CIStatus, bool) {
	if g == nil || key == "" {
		return githubx.CIStatus{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.entries[key]
	if !ok {
		return githubx.CIStatus{}, false
	}
	if !g.now().Before(e.expires) {
		delete(g.entries, key)
		return githubx.CIStatus{}, false
	}
	return e.status, true
}

// put records the verdict for key, replacing any stale entry.
func (g *ciGate) put(key string, status githubx.CIStatus) {
	if g == nil || key == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	// Expired entries are dropped on every write so the map cannot grow without
	// bound: it only ever holds the SHAs of recent merge decisions.
	for k, e := range g.entries {
		if !now.Before(e.expires) {
			delete(g.entries, k)
		}
	}
	g.entries[key] = ciEntry{status: status, expires: now.Add(g.ttl)}
}

// len reports the number of live entries. Test seam.
func (g *ciGate) len() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.entries)
}
