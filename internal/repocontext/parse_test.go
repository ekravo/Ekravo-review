package repocontext

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/odvcencio/gotreesitter/grammars"
)

func TestParseGoExtractsDefinitionsRefsAndImports(t *testing.T) {
	src := `package demo

import (
	"fmt"
	"strings"
)

const Limit = 10

var count = 1

type Store struct {
	name string
}

func Add(a, b int) int {
	fmt.Println(strings.TrimSpace("x"))
	return a + b + count
}

func (s *Store) Get(id int) string {
	return fmt.Sprint(id, Add(1, 2), Limit)
}
`
	fs, err := Parse(context.Background(), "demo.go", []byte(src), nil)
	if err != nil {
		t.Fatal(err)
	}
	if fs.Lang != "go" {
		t.Fatalf("lang = %q", fs.Lang)
	}
	want := map[string]string{"Add": "function", "Store": "type", "Get": "method", "Limit": "const", "count": "var"}
	for name, kind := range want {
		found := false
		for _, d := range fs.Defs {
			if d.Name == name {
				found = true
				if d.Kind != kind {
					t.Errorf("%s kind = %q, want %q", name, d.Kind, kind)
				}
				if d.Line == 0 || d.EndLine < d.Line {
					t.Errorf("%s has bad range %d-%d", name, d.Line, d.EndLine)
				}
			}
		}
		if !found {
			t.Errorf("missing definition %s", name)
		}
	}
	for _, imp := range []string{"fmt", "strings"} {
		found := false
		for _, got := range fs.Imports {
			if got == imp {
				found = true
			}
		}
		if !found {
			t.Errorf("missing import %s in %v", imp, fs.Imports)
		}
	}
	refs := 0
	for _, r := range fs.Refs {
		if r.Name == "TrimSpace" || r.Name == "Sprint" {
			refs++
		}
	}
	if refs < 2 {
		t.Fatalf("expected qualified refs, got %d refs", len(fs.Refs))
	}
}

func TestParseTypeScriptExtractsSymbols(t *testing.T) {
	src := `import { helper } from "./helper";

export function add(a: number, b: number): number {
  return helper(a) + b;
}

export class Box {
  value = 1;
  get(): number { return this.value; }
}
`
	fs, err := Parse(context.Background(), "box.ts", []byte(src), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, d := range fs.Defs {
		names[d.Name] = true
	}
	if !names["add"] {
		t.Fatalf("missing add in %+v", fs.Defs)
	}
	if !names["Box"] {
		t.Fatalf("missing Box in %+v", fs.Defs)
	}
	if len(fs.Refs) == 0 {
		t.Fatal("expected references")
	}
}

func TestParseRegexFallback(t *testing.T) {
	fs, err := Parse(context.Background(), "script.zzz", []byte("function HelloWorld() { return Helper(); }\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs.Defs) == 0 || fs.Defs[0].Name != "HelloWorld" {
		t.Fatalf("defs = %+v", fs.Defs)
	}
}

func TestSimHashGroupsSimilarBodies(t *testing.T) {
	a := SimHash("func Add(a int, b int) int { return a + b }")
	b := SimHash("func Add(a int, b int) int { return a + b }")
	c := SimHash("class Renderer { paint(canvas) { canvas.fillRect(0, 0, 10, 10) } }")
	if Hamming(a, b) != 0 {
		t.Fatalf("identical bodies differ: %d", Hamming(a, b))
	}
	if Hamming(a, c) <= 6 {
		t.Fatalf("unrelated bodies too close: %d", Hamming(a, c))
	}
}

func TestCleanSignatureCollapsesWhitespace(t *testing.T) {
	got := cleanSignature("func Add(a, b int)\n\tint {")
	if strings.Contains(got, "\n") || !strings.Contains(got, "func Add") {
		t.Fatalf("signature = %q", got)
	}
}

// The regex fallback runs for languages with no grammar. It must still record
// byte offsets, otherwise the index cannot build a body or a SimHash for those
// files.
func TestParseRegexFallbackSetsOffsets(t *testing.T) {
	src := "#!/bin/sh\nfunction HelloWorld() { return Helper(); }\nclass Second {}\n"
	fs, err := Parse(context.Background(), "script.zzz", []byte(src), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(fs.Defs) < 2 {
		t.Fatalf("defs = %+v", fs.Defs)
	}
	names := map[string]Symbol{}
	for _, d := range fs.Defs {
		names[d.Name] = d
	}
	for _, name := range []string{"HelloWorld", "Second"} {
		d, ok := names[name]
		if !ok {
			t.Fatalf("missing definition %s in %+v", name, fs.Defs)
		}
		if d.StartByte <= 0 || d.EndByte <= d.StartByte || d.EndByte > len(src) {
			t.Fatalf("%s offsets = %d-%d (len %d)", name, d.StartByte, d.EndByte, len(src))
		}
		body := src[d.StartByte:d.EndByte]
		if !strings.Contains(body, name) {
			t.Fatalf("%s offsets point at %q", name, body)
		}
	}
	// The second definition's offsets must land on the third line, not the
	// first, so the extractor cannot rely on match ordering.
	d := names["Second"]
	if d.Line != 3 {
		t.Fatalf("Second line = %d, want 3", d.Line)
	}
	if !strings.Contains(src[d.StartByte:d.EndByte], "class Second") {
		t.Fatalf("Second offsets point at %q", src[d.StartByte:d.EndByte])
	}
}

func TestParseRegexFallbackExportedFlag(t *testing.T) {
	fs, err := Parse(context.Background(), "script.zzz", []byte("export class Widget {}\nfunction helper() {}\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	exported := map[string]bool{}
	for _, d := range fs.Defs {
		exported[d.Name] = d.Exported
	}
	if !exported["Widget"] {
		t.Fatalf("Widget should be exported: %+v", fs.Defs)
	}
	if exported["helper"] {
		t.Fatalf("helper should not be exported: %+v", fs.Defs)
	}
}

func TestParseReturnsPromptlyWhenContextAlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	src := []byte("package demo\n\nfunc A() {}\n")
	for _, p := range []string{"a.go", "a.ts", "a.zzz"} {
		start := time.Now()
		fs, err := Parse(ctx, p, src, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%s: err = %v, want context.Canceled", p, err)
		}
		if fs != nil {
			t.Fatalf("%s: expected no symbols, got %+v", p, fs)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("%s: cancelled parse took %s", p, d)
		}
	}
}

// countingCancelContext reports context.Canceled on its limit-th Err call. It
// lets the cancellation land deterministically inside extraction, without a
// wall-clock sleep and without depending on how fast the grammar runs.
type countingCancelContext struct {
	context.Context
	mu    sync.Mutex
	calls int
	limit int
}

func (c *countingCancelContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.calls >= c.limit {
		return context.Canceled
	}
	return nil
}

func (c *countingCancelContext) Done() <-chan struct{} { return nil }

func (c *countingCancelContext) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// A cancellation that lands mid-file must abort the parse and return no
// symbols. The per-symbol context check is forced on every symbol so this is
// deterministic: without it the whole tree would be extracted and the test
// would pass even though cancellation was ignored.
func TestParseStopsWhenContextCancelledMidParse(t *testing.T) {
	previous := symbolCheckInterval.Load()
	symbolCheckInterval.Store(1)
	defer symbolCheckInterval.Store(previous)

	var b strings.Builder
	for i := 0; i < 4000; i++ {
		b.WriteString("export function helper")
		b.WriteString(strings.Repeat("x", 1))
		b.WriteString(strings.Repeat("0", 4))
		b.WriteString("(a: number, c: number): number { return a + c + ")
		b.WriteString(strings.Repeat("1", 8))
		b.WriteString("; }\n")
	}
	src := []byte(b.String())

	// Two Err calls happen before extraction (Parse and parseTree); the
	// eighth lands after a handful of symbols have been extracted.
	ctx := &countingCancelContext{Context: context.Background(), limit: 8}

	fs, err := Parse(ctx, "big.ts", src, nil)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if fs != nil {
		t.Fatalf("cancelled parse returned symbols: %+v", fs)
	}
	// No wall-clock bound: under -race the fixed 2s limit flaked while the
	// structural check below is what actually proves cancellation reached
	// the extraction loop before the 4000 symbols were processed.
	if calls := ctx.callCount(); calls < 3 || calls > 64 {
		t.Fatalf("context checked %d times; want 3..64 (cancellation reached the parse loop, not a full scan)", calls)
	}
}

// One pool exists per language and never hands back a parser for a different
// grammar. Parser identity is deliberately not asserted: sync.Pool is
// best-effort and drops a quarter of the items it is given under -race, so a
// put/get identity check is inherently flaky.
func TestParserPoolReusesParsersPerLanguage(t *testing.T) {
	entry := grammars.DetectLanguage("a.ts")
	if entry == nil || entry.Language == nil {
		t.Skip("no typescript grammar registered")
	}
	key := "test-reuse-" + strings.ToLower(entry.Name)
	first := parserPoolFor(key, entry.Language())
	if second := parserPoolFor(key, entry.Language()); first != second {
		t.Fatal("parserPoolFor created a second pool for the same language")
	}
	for i := 0; i < 4; i++ {
		parser := first.get()
		if parser == nil || parser.Language() != first.lang {
			t.Fatalf("pool %q returned parser %v for the wrong language", key, parser)
		}
		first.put(parser)
	}
}

// Concurrent workers must share one compiled tags query instead of compiling
// (and dropping) one each.
func TestCompiledQueryIsSharedAcrossWorkers(t *testing.T) {
	entry := grammars.DetectLanguage("a.ts")
	if entry == nil || entry.TagsQuery == "" {
		t.Skip("no typescript tags query registered")
	}
	want := compiledQuery(entry)
	if want == nil {
		t.Skip("tags query failed to compile")
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := compiledQuery(entry); got != want {
				t.Errorf("compiledQuery returned a different query")
			}
		}()
	}
	wg.Wait()
}
