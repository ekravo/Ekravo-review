package repocontext

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sync"
)

const (
	// maxAPIPaths bounds how many paths one API fetch will request.
	maxAPIPaths = 1500
	// maxAPITotalBytes bounds the aggregate size of one API fetch. Every file
	// arrives as a separate base64 response, so the tree-size check alone does
	// not bound what is downloaded.
	maxAPITotalBytes = 64 << 20
	// apiWorkers is the number of concurrent FileAt requests.
	apiWorkers = 4
)

// errAPITooLarge reports that a fetched file, or the fetch as a whole, exceeded
// the configured size limits.
var errAPITooLarge = errors.New("context: fetched content exceeds size limit")

// partialFetchError reports a batch where some files were written and others
// failed. The successful files remain on disk and are still indexed.
type partialFetchError struct {
	Wrote  int
	Failed int
	Err    error
}

func (p *partialFetchError) Error() string {
	return fmt.Sprintf("context: fetched %d files; %d failed: %v", p.Wrote, p.Failed, p.Err)
}

func (p *partialFetchError) Unwrap() []error { return []error{p.Err} }

// isPartialFetch reports whether err describes a partially successful fetch.
func isPartialFetch(err error) bool {
	var p *partialFetchError
	return errors.As(err, &p)
}

// apiTotalLimit is the aggregate byte cap for one API fetch. A smaller
// MaxRepoMB tightens it; it never grows past maxAPITotalBytes.
func apiTotalLimit(opts Options) int64 {
	limit := int64(maxAPITotalBytes)
	if mb := int64(opts.MaxRepoMB) * 1024 * 1024; mb > 0 && mb < limit {
		limit = mb
	}
	return limit
}

// fetchAPI is the last-resort source: list the tree and download only the
// changed paths, their directories, and root manifests. It is partial by
// design and never pretends otherwise.
func fetchAPI(ctx context.Context, src Source, repo, ref, dir string, changed []string, opts Options) error {
	if src == nil {
		return errors.New("context: no GitHub source")
	}
	if err := validateRef(ref); err != nil {
		return err
	}
	entries, err := src.Tree(ctx, repo, ref)
	if err != nil {
		return err
	}

	want := map[string]bool{}
	for _, p := range changed {
		want[p] = true
		dir := path.Dir(p)
		if dir != "." {
			want[dir+"/"] = true
		}
	}
	for _, p := range []string{"go.mod", "go.sum", "package.json", "pyproject.toml", "Cargo.toml", "pom.xml"} {
		want[p] = true
	}

	maxFile := int64(opts.MaxFileKB) * 1024
	if maxFile <= 0 {
		maxFile = 512 << 10
	}
	totalCap := apiTotalLimit(opts)

	var paths []string
	for i, e := range entries {
		if i%64 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if e.Dir || e.Size <= 0 || int64(e.Size) > maxFile {
			continue
		}
		if skipFile(e.Path, path.Base(e.Path), opts.MaxFileKB) {
			continue
		}
		if want[e.Path] || want[path.Dir(e.Path)+"/"] {
			paths = append(paths, e.Path)
			if len(paths) >= maxAPIPaths {
				break
			}
		}
	}
	if len(paths) == 0 {
		return errors.New("context: no files selected from tree")
	}

	// A size-limit breach cancels the remaining work instead of downloading
	// the rest of the tree for nothing.
	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan string)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var wrote, failed int
	var total int64
	var errs []error
	limitHit := false

	record := func(err error) {
		mu.Lock()
		failed++
		errs = append(errs, err)
		mu.Unlock()
	}

	for w := 0; w < apiWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for p := range jobs {
				if fetchCtx.Err() != nil {
					return
				}
				data, ferr := src.FileAt(fetchCtx, repo, p, ref)
				if ferr != nil {
					mu.Lock()
					skip := limitHit && errors.Is(ferr, context.Canceled)
					mu.Unlock()
					if !skip {
						record(fmt.Errorf("%s: %w", p, ferr))
					}
					continue
				}
				if int64(len(data)) > maxFile {
					record(fmt.Errorf("%s: %w (file is %d bytes, limit %d)", p, errAPITooLarge, len(data), maxFile))
					continue
				}
				mu.Lock()
				if total+int64(len(data)) > totalCap {
					failed++
					limitHit = true
					errs = append(errs, fmt.Errorf("%w: aggregate limit %d bytes exceeded at %s", errAPITooLarge, totalCap, p))
					mu.Unlock()
					cancel()
					continue
				}
				total += int64(len(data))
				mu.Unlock()

				target := filepath.Join(dir, filepath.FromSlash(p))
				if !within(dir, target) {
					record(fmt.Errorf("%s: path escapes repository root", p))
					continue
				}
				if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
					record(fmt.Errorf("%s: %w", p, err))
					continue
				}
				if err := os.WriteFile(target, data, 0o600); err != nil {
					record(fmt.Errorf("%s: %w", p, err))
					continue
				}
				mu.Lock()
				wrote++
				mu.Unlock()
			}
		}()
	}
	for _, p := range paths {
		select {
		case <-fetchCtx.Done():
			close(jobs)
			wg.Wait()
			return fetchResult(ctx, wrote, failed, errs)
		case jobs <- p:
		}
	}
	close(jobs)
	wg.Wait()

	return fetchResult(ctx, wrote, failed, errs)
}

// fetchResult converts the worker outcome into an error: nil when everything
// succeeded, a partialFetchError when some files landed, and a plain error when
// nothing did. A size-limit breach that rejected every file is still reported as
// a partial fetch, because it is a bounded outcome rather than a transport
// failure: the caller can index the (empty) remainder and carry on.
func fetchResult(parent context.Context, wrote, failed int, errs []error) error {
	if failed == 0 {
		if wrote == 0 {
			return errors.New("context: no files fetched from tree")
		}
		return nil
	}
	agg := errors.Join(errs...)
	if wrote > 0 {
		return &partialFetchError{Wrote: wrote, Failed: failed, Err: agg}
	}
	if errors.Is(agg, errAPITooLarge) {
		// Nothing was written because the first file already breached a size
		// limit. Report a partial fetch so the caller builds a partial index
		// instead of hard-failing the review.
		return &partialFetchError{Wrote: 0, Failed: failed, Err: agg}
	}
	if err := parent.Err(); err != nil {
		return errors.Join(err, agg)
	}
	return agg
}
