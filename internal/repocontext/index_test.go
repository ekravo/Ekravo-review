package repocontext

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// A warm cache must keep duplicate detection working. The index derives each
// symbol body and its SimHash from the persisted byte offsets, so this guards
// against regressing the cache round-trip.
func TestWarmCacheKeepsSimHashEnabled(t *testing.T) {
	dir := t.TempDir()
	src := []byte(`package demo

func Add(a, b int) int {
	return a + b
}

func Sub(a, b int) int {
	return a - b
}
`)
	files := []FileInput{{Path: "demo.go", Source: src}}

	cold, err := OpenCache(dir, 100)
	if err != nil {
		t.Fatal(err)
	}
	coldIx, coldStats := (&Builder{Cache: cold, Opts: defaultTestOptions()}).
		Build(context.Background(), "o/r", "sha1", files, "tarball")
	if err := cold.Close(); err != nil {
		t.Fatal(err)
	}
	if coldStats.Cached != 0 {
		t.Fatalf("cold build reported %d cache hits", coldStats.Cached)
	}
	coldHashes := simHashes(coldIx)
	if len(coldHashes) != 2 {
		t.Fatalf("cold build produced %d symbol hashes, want 2: %v", len(coldHashes), coldHashes)
	}

	warm, err := OpenCache(dir, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer warm.Close()
	warmIx, warmStats := (&Builder{Cache: warm, Opts: defaultTestOptions()}).
		Build(context.Background(), "o/r", "sha1", files, "tarball")
	if warmStats.Cached != 1 {
		t.Fatalf("warm build reported %d cache hits, want 1", warmStats.Cached)
	}
	warmHashes := simHashes(warmIx)
	if len(warmHashes) != len(coldHashes) {
		t.Fatalf("warm build hashes = %v, want %v", warmHashes, coldHashes)
	}
	for name, want := range coldHashes {
		got, ok := warmHashes[name]
		if !ok {
			t.Fatalf("warm build lost symbol %s", name)
		}
		if got != want {
			t.Fatalf("%s SimHash = %d, want %d", name, got, want)
		}
	}
}

// A cached entry with offsets outside the source must be ignored rather than
// slicing past the end of the file.
func TestBuildIgnoresOutOfRangeCachedOffsets(t *testing.T) {
	src := []byte("package demo\n\nfunc Add(a, b int) int { return a + b }\n")
	c, err := OpenCache(t.TempDir(), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	hash := Hash(src)
	bad := &FileSymbols{Path: "demo.go", Lang: "go", Defs: []Symbol{{
		Name: "Add", Kind: "function", Line: 3, EndLine: 3,
		StartByte: 0, EndByte: len(src) + 500,
	}}}
	if err := c.Put(context.Background(), "o/r", "demo.go", hash, bad); err != nil {
		t.Fatal(err)
	}

	ix, stats := (&Builder{Cache: c, Opts: defaultTestOptions()}).
		Build(context.Background(), "o/r", "sha", []FileInput{{Path: "demo.go", Source: src}}, "cache")
	if stats.Cached != 1 {
		t.Fatalf("expected a cache hit, got %d", stats.Cached)
	}
	f := ix.File("demo.go")
	if f == nil || len(f.Symbols.Defs) != 1 {
		t.Fatalf("indexed file = %+v", f)
	}
	if d := f.Symbols.Defs[0]; d.SimHash != 0 || d.BodyLen != 0 {
		t.Fatalf("out-of-range offsets produced body length %d hash %d", d.BodyLen, d.SimHash)
	}
}

func TestBuildStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	files := []FileInput{
		{Path: "a.go", Source: []byte("package a\n\nfunc A() {}\n")},
		{Path: "b.go", Source: []byte("package b\n\nfunc B() {}\n")},
	}
	ix, stats := (&Builder{Opts: defaultTestOptions()}).Build(ctx, "o/r", "sha", files, "tarball")
	if len(ix.Files) != 0 || stats.Fetched != 0 {
		t.Fatalf("cancelled build indexed %d files", len(ix.Files))
	}
}

func TestParseRejectsDisallowedLanguage(t *testing.T) {
	fs, err := Parse(context.Background(), "a.ts", []byte("export function a() { return 1; }\n"), []string{"go"})
	if err != ErrUnsupportedLang || fs != nil {
		t.Fatalf("Parse = %+v, %v; want ErrUnsupportedLang", fs, err)
	}
}

func defaultTestOptions() Options {
	opts := DefaultOptions()
	opts.Workers = 2
	return opts
}

func simHashes(ix *Index) map[string]uint64 {
	out := map[string]uint64{}
	for _, f := range ix.Files {
		if f.Symbols == nil {
			continue
		}
		for _, d := range f.Symbols.Defs {
			if d.SimHash != 0 {
				out[d.Name] = d.SimHash
			}
		}
	}
	return out
}

// The index keeps each symbol body's length, not the body itself: retaining a
// second copy of every file doubled the per-index footprint for a value used
// only as a length check.
func TestBuildRetainsBodyLenNotBody(t *testing.T) {
	var b strings.Builder
	b.WriteString("package demo\n\nfunc Big(v int) int {\n")
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&b, "\t// filler line %04d aaaaaaaaaaaaaaaaaaaaaaaaaa\n", i)
	}
	b.WriteString("\treturn v\n}\n")
	src := []byte(b.String())

	ix := buildIndexFrom(t, []FileInput{{Path: "demo.go", Source: src}})
	f := ix.File("demo.go")
	if f == nil || len(f.Symbols.Defs) != 1 {
		t.Fatalf("indexed file = %+v", f)
	}
	d := f.Symbols.Defs[0]
	if want := d.EndByte - d.StartByte; d.BodyLen != want || d.BodyLen < 3000 {
		t.Fatalf("BodyLen = %d, want %d (from the byte offsets)", d.BodyLen, want)
	}
	if d.SimHash == 0 {
		t.Fatal("SimHash should still be derived from the source offsets")
	}
	// The retained footprint must be the source plus per-symbol overhead, not a
	// second copy of every body.
	if got := ix.RetainedBytes(); got < int64(len(src)) || got > int64(len(src))+2000 {
		t.Fatalf("RetainedBytes = %d for a %d byte file; bodies are being copied again", got, len(src))
	}
}

// Import resolution is path based, so a file indexed without symbols must stay
// reachable through importIndex. The symbol guard used to skip such files and
// silently drop them from import-based retrieval.
func TestImportedFilesResolvesSymbolLessFiles(t *testing.T) {
	ix := &Index{Files: []*IndexFile{
		{Path: "internal/pkg/util/util.go"}, // no Symbols
		{Path: "internal/other/other.go", Symbols: &FileSymbols{Path: "internal/other/other.go"}},
	}}
	ix.buildIndexes()

	got := ix.ImportedFiles([]string{"internal/pkg/util"})
	if len(got) != 1 || got[0] != 0 {
		t.Fatalf("ImportedFiles = %v, want [0] for the symbol-less file", got)
	}
}
