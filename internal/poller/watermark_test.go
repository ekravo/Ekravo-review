package poller

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
)

// newPollingFixture serves a fixed comment list (the pointer is dereferenced on
// every request, so tests can simulate an edit) and records executed commands.
func newPollingFixture(t *testing.T, comments *[]githubx.IssueComment) (*Poller, *[]string) {
	t.Helper()
	cmds := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/issues/comments") {
			_ = json.NewEncoder(w).Encode(*comments)
			return
		}
		_ = json.NewEncoder(w).Encode([]githubx.PullRequest{})
	}))
	t.Cleanup(srv.Close)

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
		func(_ context.Context, _ string, _ int, command string, _ Sender) {
			*cmds = append(*cmds, command)
		})
	return p, cmds
}

func reviewComment(id int64, login string, at time.Time) githubx.IssueComment {
	c := githubx.IssueComment{
		ID:        id,
		Body:      "@ekravo-review review",
		IssueURL:  "https://api.github.com/repos/o/r/issues/7",
		CreatedAt: at,
		UpdatedAt: at,
	}
	c.User.Login = login
	return c
}

func TestWatermarkSurvivesRestart(t *testing.T) {
	now := time.Now().UTC()
	comments := []githubx.IssueComment{reviewComment(42, "alice", now)}

	statePath := filepath.Join(t.TempDir(), "state", "poller-watermark.json")

	p1, cmds1 := newPollingFixture(t, &comments)
	p1.SetWatermarkFile(statePath)

	ctx := context.Background()
	p1.cycle(ctx) // first pass only records the watermark
	p1.cycle(ctx) // second pass executes the command
	if len(*cmds1) != 1 {
		t.Fatalf("first run commands = %v, want one review", *cmds1)
	}

	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("watermark file was not written: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("watermark mode = %o, want 600", perm)
	}
	entries, err := os.ReadDir(filepath.Dir(statePath))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != filepath.Base(statePath) {
			t.Errorf("temporary file %q left behind", e.Name())
		}
	}

	// A fresh process restores the watermark and the dedupe set before its
	// first cycle, so it neither replays the old command nor scans history.
	p2, cmds2 := newPollingFixture(t, &comments)
	p2.SetWatermarkFile(statePath)

	p2.mu.Lock()
	wm, hasWatermark := p2.watermarks["o/r"]
	_, hasSeen := p2.seen[seenKey("o/r", 42)]
	p2.mu.Unlock()
	if !hasWatermark || wm.IsZero() {
		t.Fatalf("watermark not restored, got %v (present=%v)", wm, hasWatermark)
	}
	if !hasSeen {
		t.Error("seen comment ID was not restored from disk")
	}

	p2.cycle(ctx)
	if len(*cmds2) != 0 {
		t.Fatalf("restart replayed commands: %v", *cmds2)
	}
}

func TestEditedCommentDoesNotReplay(t *testing.T) {
	now := time.Now().UTC()
	comments := []githubx.IssueComment{reviewComment(42, "alice", now)}

	p, cmds := newPollingFixture(t, &comments)
	p.SetWatermarkFile(filepath.Join(t.TempDir(), "poller-watermark.json"))

	ctx := context.Background()
	p.cycle(ctx) // seed watermark
	p.cycle(ctx) // execute "review"
	if len(*cmds) != 1 || (*cmds)[0] != "review" {
		t.Fatalf("commands = %v, want one review", *cmds)
	}

	// The author edits the comment: new body, new updated_at. GitHub returns it
	// from the `since` query again; the ID-based dedupe must suppress it.
	comments[0].Body = "@ekravo-review learn use-tabs"
	comments[0].UpdatedAt = now.Add(time.Hour)
	p.cycle(ctx)

	if len(*cmds) != 1 {
		t.Fatalf("edited comment replayed: %v", *cmds)
	}
}

func TestSeenPruningIsOneGlobalPass(t *testing.T) {
	p := New(&config.Config{GitHub: config.GitHub{IgnoreRepos: map[string]struct{}{}}},
		nil, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)

	now := time.Now().UTC()
	p.seen[seenKey("o/r", 1)] = now
	p.seen[seenKey("o/r", 2)] = now.Add(-2 * seenRetention)
	p.seen[seenKey("o/other", 3)] = now.Add(-2 * seenRetention)

	p.pruneSeen(now)

	if _, ok := p.seen[seenKey("o/r", 1)]; !ok {
		t.Error("recent entry for o/r was pruned")
	}
	if _, ok := p.seen[seenKey("o/r", 2)]; ok {
		t.Error("stale entry for o/r was not pruned")
	}
	// Retention is global: one cutoff for every repository, no per-repo prefix
	// scan.
	if _, ok := p.seen[seenKey("o/other", 3)]; ok {
		t.Error("stale entry for another repository was not pruned")
	}
}

func TestSaveWatermarkIsRaceFreeAndAtomic(t *testing.T) {
	p, _ := newPollingFixture(t, &[]githubx.IssueComment{})
	path := filepath.Join(t.TempDir(), "poller-watermark.json")
	p.SetWatermarkFile(path)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				p.setWatermark("o/r", time.Now().UTC())
				p.mu.Lock()
				p.seen[seenKey("o/r", int64(i))] = time.Now().UTC()
				p.mu.Unlock()
				p.saveWatermark()
			}
		}(i)
	}
	wg.Wait()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("watermark file missing: %v", err)
	}
	var state watermarkState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("watermark file is not valid JSON: %v", err)
	}
	if _, ok := state.Watermarks["o/r"]; !ok {
		t.Errorf("watermark for o/r missing from persisted state: %+v", state)
	}
}

func TestSetWatermarkFileEmptyDisablesPersistence(t *testing.T) {
	p, _ := newPollingFixture(t, &[]githubx.IssueComment{})
	p.SetWatermarkFile("")
	p.setWatermark("o/r", time.Now().UTC())

	p.mu.Lock()
	path := p.watermarkIO
	p.mu.Unlock()
	if path != "" {
		t.Fatalf("watermarkIO = %q, want empty", path)
	}
}

// readWatermarkState decodes the persisted poller state.
func readWatermarkState(t *testing.T, path string) watermarkState {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read watermark: %v", err)
	}
	var state watermarkState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("decode watermark: %v", err)
	}
	return state
}

// TestCycleFlushesWatermarkOnceAcrossRepos pins the once-per-cycle flush: a
// cycle over N repositories must rewrite the state file once, not once per
// repository. Persisting per repo rewrote every dedupe entry (up to 50k) plus
// an fsync for each watched repository on every poll.
func TestCycleFlushesWatermarkOnceAcrossRepos(t *testing.T) {
	comments := []githubx.IssueComment{}
	p, _ := newPollingFixture(t, &comments)
	p.cfg.GitHub.Repos = []string{"o/a", "o/b", "o/c"}
	path := filepath.Join(t.TempDir(), "poller-watermark.json")
	p.SetWatermarkFile(path)

	ctx := context.Background()
	if got := p.writeCount(); got != 0 {
		t.Fatalf("writes before the first cycle = %d, want 0", got)
	}

	p.cycle(ctx) // first pass only seeds a watermark per repository
	if got := p.writeCount(); got != 1 {
		t.Fatalf("writes after first cycle = %d, want 1", got)
	}
	p.cycle(ctx) // scan, prune and flush
	if got := p.writeCount(); got != 2 {
		t.Fatalf("writes after second cycle = %d, want 2 (one per cycle, not one per repo)", got)
	}

	// The single write must carry every repository's watermark.
	state := readWatermarkState(t, path)
	for _, repo := range p.cfg.GitHub.Repos {
		if _, ok := state.Watermarks[repo]; !ok {
			t.Errorf("watermark for %q missing from the persisted state: %+v", repo, state.Watermarks)
		}
	}
}

// TestCyclePersistsPruningInTheSameWrite checks the flush runs after the
// global prune pass, so evicted dedupe entries leave the file in the cycle that
// evicted them instead of one cycle later. The stale entry belongs to a
// repository that is not polled, which also proves the retention pass is
// global rather than per repository.
func TestCyclePersistsPruningInTheSameWrite(t *testing.T) {
	now := time.Now().UTC()
	comments := []githubx.IssueComment{reviewComment(42, "alice", now)}
	p, _ := newPollingFixture(t, &comments)
	path := filepath.Join(t.TempDir(), "poller-watermark.json")
	p.SetWatermarkFile(path)

	ctx := context.Background()
	p.cycle(ctx) // seed the watermark
	p.cycle(ctx) // execute the command

	stale := seenKey("o/unwatched", 7)
	p.mu.Lock()
	p.seen[stale] = now.Add(-2 * seenRetention)
	p.mu.Unlock()

	writes := p.writeCount()
	p.cycle(ctx)
	if got := p.writeCount(); got != writes+1 {
		t.Fatalf("cycle wrote %d times, want 1", got-writes)
	}
	state := readWatermarkState(t, path)
	if _, ok := state.Seen[stale]; ok {
		t.Error("pruned dedupe entry was not removed by the same cycle's flush")
	}
	if _, ok := state.Seen[seenKey("o/r", 42)]; !ok {
		t.Error("live dedupe entry missing from the persisted state")
	}
}

// TestPruneSeenCapEvictsInOnePass guards the hard-cap eviction. The previous
// implementation re-scanned the whole set for every evicted key (O(n*k) with
// the mutex held); this test fills the set past maxSeenEntries and asserts the
// oldest entries are dropped by a single collect-and-sort pass that finishes
// well inside a bound the quadratic version could not meet.
func TestPruneSeenCapEvictsInOnePass(t *testing.T) {
	p := New(&config.Config{GitHub: config.GitHub{IgnoreRepos: map[string]struct{}{}}},
		nil, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)

	const extra = 5_000
	now := time.Now().UTC()
	base := now.Add(-time.Hour)
	total := maxSeenEntries + extra

	p.mu.Lock()
	p.seen = make(map[string]time.Time, total)
	for i := 0; i < total; i++ {
		// Ascending timestamps: the first `extra` entries are the oldest.
		p.seen[seenKey("o/r", int64(i))] = base.Add(time.Duration(i) * time.Millisecond)
	}
	p.mu.Unlock()

	start := time.Now()
	p.pruneSeen(now)
	elapsed := time.Since(start)

	p.mu.Lock()
	got := len(p.seen)
	p.mu.Unlock()
	if got != maxSeenEntries {
		t.Fatalf("seen size = %d, want %d", got, maxSeenEntries)
	}
	p.mu.Lock()
	_, keptOldest := p.seen[seenKey("o/r", int64(extra))]
	_, keptNewest := p.seen[seenKey("o/r", int64(total-1))]
	_, dropped := p.seen[seenKey("o/r", 0)]
	p.mu.Unlock()
	if dropped {
		t.Error("the oldest entry survived eviction")
	}
	if !keptOldest || !keptNewest {
		t.Error("eviction dropped entries newer than the evicted window")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("pruneSeen over %d entries took %s; the cap must be enforced in one pass", total, elapsed)
	}
}

// BenchmarkPruneSeenCap measures the single-pass eviction at the production cap.
func BenchmarkPruneSeenCap(b *testing.B) {
	p := New(&config.Config{GitHub: config.GitHub{IgnoreRepos: map[string]struct{}{}}},
		nil, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)
	now := time.Now().UTC()
	base := now.Add(-time.Hour)
	for i := 0; i < maxSeenEntries+1_000; i++ {
		p.seen[seenKey("o/r", int64(i))] = base.Add(time.Duration(i) * time.Millisecond)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		for j := 0; j < 1_000; j++ {
			p.seen[seenKey("o/r", int64(maxSeenEntries+j))] = now.Add(time.Duration(j) * time.Millisecond)
		}
		b.StartTimer()
		p.pruneSeen(now)
	}
}
