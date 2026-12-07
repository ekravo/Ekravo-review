// Package queue provides a bounded worker pool that runs at most one job per
// key at a time, so a burst of webhooks for one PR cannot review it twice.
//
// Scheduling is fair. Keys are served from a single FIFO of keys that holds at
// most one entry per key, and a key whose job finished while another delivery
// was already waiting is pushed to the back of that FIFO instead of being
// rerun immediately. A hot key therefore cannot monopolise a worker and starve
// the other keys.
package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
)

// ErrFull means the bounded queue has no room for another job. Callers can use
// it to reject the webhook delivery so GitHub retries instead of losing work.
var ErrFull = errors.New("review queue is full")

// ErrClosed means shutdown has started; no new work is accepted.
var ErrClosed = errors.New("review queue is closed")

// ErrBusy means the same key is already queued or running. Submit reports it
// as a false return; SubmitUnique returns it so the caller can tell the user
// their work was not accepted instead of losing it silently.
var ErrBusy = errors.New("job already queued")

// ErrShutdownIncomplete means the bounded graceful drain expired before every
// worker exited. Jobs may still be running, so the caller must not release
// resources those jobs depend on (the store, the context cache).
var ErrShutdownIncomplete = errors.New("queue shutdown did not drain")

// Job is a unit of work.
type Job func(ctx context.Context)

// Pool is a fixed-size worker pool.
type Pool struct {
	log      *slog.Logger
	capacity int
	workers  int

	mu       sync.Mutex
	cond     *sync.Cond
	ready    []string            // FIFO of keys with a queued job; one entry per key
	readySet map[string]struct{} // keys currently present in ready
	pending  map[string]Job      // job waiting to run for a key (queued or joined mid-run)
	inflight map[string]struct{} // keys queued or running
	closed   bool

	shutdownOnce sync.Once
	done         chan struct{} // closed once every worker exited
	wg           sync.WaitGroup
}

// New creates a pool. Start must be called before Submit has any effect.
func New(workers, capacity int, log *slog.Logger) *Pool {
	if workers < 1 {
		workers = 1
	}
	if capacity < 1 {
		capacity = 1
	}
	if log == nil {
		log = slog.Default()
	}
	p := &Pool{
		log:      log,
		capacity: capacity,
		workers:  workers,
		readySet: map[string]struct{}{},
		pending:  map[string]Job{},
		inflight: map[string]struct{}{},
		done:     make(chan struct{}),
	}
	p.cond = sync.NewCond(&p.mu)
	return p
}

// Start launches the workers. They stop once the pool is shut down and drained.
func (p *Pool) Start(ctx context.Context) {
	for i := 0; i < p.workers; i++ {
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			for {
				key, job, ok := p.next()
				if !ok {
					return
				}
				p.runOnce(ctx, key, job)
				p.finish(key)
			}
		}()
	}
}

// next blocks until a job is available. It reports false once the pool is
// closed and the ready FIFO is empty, which is what lets Shutdown drain the
// queued work instead of dropping it.
func (p *Pool) next() (string, Job, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if len(p.ready) > 0 {
			key := p.ready[0]
			p.ready[0] = ""
			p.ready = p.ready[1:]
			delete(p.readySet, key)
			job := p.pending[key]
			delete(p.pending, key)
			return key, job, true
		}
		if p.closed {
			return "", nil, false
		}
		p.cond.Wait()
	}
}

// finish releases a key after its job ran. A delivery that arrived mid-run is
// requeued at the back of the FIFO so a hot key yields to the other keys
// instead of being rerun back-to-back by the same worker.
func (p *Pool) finish(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, joined := p.pending[key]; joined {
		p.pushLocked(key)
		return
	}
	delete(p.inflight, key)
}

// pushLocked appends a key to the ready FIFO. The caller must hold p.mu.
func (p *Pool) pushLocked(key string) {
	if _, ok := p.readySet[key]; ok {
		return
	}
	p.readySet[key] = struct{}{}
	p.ready = append(p.ready, key)
	p.cond.Signal()
}

func (p *Pool) runOnce(ctx context.Context, key string, job Job) {
	defer func() {
		if r := recover(); r != nil {
			p.log.Error("job panicked", "key", key, "panic", r)
		}
	}()
	job(ctx)
}

// SubmitUnique enqueues a job and reports ErrBusy when the key is already
// queued or running. Unlike SubmitOrJoin it never coalesces, so the caller can
// reject a duplicate non-idempotent job (a bot command) with a visible reply
// instead of silently dropping it. It never blocks.
func (p *Pool) SubmitUnique(key string, job Job) error {
	return p.enqueue(key, job, false)
}

// SubmitOrJoin enqueues a job and treats an already-queued key as accepted by
// coalescing: the latest job is kept pending and runs once the current job for
// that key finishes, so a push arriving mid-review is never lost. Only a full
// or closed queue is an error, which lets the HTTP layer return 503 so GitHub
// redelivers.
func (p *Pool) SubmitOrJoin(key string, job Job) error {
	return p.enqueue(key, job, true)
}

func (p *Pool) enqueue(key string, job Job, join bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	if _, busy := p.inflight[key]; busy {
		if join {
			// Coalesce to the latest delivery. When the key is already queued
			// the existing FIFO entry is reused; when it is running, finish
			// pushes it back to the tail once the run completes.
			p.pending[key] = job
			return nil
		}
		return ErrBusy
	}
	// capacity bounds the queued (not yet started) jobs, matching the previous
	// buffered-channel semantics: a running job does not consume a slot.
	if len(p.ready) >= p.capacity {
		p.log.Warn("queue full, rejecting job", "key", key)
		return ErrFull
	}
	p.inflight[key] = struct{}{}
	p.pending[key] = job
	p.pushLocked(key)
	return nil
}

// Busy reports whether key has a job queued or running. Callers use it to
// refuse a duplicate request for the same work with a visible 409 instead of
// silently coalescing it.
func (p *Pool) Busy(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, busy := p.inflight[key]
	return busy
}

// Inflight reports how many keys are queued or running.
func (p *Pool) Inflight() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.inflight)
}

// Shutdown stops accepting jobs and drains the queue. Pending jobs are never
// dropped silently: workers keep running queued and joined jobs until the FIFO
// is empty, and only then exit.
//
// We chose a bounded graceful drain over persisting jobs for the next start:
// the pool has no storage dependency, the work is re-derivable (the HTTP layer
// rejects deliveries with 503 before shutdown so GitHub redelivers), and a
// bounded wait keeps shutdown latency predictable. If ctx expires first,
// Shutdown returns ErrShutdownIncomplete and logs a warning with the number of
// jobs still pending; those jobs keep running on their workers, so the caller
// must keep their dependencies (store, caches) open.
//
// The drain itself is tracked once: a second Shutdown waits on the same
// completion channel instead of returning immediately, so a caller that runs
// after Run's deferred shutdown still learns whether the drain finished. Start
// must be called before Shutdown so the worker WaitGroup is registered.
func (p *Pool) Shutdown(ctx context.Context) error {
	p.shutdownOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.cond.Broadcast()
		p.mu.Unlock()
		go func() {
			p.wg.Wait()
			close(p.done)
		}()
	})

	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
	}

	p.mu.Lock()
	remaining := len(p.pending)
	running := len(p.inflight)
	p.mu.Unlock()
	p.log.Warn("queue shutdown timed out; jobs left running",
		"pending", remaining, "inflight", running, "err", ctx.Err())
	return fmt.Errorf("%w: %d jobs still inflight", ErrShutdownIncomplete, running)
}
