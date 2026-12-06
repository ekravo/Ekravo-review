package queue

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testPool() *Pool {
	return New(1, 10, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// submit is the test shorthand for SubmitUnique: it reports whether the job
// was accepted.
func submit(p *Pool, key string, job Job) bool {
	return p.SubmitUnique(key, job) == nil
}

func TestSingleFlightPerKey(t *testing.T) {
	p := testPool()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)

	var runs atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	job := func(context.Context) {
		runs.Add(1)
		close(started)
		<-release
	}

	if !submit(p, "repo#1", job) {
		t.Fatal("first submit rejected")
	}
	<-started

	if submit(p, "repo#1", job) {
		t.Fatal("duplicate key should be rejected while running")
	}
	if !submit(p, "repo#2", func(context.Context) {}) {
		t.Fatal("different key should be accepted")
	}

	close(release)

	deadline := time.Now().Add(2 * time.Second)
	for p.Inflight() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("inflight not cleared: %d", p.Inflight())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if runs.Load() != 1 {
		t.Fatalf("runs = %d, want 1", runs.Load())
	}
	p.Shutdown(context.Background())
}

func TestQueueFullIsRejectedWithoutBlocking(t *testing.T) {
	p := New(1, 1, slog.New(slog.NewTextHandler(io.Discard, nil)))
	// Not started: one job fills the buffer, the next is rejected.
	block := make(chan struct{})
	defer close(block)

	if !submit(p, "a", func(context.Context) {}) {
		t.Fatal("first submit rejected")
	}
	if submit(p, "b", func(context.Context) {}) {
		t.Fatal("full queue should reject")
	}
}

func TestShutdownRunsQueuedJobs(t *testing.T) {
	p := testPool()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)

	var ran atomic.Int32
	for _, key := range []string{"a", "b", "c"} {
		if !submit(p, key, func(context.Context) { ran.Add(1) }) {
			t.Fatalf("submit %s rejected", key)
		}
	}
	p.Shutdown(context.Background())

	if ran.Load() != 3 {
		t.Fatalf("ran = %d, want 3", ran.Load())
	}
}

func waitInflightZero(t *testing.T, p *Pool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for p.Inflight() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("inflight not cleared: %d", p.Inflight())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestJoinDuringRunRerunsLatestJob(t *testing.T) {
	p := testPool()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)

	var mu sync.Mutex
	var order []string
	started := make(chan struct{})
	release := make(chan struct{})
	first := func(context.Context) {
		mu.Lock()
		order = append(order, "first")
		mu.Unlock()
		close(started)
		<-release
	}

	if !submit(p, "repo#1", first) {
		t.Fatal("first submit rejected")
	}
	<-started

	for _, sha := range []string{"old", "new"} {
		sha := sha
		if err := p.SubmitOrJoin("repo#1", func(context.Context) {
			mu.Lock()
			order = append(order, sha)
			mu.Unlock()
		}); err != nil {
			t.Fatalf("join while running rejected: %v", err)
		}
	}
	close(release)

	waitInflightZero(t, p)
	p.Shutdown(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(order) != 2 || order[0] != "first" || order[1] != "new" {
		t.Fatalf("runs = %v, want [first new]: joins must collapse to one rerun with the latest job", order)
	}
}

func TestSubmitUniqueRejectsDuplicateWithoutCoalescing(t *testing.T) {
	p := testPool()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)

	var ran atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	if !submit(p, "repo#1#learn", func(context.Context) {
		close(started)
		<-release
		ran.Add(1)
	}) {
		t.Fatal("first submit rejected")
	}
	<-started

	// A duplicate non-idempotent job is reported to the caller instead of
	// being coalesced away, so nothing is lost silently.
	if err := p.SubmitUnique("repo#1#learn", func(context.Context) { ran.Add(1) }); !errors.Is(err, ErrBusy) {
		t.Fatalf("SubmitUnique on a busy key = %v, want ErrBusy", err)
	}
	if err := p.SubmitUnique("repo#2#learn", func(context.Context) { ran.Add(1) }); err != nil {
		t.Fatalf("SubmitUnique on a free key = %v, want nil", err)
	}
	close(release)
	waitInflightZero(t, p)

	if got := ran.Load(); got != 2 {
		t.Fatalf("runs = %d, want 2: the rejected duplicate must not run and the other key must", got)
	}
	p.Shutdown(context.Background())
}

func TestJoinKeepsKeyInflightUntilPendingDone(t *testing.T) {
	p := testPool()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)

	started := make(chan struct{})
	release := make(chan struct{})
	if !submit(p, "repo#1", func(context.Context) {
		close(started)
		<-release
	}) {
		t.Fatal("first submit rejected")
	}
	<-started

	pendingRan := make(chan struct{})
	if err := p.SubmitOrJoin("repo#1", func(context.Context) { close(pendingRan) }); err != nil {
		t.Fatalf("join rejected: %v", err)
	}
	if submit(p, "repo#1", func(context.Context) {}) {
		t.Fatal("Submit must still report busy while a pending job exists")
	}
	close(release)

	select {
	case <-pendingRan:
	case <-time.After(2 * time.Second):
		t.Fatal("pending job never ran")
	}
	waitInflightZero(t, p)
	p.Shutdown(context.Background())
}

func TestJoinAfterRerunStartedRunsAgain(t *testing.T) {
	p := testPool()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	if !submit(p, "repo#1", func(context.Context) {
		close(firstStarted)
		<-releaseFirst
	}) {
		t.Fatal("first submit rejected")
	}
	<-firstStarted

	secondStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	var thirdRan atomic.Int32
	if err := p.SubmitOrJoin("repo#1", func(context.Context) {
		close(secondStarted)
		<-releaseSecond
	}); err != nil {
		t.Fatalf("join rejected: %v", err)
	}
	close(releaseFirst)
	<-secondStarted

	// A push during the rerun must schedule yet another run.
	if err := p.SubmitOrJoin("repo#1", func(context.Context) { thirdRan.Add(1) }); err != nil {
		t.Fatalf("join during rerun rejected: %v", err)
	}
	close(releaseSecond)

	waitInflightZero(t, p)
	p.Shutdown(context.Background())
	if thirdRan.Load() != 1 {
		t.Fatalf("third run = %d, want 1", thirdRan.Load())
	}
}

func TestHotKeyCannotStarveAnotherKey(t *testing.T) {
	p := testPool()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)

	var mu sync.Mutex
	var order []string
	record := func(name string) {
		mu.Lock()
		order = append(order, name)
		mu.Unlock()
	}

	hotStarted := make(chan struct{})
	releaseHot := make(chan struct{})
	if !submit(p, "hot", func(context.Context) {
		record("hot-1")
		close(hotStarted)
		<-releaseHot
	}) {
		t.Fatal("hot submit rejected")
	}
	<-hotStarted

	// A second key arrives while the hot key is running.
	coldRan := make(chan struct{})
	if !submit(p, "cold", func(context.Context) {
		record("cold")
		close(coldRan)
	}) {
		t.Fatal("cold submit rejected")
	}

	// The hot key is pushed again mid-run: the pattern that used to make the
	// worker rerun it back-to-back forever.
	if err := p.SubmitOrJoin("hot", func(context.Context) { record("hot-2") }); err != nil {
		t.Fatalf("hot join rejected: %v", err)
	}

	close(releaseHot)

	select {
	case <-coldRan:
	case <-time.After(2 * time.Second):
		t.Fatal("cold key starved by the hot key")
	}
	waitInflightZero(t, p)
	p.Shutdown(context.Background())

	mu.Lock()
	defer mu.Unlock()
	// The acceptance criterion is "a hot key cannot starve another key", not
	// an exact scheduler order. Assert that the cold key ran before the
	// joined hot rerun; a legitimate scheduler change may reorder the rest.
	index := map[string]int{}
	for i, name := range order {
		index[name] = i
	}
	cold, okCold := index["cold"]
	hot2, okHot2 := index["hot-2"]
	if !okCold || !okHot2 {
		t.Fatalf("order = %v, want both cold and hot-2 to run", order)
	}
	if cold > hot2 {
		t.Fatalf("order = %v, want cold to run before the joined hot-2 run", order)
	}
	if len(order) != 3 {
		t.Fatalf("order = %v, want exactly three runs", order)
	}
}

func TestSustainedHotKeyDoesNotStarveOtherKeys(t *testing.T) {
	// One worker makes starvation obvious: the hot key is the only competitor.
	p := New(1, 64, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)

	// Hold the worker on the hot key while the cold keys are queued, so the
	// bounded flood below cannot fill the queue before they are accepted.
	hotStarted := make(chan struct{})
	releaseHot := make(chan struct{})
	if !submit(p, "hot", func(context.Context) {
		close(hotStarted)
		<-releaseHot
	}) {
		t.Fatal("hot submit rejected")
	}
	<-hotStarted

	const coldKeys = 5
	done := make(chan string, coldKeys)
	for i := 0; i < coldKeys; i++ {
		key := "cold-" + strconv.Itoa(i)
		if !submit(p, key, func(context.Context) { done <- key }) {
			t.Fatalf("submit %s rejected", key)
		}
	}

	// A bounded flood replaces the old 100us feeder throttle: enough hot
	// submissions to keep the key continuously joined, with no wall-clock
	// sleep and no dependence on scheduler speed. ErrFull is fine because the
	// queue is already saturated.
	var feeder sync.WaitGroup
	feeder.Add(1)
	go func() {
		defer feeder.Done()
		for i := 0; i < 500; i++ {
			_ = p.SubmitOrJoin("hot", func(context.Context) {})
		}
	}()
	feeder.Wait()
	close(releaseHot)

	served := map[string]bool{}
	deadline := time.After(5 * time.Second)
	for len(served) < coldKeys {
		select {
		case key := <-done:
			served[key] = true
		case <-deadline:
			t.Fatalf("cold keys starved under hot-key load; served %v", served)
		}
	}

	waitInflightZero(t, p)
	p.Shutdown(context.Background())
}

func TestShutdownDrainsQueuedAndJoinedJobs(t *testing.T) {
	p := New(2, 16, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)

	var ran atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	if !submit(p, "a", func(context.Context) {
		close(started)
		<-release
		ran.Add(1)
	}) {
		t.Fatal("first submit rejected")
	}
	<-started

	// One joined job for the running key plus two queued keys: Shutdown must
	// run all three instead of dropping the tail of the queue.
	if err := p.SubmitOrJoin("a", func(context.Context) { ran.Add(1) }); err != nil {
		t.Fatalf("join rejected: %v", err)
	}
	for _, key := range []string{"b", "c"} {
		if !submit(p, key, func(context.Context) { ran.Add(1) }) {
			t.Fatalf("submit %s rejected", key)
		}
	}
	close(release)

	p.Shutdown(context.Background())

	if got := ran.Load(); got != 4 {
		t.Fatalf("ran = %d, want 4: shutdown must drain queued and joined jobs", got)
	}
	if n := p.Inflight(); n != 0 {
		t.Fatalf("inflight = %d after drain, want 0", n)
	}
}

// syncBuffer is a concurrency-safe io.Writer for capturing slog output.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestShutdownBoundedWhenAJobHangs(t *testing.T) {
	logs := &syncBuffer{}
	p := New(1, 8, slog.New(slog.NewTextHandler(logs, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)

	block := make(chan struct{})
	started := make(chan struct{})
	if !submit(p, "stuck", func(context.Context) {
		close(started)
		<-block
	}) {
		t.Fatal("submit rejected")
	}
	<-started

	joinedRan := make(chan struct{})
	if err := p.SubmitOrJoin("stuck", func(context.Context) { close(joinedRan) }); err != nil {
		t.Fatalf("join rejected: %v", err)
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer waitCancel()
	start := time.Now()
	if err := p.Shutdown(waitCtx); !errors.Is(err, ErrShutdownIncomplete) {
		t.Fatalf("Shutdown = %v, want ErrShutdownIncomplete", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Shutdown blocked for %v; the graceful drain must be bounded by ctx", elapsed)
	}

	if !strings.Contains(logs.String(), "shutdown timed out") {
		t.Fatalf("shutdown timeout was silent; logs = %q", logs.String())
	}
	if n := p.Inflight(); n == 0 {
		t.Fatal("pending work should still be reported after a bounded shutdown wait")
	}
	if err := p.SubmitOrJoin("late", func(context.Context) {}); !errors.Is(err, ErrClosed) {
		t.Fatalf("submit after shutdown = %v, want ErrClosed", err)
	}

	// Releasing the stuck job lets the worker drain the joined job, so the
	// bounded wait only gives up, it never discards queued work.
	close(block)
	select {
	case <-joinedRan:
	case <-time.After(2 * time.Second):
		t.Fatal("joined job never ran after the stuck job finished")
	}
	waitInflightZero(t, p)
}

func TestSecondShutdownWaitsOnSameDrain(t *testing.T) {
	p := New(1, 4, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Start(ctx)

	block := make(chan struct{})
	started := make(chan struct{})
	if !submit(p, "stuck", func(context.Context) {
		close(started)
		<-block
	}) {
		t.Fatal("submit rejected")
	}
	<-started

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer shortCancel()
	if err := p.Shutdown(shortCtx); !errors.Is(err, ErrShutdownIncomplete) {
		t.Fatalf("first Shutdown = %v, want ErrShutdownIncomplete", err)
	}

	// A second Shutdown must join the drain that is already in progress instead
	// of returning instantly, otherwise a later caller cannot tell whether the
	// workers are still using their dependencies.
	second := make(chan error, 1)
	go func() { second <- p.Shutdown(context.Background()) }()
	select {
	case err := <-second:
		t.Fatalf("second Shutdown returned before the drain completed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(block)
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("second Shutdown after the drain = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second Shutdown never returned after the drain completed")
	}
}

func TestConcurrentSubmitShutdownNeverPanics(t *testing.T) {
	for round := 0; round < 20; round++ {
		p := New(2, 4, slog.New(slog.NewTextHandler(io.Discard, nil)))
		ctx, cancel := context.WithCancel(context.Background())
		p.Start(ctx)

		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				for i := 0; i < 50; i++ {
					key := "repo#" + strconv.Itoa((g+i)%3)
					job := func(context.Context) {}
					if i%2 == 0 {
						submit(p, key, job) // false is fine: busy or closed
						continue
					}
					err := p.SubmitOrJoin(key, job)
					if err != nil && !errors.Is(err, ErrClosed) && !errors.Is(err, ErrFull) {
						t.Errorf("unexpected submit error: %v", err)
					}
				}
			}(g)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Millisecond)
			p.Shutdown(context.Background())
		}()
		wg.Wait()
		cancel()
	}
}
