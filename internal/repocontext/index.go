package repocontext

import (
	"context"
	"log/slog"
	"math"
	"path"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// FileInput is one source file to index, already ordered by priority.
type FileInput struct {
	Path   string
	Source []byte
}

// Builder turns source files into an Index. It is safe to reuse.
type Builder struct {
	Cache *Cache
	Opts  Options
	Log   *slog.Logger
}

// Build parses files in parallel, using the content-hash cache, then assembles
// the symbol maps and reference graph.
func (b *Builder) Build(ctx context.Context, repo, sha string, files []FileInput, strategy string) (*Index, Stats) {
	start := time.Now()
	workers := b.Opts.Workers
	if workers <= 0 {
		workers = runtime.NumCPU()
	}
	if workers > 8 {
		workers = 8
	}
	if workers < 1 {
		workers = 1
	}

	type parsed struct {
		fs     *FileSymbols
		cached bool
		err    error
	}
	results := make([]parsed, len(files))
	jobs := make(chan int)
	var wg sync.WaitGroup

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				in := files[i]
				if err := ctx.Err(); err != nil {
					results[i] = parsed{err: err}
					continue
				}
				entry := detectLang(in.Path)
				hash := Hash(in.Source)
				if b.Cache != nil {
					if fs, ok := b.Cache.Get(ctx, repo, in.Path, hash); ok {
						results[i] = parsed{fs: fs, cached: true}
						continue
					}
				}
				fs, err := Parse(ctx, in.Path, in.Source, b.Opts.Languages)
				if err != nil {
					results[i] = parsed{err: err}
					continue
				}
				if fs.Lang == "" {
					fs.Lang = entry
				}
				if b.Cache != nil {
					if err := b.Cache.Put(ctx, repo, in.Path, hash, fs); err != nil && b.Log != nil {
						b.Log.Debug("context cache write failed", "path", in.Path, "err", err)
					}
				}
				results[i] = parsed{fs: fs}
			}
		}()
	}
	for i := range files {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	ix := &Index{
		Repo: repo, SHA: sha, Partial: false, Source: strategy,
		BuiltAt:    time.Now().UTC(),
		byPath:     map[string]int{},
		bySymbol:   map[string][]SymRef{},
		graph:      map[int]map[int]float64{},
		methodSets: map[string]map[string]bool{},
		typeDefs:   map[string]typeDef{},
	}
	stats := Stats{IndexSource: strategy}
	for i, in := range files {
		r := results[i]
		if r.err != nil || r.fs == nil {
			continue
		}
		if r.cached {
			stats.Cached++
		}
		f := &IndexFile{
			Path: in.Path, Lang: r.fs.Lang, Source: in.Source,
			Symbols: r.fs, Test: IsTestPath(in.Path),
		}
		idx := len(ix.Files)
		ix.byPath[in.Path] = idx
		ix.Files = append(ix.Files, f)
		stats.Fetched++

		for j := range f.Symbols.Defs {
			s := &f.Symbols.Defs[j]
			// A warm cache restores the offsets, so duplicate detection stays
			// enabled across builds; the bounds check still guards bad input.
			// Only the length is retained: keeping every body would double the
			// index footprint for a field used solely as a length check.
			s.BodyLen = 0
			if s.StartByte >= 0 && s.EndByte > s.StartByte && s.EndByte <= len(in.Source) {
				s.BodyLen = s.EndByte - s.StartByte
				if b.Opts.SimHash {
					s.SimHash = simHashBytes(in.Source[s.StartByte:s.EndByte])
				}
			}
			ix.bySymbol[s.Name] = append(ix.bySymbol[s.Name], SymRef{File: idx, Sym: s})
			if s.Receiver != "" {
				set := ix.methodSets[s.Receiver]
				if set == nil {
					set = map[string]bool{}
					ix.methodSets[s.Receiver] = set
				}
				set[s.Name] = true
			} else if s.Kind != "method" && s.Kind != "function" {
				if _, ok := ix.typeDefs[s.Name]; !ok {
					ix.typeDefs[s.Name] = typeDef{Path: in.Path, Line: s.Line}
				}
			}
			stats.Symbols++
		}
		for j := range f.Symbols.Refs {
			ref := &f.Symbols.Refs[j]
			ix.bySymbol[ref.Name] = append(ix.bySymbol[ref.Name], SymRef{File: idx, Ref: ref})
		}
	}

	ix.buildGraph()
	ix.buildIndexes()
	stats.IndexMS = time.Since(start).Milliseconds()
	stats.Mode = ""
	return ix, stats
}

// buildIndexes precomputes the lookup tables TestsFor and ImportedFiles use.
// Both are on the retrieval hot path, so doing the lowercase/path work once per
// index keeps a changed-file scan from allocating per symbol and per import.
func (ix *Index) buildIndexes() {
	ix.testFiles = make([]int, 0, 16)
	ix.testHaystack = make([]string, 0, 16)
	ix.importIndex = make(map[string][]int, len(ix.Files))
	for i, f := range ix.Files {
		if f == nil {
			continue
		}
		// A directory or a file path can only resolve an import when its final
		// segment matches the import's final segment, so those two segments are
		// all ImportedFiles needs to narrow the candidates. This is populated
		// before the symbol guard so a file indexed without symbols can still
		// resolve an import.
		if seg := lastSegment(path.Dir(f.Path)); seg != "" {
			ix.importIndex[seg] = append(ix.importIndex[seg], i)
		}
		if base := strings.TrimSuffix(path.Base(f.Path), path.Ext(f.Path)); base != "" {
			ix.importIndex[base] = append(ix.importIndex[base], i)
		}
		if f.Symbols == nil {
			continue
		}
		if f.Test {
			var b strings.Builder
			b.WriteString(strings.ToLower(path.Base(f.Path)))
			for _, d := range f.Symbols.Defs {
				b.WriteByte(0)
				b.WriteString(strings.ToLower(d.Name))
			}
			ix.testFiles = append(ix.testFiles, i)
			ix.testHaystack = append(ix.testHaystack, b.String())
		}
	}
}

// RetainedBytes estimates the heap the index keeps alive. It backs the entry
// cache's byte budget, so it is deliberately cheap: source text plus a
// conservative per-item allowance for the symbol, reference, and import slices
// and the maps that index them.
func (ix *Index) RetainedBytes() int64 {
	if ix == nil {
		return 0
	}
	const (
		symbolOverhead = 192 // Symbol struct, its strings, and its map entries
		refOverhead    = 48  // Ref struct, its name, and its map entry
		fileOverhead   = 128 // IndexFile and FileSymbols headers
	)
	var n int64
	for _, f := range ix.Files {
		if f == nil {
			continue
		}
		n += int64(len(f.Path)) + int64(len(f.Source)) + fileOverhead
		if f.Symbols == nil {
			continue
		}
		for i := range f.Symbols.Defs {
			s := &f.Symbols.Defs[i]
			n += int64(len(s.Name)+len(s.Signature)) + symbolOverhead
			for _, m := range s.Methods {
				n += int64(len(m)) + 16
			}
		}
		for i := range f.Symbols.Refs {
			n += int64(len(f.Symbols.Refs[i].Name)) + refOverhead
		}
		for _, imp := range f.Symbols.Imports {
			n += int64(len(imp)) + refOverhead
		}
		for i := range f.Symbols.NamedImports {
			n += int64(len(f.Symbols.NamedImports[i].Source)) + symbolOverhead
		}
	}
	return n
}

func (ix *Index) buildGraph() {
	refCounts := make([]map[string]int, len(ix.Files))
	for i, f := range ix.Files {
		counts := map[string]int{}
		for _, r := range f.Symbols.Refs {
			counts[r.Name]++
		}
		refCounts[i] = counts
	}

	for i := range ix.Files {
		for name, n := range refCounts[i] {
			defs := ix.bySymbol[name]
			weight := math.Sqrt(float64(n)) * nameMultiplier(name)
			added := 0
			for _, d := range defs {
				if d.Sym == nil || d.File == i {
					continue
				}
				if ix.graph[i] == nil {
					ix.graph[i] = map[int]float64{}
				}
				ix.graph[i][d.File] += weight
				added++
				if added >= 8 {
					break
				}
			}
		}
	}
}

func nameMultiplier(name string) float64 {
	mul := 1.0
	snake := strings.Contains(name, "_") && hasLetter(name)
	kebab := strings.Contains(name, "-") && hasLetter(name)
	camel := hasUpper(name) && hasLower(name)
	if (snake || kebab || camel) && len(name) >= 8 {
		mul *= 10
	}
	if strings.HasPrefix(name, "_") {
		mul *= 0.1
	}
	if len(name) <= 2 {
		mul *= 0.1
	}
	return mul
}

func hasLetter(s string) bool {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return true
		}
	}
	return false
}

func hasUpper(s string) bool { return strings.ToLower(s) != s }
func hasLower(s string) bool { return strings.ToUpper(s) != s }

// IsTestPath recognises the common per-language test conventions.
func IsTestPath(p string) bool {
	lower := strings.ToLower(p)
	base := strings.ToLower(path.Base(p))
	if strings.HasSuffix(base, "_test.go") || strings.HasSuffix(base, "_test.py") ||
		strings.HasSuffix(base, ".test.ts") || strings.HasSuffix(base, ".test.tsx") ||
		strings.HasSuffix(base, ".test.js") || strings.HasSuffix(base, ".spec.ts") ||
		strings.HasSuffix(base, ".spec.js") || strings.HasSuffix(base, "_spec.rb") ||
		strings.HasSuffix(base, "_test.rb") || strings.HasSuffix(base, "test.java") ||
		strings.HasSuffix(base, "tests.cs") || strings.HasSuffix(base, "_test.rs") {
		return true
	}
	return strings.Contains(lower, "/__tests__/") || strings.Contains(lower, "/spec/") ||
		strings.Contains(lower, "/tests/") || strings.Contains(lower, "/test/")
}

// File returns the indexed file for a path.
func (ix *Index) File(p string) *IndexFile {
	if ix == nil {
		return nil
	}
	if i, ok := ix.byPath[p]; ok {
		return ix.Files[i]
	}
	return nil
}

// maxNameRefs bounds how many entries a single name lookup materializes. A
// name like "err" or "get" can occur tens of thousands of times, and no caller
// needs more than a handful of hits; callers that want to walk everything use
// forEachDefinition/forEachReference, which never build a slice.
const maxNameRefs = 64

// Definitions returns up to maxNameRefs definitions for a name.
func (ix *Index) Definitions(name string) []SymRef {
	return ix.DefinitionsLimit(name, maxNameRefs)
}

// DefinitionsLimit returns up to limit definitions for a name. The result is
// capped at maxNameRefs so a high-frequency name cannot allocate a full slice.
func (ix *Index) DefinitionsLimit(name string, limit int) []SymRef {
	limit = capNameRefs(limit)
	if limit == 0 {
		return nil
	}
	out := make([]SymRef, 0, limit)
	ix.forEachDefinition(name, func(r SymRef) bool {
		out = append(out, r)
		return len(out) < limit
	})
	return out
}

// References returns up to maxNameRefs reference uses for a name.
func (ix *Index) References(name string) []SymRef {
	return ix.ReferencesLimit(name, maxNameRefs)
}

// ReferencesLimit returns up to limit reference uses for a name, capped at
// maxNameRefs.
func (ix *Index) ReferencesLimit(name string, limit int) []SymRef {
	limit = capNameRefs(limit)
	if limit == 0 {
		return nil
	}
	out := make([]SymRef, 0, limit)
	ix.forEachReference(name, func(r SymRef) bool {
		out = append(out, r)
		return len(out) < limit
	})
	return out
}

// forEachDefinition visits definitions for name in index order until fn
// returns false. It allocates nothing, so walking a high-frequency name costs
// only the entries actually visited.
func (ix *Index) forEachDefinition(name string, fn func(SymRef) bool) {
	if ix == nil || fn == nil {
		return
	}
	for _, r := range ix.bySymbol[name] {
		if r.Sym == nil {
			continue
		}
		if !fn(r) {
			return
		}
	}
}

// forEachReference visits reference uses for name in index order until fn
// returns false.
func (ix *Index) forEachReference(name string, fn func(SymRef) bool) {
	if ix == nil || fn == nil {
		return
	}
	for _, r := range ix.bySymbol[name] {
		if r.Ref == nil {
			continue
		}
		if !fn(r) {
			return
		}
	}
}

func capNameRefs(limit int) int {
	if limit <= 0 {
		return 0
	}
	if limit > maxNameRefs {
		return maxNameRefs
	}
	return limit
}

// TestsFor returns test files that mention the given path's base name or
// symbols. The mapping is intentionally conservative.
func (ix *Index) TestsFor(p string) []int {
	if ix == nil {
		return nil
	}
	base := strings.TrimSuffix(path.Base(p), path.Ext(p))
	// The stem is lowered once: the previous version lowered it inside the
	// inner loop, once per symbol definition of every test file.
	stem := strings.ToLower(strings.TrimSuffix(base, "_test"))
	if stem == "" {
		return nil
	}
	var out []int
	for k, i := range ix.testFiles {
		f := ix.Files[i]
		if f == nil || f.Path == p {
			continue
		}
		if strings.Contains(ix.testHaystack[k], stem) {
			out = append(out, i)
		}
	}
	return out
}

// ImportedFiles resolves local import strings to indexed paths. Matching is
// segment-aligned: an import resolves a directory whose path ends with the
// import path, or a file whose path ends with it plus the file's extension.
func (ix *Index) ImportedFiles(imports []string) []int {
	if ix == nil || len(ix.importIndex) == 0 {
		return nil
	}
	var out []int
	seen := map[int]bool{}
	for _, imp := range imports {
		imp = strings.Trim(imp, `"'`)
		if imp == "" || strings.HasPrefix(imp, ".") {
			continue
		}
		suffix := strings.TrimPrefix(strings.ReplaceAll(imp, ".", "/"), "/")
		seg := lastSegment(suffix)
		if seg == "" {
			continue
		}
		for _, i := range ix.importIndex[seg] {
			if seen[i] || i >= len(ix.Files) {
				continue
			}
			f := ix.Files[i]
			if f == nil {
				continue
			}
			if strings.HasSuffix(path.Dir(f.Path), suffix) ||
				strings.HasSuffix(f.Path, suffix+path.Ext(f.Path)) {
				seen[i] = true
				out = append(out, i)
			}
		}
	}
	sort.Ints(out)
	if len(out) > 12 {
		out = out[:12]
	}
	return out
}

// lastSegment returns the final "/"-separated element of p, or "" when p has
// no usable element (".", "..", "/", or an empty string).
func lastSegment(p string) string {
	p = strings.TrimSuffix(p, "/")
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		p = p[i+1:]
	}
	if p == "" || p == "." || p == ".." {
		return ""
	}
	return p
}

// EnclosingSymbol finds the smallest symbol containing a line.
func (f *IndexFile) EnclosingSymbol(line int) *Symbol {
	if f == nil {
		return nil
	}
	var best *Symbol
	for i := range f.Symbols.Defs {
		s := &f.Symbols.Defs[i]
		if s.Line <= line && (s.EndLine == 0 || s.EndLine >= line) {
			if best == nil || (s.EndLine-s.Line) < (best.EndLine-best.Line) {
				best = s
			}
		}
	}
	return best
}

func detectLang(p string) string {
	lower := strings.ToLower(p)
	switch path.Ext(lower) {
	case ".go":
		return "go"
	case ".ts":
		return "typescript"
	case ".tsx":
		return "tsx"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".jsx":
		return "jsx"
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	case ".java":
		return "java"
	case ".cs":
		return "c_sharp"
	case ".rb":
		return "ruby"
	case ".php":
		return "php"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".hpp":
		return "cpp"
	case ".kt":
		return "kotlin"
	case ".swift":
		return "swift"
	case ".scala":
		return "scala"
	case ".lua":
		return "lua"
	case ".ex", ".exs":
		return "elixir"
	case ".sh", ".bash":
		return "bash"
	case ".sql":
		return "sql"
	}
	return strings.TrimPrefix(path.Ext(lower), ".")
}
