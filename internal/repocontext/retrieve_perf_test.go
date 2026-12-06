package repocontext

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/diff"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// syntheticSection builds a diff section without going through the patch
// parser, so tests can control exactly which lines feed the ranking signals.
func syntheticSection(path string, added ...string) []*diff.File {
	h := diff.Hunk{}
	for i, a := range added {
		h.Lines = append(h.Lines, diff.Line{Kind: diff.Added, Content: a, NewNumber: i + 1})
	}
	return []*diff.File{{Path: path, Status: "modified", Hunks: []diff.Hunk{h}}}
}

func buildIndexFrom(t *testing.T, files []FileInput) *Index {
	t.Helper()
	opts := defaultTestOptions()
	ix, _ := (&Builder{Opts: opts}).Build(context.Background(), "acme/big", "sha", files, "tarball")
	if ix == nil {
		t.Fatal("nil index")
	}
	return ix
}

// largeGoSource emits a Go file with defs functions, each long enough for
// duplicate detection to consider it.
func largeGoSource(idx, defs int) []byte {
	var b strings.Builder
	b.WriteString("package big\n\n")
	for d := 0; d < defs; d++ {
		fmt.Fprintf(&b, "func Fn%d_%d(v int) int {\n\tx := v * %d\n\treturn x + %d\n}\n\n", idx, d, d+1, d)
	}
	return []byte(b.String())
}

// buildLargeIndex builds a repository-shaped index with n source files plus a
// changed file that is part of the index.
func buildLargeIndex(t *testing.T, n, defs int) *Index {
	t.Helper()
	files := make([]FileInput, 0, n+1)
	files = append(files, FileInput{Path: "changed.go", Source: []byte(
		"package big\n\nfunc HotEntry(v int) int {\n\tx := v * 3\n\treturn x + 1\n}\n")})
	for i := 0; i < n; i++ {
		files = append(files, FileInput{
			Path:   fmt.Sprintf("pkg%03d/mod%d.go", i/10, i),
			Source: largeGoSource(i, defs),
		})
	}
	return buildIndexFrom(t, files)
}

func countSymbols(ix *Index) int {
	n := 0
	for _, f := range ix.Files {
		if f != nil && f.Symbols != nil {
			n += len(f.Symbols.Defs)
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// renderSnippet must not mutate shared cached symbols
// ---------------------------------------------------------------------------

func TestRenderSnippetDoesNotMutateSymbol(t *testing.T) {
	src := []byte("package a\n\nfunc A() {}\n\nfunc B() {}\n")
	f := &IndexFile{Path: "a.go", Source: src, Symbols: &FileSymbols{}}
	// A stale EndLine is the case that used to be repaired in place.
	sym := &Symbol{Name: "A", Line: 3, EndLine: 1}

	text, ok := renderSnippet(f, sym, 3, true, 10)
	if !ok {
		t.Fatal("snippet should render")
	}
	if !strings.Contains(text, "defines A") {
		t.Fatalf("snippet = %q", text)
	}
	if sym.EndLine != 1 || sym.Line != 3 {
		t.Fatalf("renderSnippet mutated the shared symbol: %+v", *sym)
	}
}

func TestRenderSnippetConcurrentDoesNotMutateSymbol(t *testing.T) {
	src := []byte("package a\n\nfunc A() {}\n\nfunc B() {}\n")
	f := &IndexFile{Path: "a.go", Source: src, Symbols: &FileSymbols{}}
	sym := &Symbol{Name: "A", Line: 3, EndLine: 1}

	ix := buildTestIndex(t)
	section := testSection(t)
	opts := DefaultOptions()
	opts.MinDiffChars = 0

	const workers = 16
	const rounds = 25
	var wg sync.WaitGroup
	errs := make(chan string, workers)
	want, ok := renderSnippet(f, sym, 3, true, 10)
	if !ok {
		t.Fatal("baseline snippet did not render")
	}

	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				text, ok := renderSnippet(f, sym, 3, true, 10)
				if !ok {
					errs <- "snippet did not render"
					return
				}
				if text != want {
					errs <- "non-deterministic snippet"
					return
				}
				// Retrieve shares the same symbols, so concurrent reviews must
				// be race free too.
				if _, stats := ix.RetrieveContext(context.Background(), section, opts); stats.Mode == "" {
					errs <- "retrieve lost its mode"
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
	if sym.EndLine != 1 {
		t.Fatalf("concurrent rendering mutated the shared symbol: %+v", *sym)
	}
}

// ---------------------------------------------------------------------------
// addSimilar must be bounded
// ---------------------------------------------------------------------------

func TestSimilarCandidatesBoundedOnLargeIndex(t *testing.T) {
	ix := buildLargeIndex(t, 800, 8)
	total := countSymbols(ix)
	if total < 4*maxSimilarCandidates {
		t.Fatalf("fixture too small: %d symbols", total)
	}
	index := ix.similarIndex(map[string]bool{})

	// Generated files share a structure, so every band bucket is huge. The
	// candidate set must still be capped.
	var hash uint64
	for _, f := range ix.Files {
		for _, d := range f.Symbols.Defs {
			if d.SimHash != 0 {
				hash = d.SimHash
				break
			}
		}
		if hash != 0 {
			break
		}
	}
	if hash == 0 {
		t.Fatal("fixture produced no SimHash")
	}
	cands := similarCandidates(index, hash, maxSimilarCandidates)
	if len(cands) > maxSimilarCandidates {
		t.Fatalf("candidate set = %d, want <= %d", len(cands), maxSimilarCandidates)
	}
	if cap(cands) > 2*maxSimilarCandidates {
		t.Fatalf("candidate slice grew to %d entries", cap(cands))
	}
	if len(cands) == 0 {
		t.Fatal("expected band candidates on a near-identical fixture")
	}

	// The cap must actually be engaged: the raw band buckets hold far more
	// entries than the candidate cap, which is what made the old
	// file x symbol scan expensive.
	var keys []simBandKey
	keys = similarBandKeys(hash, keys)
	raw := 0
	for _, k := range keys {
		raw += len(index[k])
	}
	if raw <= maxSimilarCandidates {
		t.Fatalf("fixture band buckets hold only %d entries; cap not exercised", raw)
	}

	// Same guarantee for a hash that shares nothing with the fixture.
	if got := similarCandidates(index, ^uint64(0), maxSimilarCandidates); len(got) > maxSimilarCandidates {
		t.Fatalf("unrelated hash candidates = %d", len(got))
	}
}

func TestSimilarBandsCoverMatchRadius(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	sharesBand := func(a, b uint64) bool {
		var ka, kb []simBandKey
		ka = similarBandKeys(a, ka)
		kb = similarBandKeys(b, kb)
		for i := range ka {
			if ka[i] == kb[i] {
				return true
			}
		}
		return false
	}
	for i := 0; i < 300; i++ {
		a := rng.Uint64()
		// Every pair within the match radius must share a band, otherwise the
		// band index would miss a duplicate the exhaustive scan finds.
		for flips := 0; flips <= similarMaxDistance; flips++ {
			b := a
			bits := rng.Perm(64)[:flips]
			for _, bit := range bits {
				b ^= 1 << uint(bit)
			}
			if Hamming(a, b) > similarMaxDistance {
				continue
			}
			if !sharesBand(a, b) {
				t.Fatalf("hashes %d and %d (distance %d) share no band", a, b, Hamming(a, b))
			}
		}
	}
}

func TestAddSimilarFindsNearestNeighbour(t *testing.T) {
	ix := buildIndexFrom(t, []FileInput{
		{Path: "changed.go", Source: []byte(
			"package demo\n\nfunc ComputeTotal(v int) int {\n\tx := v * 2\n\treturn x + 1\n}\n")},
		{Path: "other.go", Source: []byte(
			"package demo\n\nfunc ComputeSum(v int) int {\n\tx := v * 2\n\treturn x + 1\n}\n")},
		{Path: "changed_test.go", Source: []byte(
			"package demo\n\nfunc ComputeTotalTest(v int) int {\n\tx := v * 2\n\treturn x + 1\n}\n")},
	})
	section := syntheticSection("changed.go", "\tx := v * 2")
	changed := map[string]bool{"changed.go": true}

	var got []*candidate
	ix.addSimilar(context.Background(), changed, section, func(c *candidate) { got = append(got, c) })
	if len(got) != 1 {
		t.Fatalf("candidates = %d, want 1", len(got))
	}
	c := got[0]
	if c.kind != "similar" {
		t.Fatalf("kind = %q", c.kind)
	}
	if path := ix.Files[c.file].Path; path != "other.go" {
		t.Fatalf("similar candidate file = %q, want other.go (changed and test files excluded)", path)
	}
	if c.sym == nil || c.sym.Name != "ComputeSum" {
		t.Fatalf("similar candidate symbol = %+v", c.sym)
	}
}

// exhaustiveSimilar is the previous addSimilar search, kept as a reference so
// the band index can be checked for accuracy on a fixture.
func exhaustiveSimilar(ix *Index, changed map[string]bool, s *Symbol) (int, int, int) {
	bestFile, bestSym, bestDist := -1, -1, similarMaxDistance+1
	for j, other := range ix.Files {
		if other == nil || other.Symbols == nil || changed[other.Path] || other.Test {
			continue
		}
		for k := range other.Symbols.Defs {
			o := &other.Symbols.Defs[k]
			if o.SimHash == 0 || o.Name == s.Name {
				continue
			}
			if d := Hamming(s.SimHash, o.SimHash); d < bestDist {
				bestDist = d
				bestFile, bestSym = j, k
			}
		}
	}
	return bestFile, bestSym, bestDist
}

func TestAddSimilarMatchesExhaustiveSearch(t *testing.T) {
	ix := buildLargeIndex(t, 120, 5)
	changed := map[string]bool{"changed.go": true}
	index := ix.similarIndex(changed)

	checked := 0
	for _, f := range ix.Files {
		if changed[f.Path] || f.Test || f.Symbols == nil {
			continue
		}
		for i := range f.Symbols.Defs {
			s := &f.Symbols.Defs[i]
			if s.SimHash == 0 || s.BodyLen < 40 {
				continue
			}
			wantFile, wantSym, wantDist := exhaustiveSimilar(ix, changed, s)
			gotFile, gotSym, gotDist := -1, -1, similarMaxDistance+1
			for _, r := range similarCandidates(index, s.SimHash, maxSimilarCandidates) {
				o := &ix.Files[r.file].Symbols.Defs[r.sym]
				if o.SimHash == 0 || o.Name == s.Name {
					continue
				}
				if d := Hamming(s.SimHash, o.SimHash); d < gotDist {
					gotDist = d
					gotFile, gotSym = r.file, r.sym
				}
			}
			checked++
			if gotDist != wantDist {
				t.Fatalf("%s: band distance = %d, exhaustive = %d", s.Name, gotDist, wantDist)
			}
			if wantFile >= 0 && (gotFile != wantFile || gotSym != wantSym) {
				t.Fatalf("%s: band picked %s/%s, exhaustive picked %s/%s", s.Name,
					ix.Files[gotFile].Path, ix.Files[gotFile].Symbols.Defs[gotSym].Name,
					ix.Files[wantFile].Path, ix.Files[wantFile].Symbols.Defs[wantSym].Name)
			}
		}
	}
	if checked < 100 {
		t.Fatalf("only %d symbols compared; fixture too small", checked)
	}
}

func TestRetrieveWithSimHashFindsDuplicate(t *testing.T) {
	ix := buildIndexFrom(t, []FileInput{
		{Path: "changed.go", Source: []byte(
			"package demo\n\nfunc ComputeTotal(v int) int {\n\tx := v * 2\n\treturn x + 1\n}\n")},
		{Path: "other.go", Source: []byte(
			"package demo\n\nfunc ComputeSum(v int) int {\n\tx := v * 2\n\treturn x + 1\n}\n")},
	})
	opts := DefaultOptions()
	opts.MinDiffChars = 0
	text, _ := ix.Retrieve(syntheticSection("changed.go", "\tx := v * 2"), opts)
	if !strings.Contains(text, "ComputeSum") {
		t.Fatalf("duplicate implementation missing from context:\n%s", text)
	}
}

// ---------------------------------------------------------------------------
// context cancellation
// ---------------------------------------------------------------------------

// stepContext reports cancellation only after a fixed number of Err calls, so
// the test can cancel a retrieval mid-flight deterministically.
type stepContext struct {
	mu     sync.Mutex
	calls  int
	atCall int
	err    error
}

func (c *stepContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *stepContext) Done() <-chan struct{}       { return nil }
func (c *stepContext) Value(any) any               { return nil }
func (c *stepContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.atCall > 0 && c.calls >= c.atCall {
		return c.err
	}
	return nil
}

func TestRetrieveContextCancelledMidFlight(t *testing.T) {
	ix := buildLargeIndex(t, 200, 6)
	opts := DefaultOptions()
	opts.MinDiffChars = 0
	section := syntheticSection("changed.go", "\tx := v * 3")

	// Sanity: the same retrieval succeeds without cancellation.
	if text, _ := ix.RetrieveContext(context.Background(), section, opts); text == "" {
		t.Fatal("baseline retrieval produced no context")
	}

	ctx := &stepContext{atCall: 2, err: context.Canceled}
	start := time.Now()
	text, stats := ix.RetrieveContext(ctx, section, opts)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("cancelled retrieval took %s", elapsed)
	}
	if text != "" {
		t.Fatalf("cancelled retrieval returned context: %q", text)
	}
	if stats.Files != 0 {
		t.Fatalf("cancelled retrieval reported %d files", stats.Files)
	}
}

func TestRetrieveContextAlreadyCancelledReturnsPromptly(t *testing.T) {
	ix := buildLargeIndex(t, 400, 6)
	opts := DefaultOptions()
	opts.MinDiffChars = 0
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	text, stats := ix.RetrieveContext(ctx, syntheticSection("changed.go", "\tx := v * 3"), opts)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("pre-cancelled retrieval took %s", elapsed)
	}
	if text != "" || stats.Files != 0 {
		t.Fatalf("pre-cancelled retrieval returned %q (files=%d)", text, stats.Files)
	}
}

func TestRetrieveContextNilContextUsesBackground(t *testing.T) {
	ix := buildTestIndex(t)
	opts := DefaultOptions()
	opts.MinDiffChars = 0
	section := testSection(t)
	want, _ := ix.Retrieve(section, opts)
	//lint:ignore SA1012 the nil-context path is exactly what this test exercises
	got, _ := ix.RetrieveContext(nil, section, opts)
	if got != want {
		t.Fatalf("nil context diverged from Retrieve:\n%s\n---\n%s", got, want)
	}
}

func TestPageRankContextStopsOnCancellation(t *testing.T) {
	ix := &Index{
		Files: []*IndexFile{{Path: "a"}, {Path: "b"}},
		graph: map[int]map[int]float64{0: {1: 1}, 1: {0: 1}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rank := ix.pageRankContext(ctx, map[int]float64{0: 100}, 20)
	if len(rank) != 2 {
		t.Fatalf("rank len = %d", len(rank))
	}
	// Cancellation happens before the first iteration, so the result is the
	// personalization vector.
	if rank[0] <= rank[1] {
		t.Fatalf("cancelled pageRank lost personalization: %v", rank)
	}
}

// ---------------------------------------------------------------------------
// PageRank equivalence and determinism
// ---------------------------------------------------------------------------

// referencePageRank is the previous implementation, kept verbatim so the
// optimized version can be compared against it on a fixture.
func referencePageRank(ix *Index, personalization map[int]float64, iterations int) []float64 {
	n := len(ix.Files)
	if n == 0 {
		return nil
	}
	if iterations <= 0 {
		iterations = 20
	}
	const damping = 0.85

	personal := make([]float64, n)
	total := 0.0
	for i, v := range personalization {
		if i >= 0 && i < n && v > 0 {
			personal[i] += v
			total += v
		}
	}
	if total == 0 {
		for i := range personal {
			personal[i] = 1 / float64(n)
		}
	} else {
		for i := range personal {
			personal[i] = 0.9*personal[i]/total + 0.1/float64(n)
		}
	}

	rank := append([]float64(nil), personal...)
	next := make([]float64, n)
	for it := 0; it < iterations; it++ {
		for i := range next {
			next[i] = 0
		}
		dangling := 0.0
		for i := 0; i < n; i++ {
			out := ix.graph[i]
			if len(out) == 0 {
				dangling += rank[i]
				continue
			}
			sum := 0.0
			for _, w := range out {
				sum += w
			}
			if sum <= 0 {
				dangling += rank[i]
				continue
			}
			for j, w := range out {
				if j < n {
					next[j] += damping * rank[i] * w / sum
				}
			}
		}
		for i := 0; i < n; i++ {
			next[i] += (1-damping)*personal[i] + damping*dangling*personal[i]
		}
		rank, next = next, rank
	}
	return rank
}

func pageRankFixture() *Index {
	return &Index{
		Files: []*IndexFile{{Path: "a"}, {Path: "b"}, {Path: "c"}, {Path: "d"}, {Path: "e"}},
		graph: map[int]map[int]float64{
			0: {1: 2, 2: 1, 3: 0.5},
			1: {0: 1},
			2: {3: 0.5, 4: 1.5},
			3: {},     // dangling: no out-edges
			4: {9: 3}, // out-of-range target only
			// node 4 has no in-range edges; node 5 does not exist
		},
	}
}

func TestPageRankMatchesPreviousAlgorithm(t *testing.T) {
	ix := pageRankFixture()
	personal := map[int]float64{0: 100, 3: 50}
	got := ix.pageRank(personal, 20)
	want := referencePageRank(ix, personal, 20)
	if len(got) != len(want) {
		t.Fatalf("len(got) = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if diff := got[i] - want[i]; diff > 1e-9 || diff < -1e-9 {
			t.Fatalf("rank[%d] = %v, want %v (all: %v vs %v)", i, got[i], want[i], got, want)
		}
	}
}

func TestPageRankIsDeterministic(t *testing.T) {
	ix := pageRankFixture()
	personal := map[int]float64{0: 100, 2: 25, 3: 25}
	first := ix.pageRank(personal, 20)
	for i := 0; i < 5; i++ {
		next := ix.pageRank(personal, 20)
		for j := range first {
			if first[j] != next[j] {
				t.Fatalf("run %d rank[%d] = %v, want %v", i, j, next[j], first[j])
			}
		}
	}
}

func TestPageRankHandlesEmptyGraph(t *testing.T) {
	ix := &Index{Files: []*IndexFile{{Path: "a"}, {Path: "b"}}}
	rank := ix.pageRank(nil, 5)
	if len(rank) != 2 {
		t.Fatalf("rank len = %d", len(rank))
	}
	for i, r := range rank {
		if r <= 0 {
			t.Fatalf("rank[%d] = %v", i, r)
		}
	}
	if empty := (&Index{}).pageRank(nil, 5); empty != nil {
		t.Fatalf("empty index rank = %v", empty)
	}
}

// ---------------------------------------------------------------------------
// bounded name lookups
// ---------------------------------------------------------------------------

func highFrequencyIndex(t *testing.T, files, refsPerFile int) *Index {
	t.Helper()
	inputs := make([]FileInput, 0, files+1)
	inputs = append(inputs, FileInput{Path: "hot.go", Source: []byte(
		"package hot\n\nfunc HotName(v int) int { return v }\n")})
	for i := 0; i < files; i++ {
		var b strings.Builder
		b.WriteString("package hot\n\nfunc use() {\n")
		for r := 0; r < refsPerFile; r++ {
			fmt.Fprintf(&b, "\t_ = HotName(%d)\n", r)
		}
		b.WriteString("}\n")
		inputs = append(inputs, FileInput{Path: fmt.Sprintf("use%d.go", i), Source: []byte(b.String())})
	}
	return buildIndexFrom(t, inputs)
}

func TestReferencesBoundedForHighFrequencyName(t *testing.T) {
	ix := highFrequencyIndex(t, 120, 10) // 1200 references to one name
	total := len(ix.bySymbol["HotName"])
	if total < 1000 {
		t.Fatalf("fixture produced only %d entries", total)
	}

	refs := ix.ReferencesLimit("HotName", 6)
	if len(refs) != 6 {
		t.Fatalf("ReferencesLimit = %d refs, want 6", len(refs))
	}
	if cap(refs) > 6 {
		t.Fatalf("ReferencesLimit allocated %d slots for 6 refs", cap(refs))
	}

	all := ix.References("HotName")
	if len(all) > maxNameRefs || cap(all) > maxNameRefs {
		t.Fatalf("References materialized %d refs (cap %d) of %d", len(all), cap(all), total)
	}

	// An oversized limit must not bypass the cap.
	if huge := ix.ReferencesLimit("HotName", 1_000_000); cap(huge) > maxNameRefs {
		t.Fatalf("oversized limit allocated %d slots", cap(huge))
	}
	if none := ix.ReferencesLimit("HotName", 0); none != nil {
		t.Fatalf("zero limit returned %v", none)
	}
}

func TestDefinitionsBoundedForHighFrequencyName(t *testing.T) {
	ix := highFrequencyIndex(t, 60, 4)
	defs := ix.Definitions("HotName")
	if len(defs) != 1 {
		t.Fatalf("definitions = %d, want 1", len(defs))
	}
	if cap(defs) > maxNameRefs {
		t.Fatalf("Definitions allocated %d slots", cap(defs))
	}
	if got := ix.DefinitionsLimit("HotName", 1000); len(got) != 1 || cap(got) > maxNameRefs {
		t.Fatalf("DefinitionsLimit oversized = %d (cap %d)", len(got), cap(got))
	}
}

func TestForEachReferenceStopsEarly(t *testing.T) {
	ix := highFrequencyIndex(t, 50, 5)
	visited := 0
	ix.forEachReference("HotName", func(SymRef) bool {
		visited++
		return visited < 2
	})
	if visited != 2 {
		t.Fatalf("visited %d refs, want 2", visited)
	}
	// A nil index must not panic.
	var nilIx *Index
	nilIx.forEachReference("HotName", func(SymRef) bool { t.Fatal("visited nil index"); return false })
	nilIx.forEachDefinition("HotName", func(SymRef) bool { t.Fatal("visited nil index"); return false })
}

// ---------------------------------------------------------------------------
// large-repo ranking stays within the cap
// ---------------------------------------------------------------------------

func TestRetrieveLargeIndexCompletesWithinCap(t *testing.T) {
	ix := buildLargeIndex(t, 600, 6)
	opts := DefaultOptions()
	opts.MinDiffChars = 0
	opts.MaxFiles = 8
	section := syntheticSection("changed.go",
		"\tx := v * 3",
		"\ty := HotEntry(x)",
		"\treturn y + Fn1_2(x)",
	)

	start := time.Now()
	text, stats := ix.RetrieveContext(context.Background(), section, opts)
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Fatalf("ranking %d files took %s", len(ix.Files), elapsed)
	}
	if text == "" {
		t.Fatal("expected context from a large index")
	}
	if stats.Files > opts.MaxFiles {
		t.Fatalf("emitted %d files, cap is %d", stats.Files, opts.MaxFiles)
	}
	if stats.Chars > opts.MaxChars {
		t.Fatalf("emitted %d chars, budget is %d", stats.Chars, opts.MaxChars)
	}
	if stats.Unresolved != 0 {
		t.Fatalf("%d candidates failed to resolve", stats.Unresolved)
	}
}

// TestsFor and ImportedFiles run once per changed path, so they must not rescan
// (or re-lowercase every symbol of) the whole index per call.
func TestTestsForAndImportedFilesStayCheap(t *testing.T) {
	build := func(files int) *Index {
		inputs := make([]FileInput, 0, files)
		for i := 0; i < files; i++ {
			dir := fmt.Sprintf("pkg%02d", i/20)
			name := fmt.Sprintf("mod%d", i)
			if i%6 == 0 {
				name += "_test"
			}
			var b strings.Builder
			b.WriteString("package pkg\n\n")
			for d := 0; d < 8; d++ {
				fmt.Fprintf(&b, "func %sFn%d(v int) int { return v + %d }\n", name, d, d)
			}
			inputs = append(inputs, FileInput{Path: dir + "/" + name + ".go", Source: []byte(b.String())})
		}
		return buildIndexFrom(t, inputs)
	}

	small := build(60)
	large := build(1200)

	// Correctness is unchanged: the stem still resolves to its test file.
	got := large.TestsFor("pkg00/mod0.go")
	if len(got) == 0 || large.Files[got[0]].Path != "pkg00/mod0_test.go" {
		t.Fatalf("TestsFor(pkg00/mod0.go) = %v", got)
	}
	imports := large.ImportedFiles([]string{"pkg00"})
	if len(imports) == 0 {
		t.Fatal("ImportedFiles found nothing for pkg00")
	}
	for _, i := range imports {
		if !strings.HasPrefix(large.Files[i].Path, "pkg00/") {
			t.Fatalf("ImportedFiles resolved %q", large.Files[i].Path)
		}
	}

	smallTests := testing.AllocsPerRun(10, func() { _ = small.TestsFor("pkg00/mod0.go") })
	largeTests := testing.AllocsPerRun(10, func() { _ = large.TestsFor("pkg00/mod0.go") })
	if largeTests > smallTests+1 {
		t.Fatalf("TestsFor allocated %.1f on %d files vs %.1f on %d",
			largeTests, len(large.Files), smallTests, len(small.Files))
	}
	smallImports := testing.AllocsPerRun(10, func() { _ = small.ImportedFiles([]string{"pkg00"}) })
	largeImports := testing.AllocsPerRun(10, func() { _ = large.ImportedFiles([]string{"pkg00"}) })
	if largeImports > smallImports+1 {
		t.Fatalf("ImportedFiles allocated %.1f on %d files vs %.1f on %d",
			largeImports, len(large.Files), smallImports, len(small.Files))
	}
}
