package repocontext

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	gts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// queryCache compiles each language's shipped tags query once. gotreesitter
// bundles a tree-sitter tags.scm with its grammars, which gives Aider-style
// definition/reference captures without vendoring twenty query files.
var queryCache sync.Map // language name -> *gts.Query

// symbolCheckInterval bounds how many extracted symbols are processed between
// context checks during tree extraction. A cancelled review must stop mid-file
// instead of walking the whole tree; it is an atomic so a test can force a
// check per symbol while worker goroutines read it without a data race.
var symbolCheckInterval atomic.Int32

func init() { symbolCheckInterval.Store(512) }

// ctxCheckEvery reports ctx.Err() once every symbolCheckInterval symbols.
func ctxCheckEvery(ctx context.Context, n int) error {
	every := int(symbolCheckInterval.Load())
	if every > 0 && n%every == 0 {
		return ctx.Err()
	}
	return nil
}

// parserPools keeps one reusable Parser per language. A build parses up to
// 20k files with a handful of workers, and a fresh parser per file throws away
// the scratch and reuse state the library builds up.
//
// gotreesitter's gts.ParserPool is not used here on purpose: it hides the
// parser, and the parser's caller-owned cancellation flag is what stops a
// cancelled review mid-parse instead of burning CPU to completion.
var parserPools sync.Map // language name -> *languageParserPool

type languageParserPool struct {
	lang *gts.Language
	pool sync.Pool
}

// parserPoolFor returns the pool for one language, creating it once.
func parserPoolFor(key string, lang *gts.Language) *languageParserPool {
	if v, ok := parserPools.Load(key); ok {
		return v.(*languageParserPool)
	}
	p := &languageParserPool{lang: lang}
	p.pool.New = func() any { return gts.NewParser(lang) }
	v, _ := parserPools.LoadOrStore(key, p)
	return v.(*languageParserPool)
}

func (p *languageParserPool) get() *gts.Parser {
	if parser, ok := p.pool.Get().(*gts.Parser); ok && parser != nil && parser.Language() == p.lang {
		return parser
	}
	return gts.NewParser(p.lang)
}

func (p *languageParserPool) put(parser *gts.Parser) {
	if parser == nil {
		return
	}
	// The flag points at the caller's stack; drop it before the parser is
	// handed to the next file.
	parser.SetCancellationFlag(nil)
	p.pool.Put(parser)
}

var defNodeTypes = map[string]string{
	"function_declaration":   "function",
	"function_definition":    "function",
	"function_item":          "function",
	"method_declaration":     "method",
	"method_definition":      "method",
	"class_declaration":      "class",
	"class_definition":       "class",
	"class_specifier":        "class",
	"struct_declaration":     "type",
	"struct_item":            "type",
	"struct_specifier":       "type",
	"interface_declaration":  "interface",
	"trait_item":             "trait",
	"trait_definition":       "trait",
	"enum_declaration":       "enum",
	"enum_item":              "enum",
	"enum_specifier":         "enum",
	"type_alias_declaration": "type",
	"type_declaration":       "type",
	"record_declaration":     "type",
	"object_declaration":     "object",
	"protocol_declaration":   "interface",
	"namespace_definition":   "module",
	"mod_item":               "module",
	"impl_item":              "impl",
}

// parseTree extracts definitions and references with tree-sitter. It returns
// ErrUnsupportedLang when the grammar is unknown, so the caller can fall back.
// The tree is released before returning, and a cancelled context stops the
// parse as soon as the grammar polls its cancellation flag.
func parseTree(ctx context.Context, path string, src []byte, entry *grammars.LangEntry) (*FileSymbols, error) {
	if entry == nil || entry.Language == nil {
		return nil, ErrUnsupportedLang
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lang := entry.Language()
	pool := parserPoolFor(strings.ToLower(entry.Name), lang)
	parser := pool.get()

	// gotreesitter has no context-aware parse entry point; it polls a caller
	// owned flag instead. A watcher flips the flag when the context is done so
	// a cancelled review stops parsing instead of burning CPU to completion.
	var cancelFlag uint32
	parser.SetCancellationFlag(&cancelFlag)
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			atomic.StoreUint32(&cancelFlag, 1)
		case <-stopWatch:
		}
	}()
	defer func() {
		// Join the watcher before the parser is reused: it must never write to
		// a flag that belongs to a finished call.
		close(stopWatch)
		<-watchDone
		pool.put(parser)
	}()

	tree, err := parser.Parse(src)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, errors.New("repocontext: parser returned no tree")
	}
	// The node arena is held by the tree, so it is released only after every
	// capture has been read out of it.
	defer tree.Release()

	if reason := tree.ParseStopReason(); reason == gts.ParseStopCancelled {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}

	out := &FileSymbols{Path: path, Lang: strings.ToLower(entry.Name)}
	seenDef := map[string]bool{}
	seenRef := map[string]bool{}

	if entry.TagsQuery != "" {
		if q := compiledQuery(entry); q != nil {
			for i, match := range q.Execute(tree) {
				if err := ctxCheckEvery(ctx, i); err != nil {
					return nil, err
				}
				var nameNode *gts.Node
				var defNode *gts.Node
				defKind := ""
				var refNode *gts.Node
				refKind := ""
				for _, c := range match.Captures {
					switch {
					case strings.HasPrefix(c.Name, "name.definition."):
						nameNode = c.Node
						defKind = strings.TrimPrefix(c.Name, "name.definition.")
					case c.Name == "name" && defNode != nil:
						nameNode = c.Node
					case strings.HasPrefix(c.Name, "definition."):
						defNode = c.Node
						if defKind == "" {
							defKind = strings.TrimPrefix(c.Name, "definition.")
						}
					case strings.HasPrefix(c.Name, "name.reference."):
						refNode = c.Node
						refKind = strings.TrimPrefix(c.Name, "name.reference.")
					case strings.HasPrefix(c.Name, "reference.") && refNode == nil:
						refNode = c.Node
					}
				}
				if defNode != nil && nameNode != nil {
					addTreeDef(out, src, defNode, nameNode, defKind, lang, seenDef)
				}
				if refNode != nil {
					name := strings.TrimSpace(refNode.Text(src))
					line := int(refNode.StartPoint().Row) + 1
					if name != "" && len(name) < 200 {
						key := fmt.Sprintf("%d:%s", line, name)
						if !seenRef[key] {
							seenRef[key] = true
							out.Refs = append(out.Refs, Ref{Name: name, Line: line, Kind: refKind})
						}
					}
				}
			}
		}
	}

	// Tags queries do not exist for every grammar, and some only capture
	// definitions. Backfill definitions structurally, and identifiers as refs.
	if len(out.Defs) == 0 || len(out.Refs) == 0 {
		if err := walkGeneric(ctx, tree.RootNode(), lang, src, out, seenDef, seenRef); err != nil {
			return nil, err
		}
	}

	if len(out.Refs) > 6000 {
		out.Refs = out.Refs[:6000]
	}
	return out, nil
}

// compiledQuery returns the tags query for a language, compiling it once. A
// check-then-store would let two concurrent workers both compile the same
// query and drop one on the floor; LoadOrStore keeps a single winner.
func compiledQuery(entry *grammars.LangEntry) *gts.Query {
	key := strings.ToLower(entry.Name)
	if v, ok := queryCache.Load(key); ok {
		return v.(*gts.Query)
	}
	q, err := gts.NewQuery(entry.TagsQuery, entry.Language())
	if err != nil {
		q = nil
	}
	v, _ := queryCache.LoadOrStore(key, q)
	return v.(*gts.Query)
}

func addTreeDef(out *FileSymbols, src []byte, defNode, nameNode *gts.Node, kind string, lang *gts.Language, seen map[string]bool) {
	name := strings.TrimSpace(nameNode.Text(src))
	if name == "" || len(name) > 200 {
		return
	}
	line := int(defNode.StartPoint().Row) + 1
	key := fmt.Sprintf("%d:%s", line, name)
	if seen[key] {
		return
	}
	seen[key] = true

	if kind == "" {
		kind = "definition"
	}
	start, end := int(defNode.StartByte()), int(defNode.EndByte())
	sig := treeSignature(defNode, lang, src)
	out.Defs = append(out.Defs, Symbol{
		Name: name, Kind: kind,
		Line: line, EndLine: int(defNode.EndPoint().Row) + 1,
		StartByte: start, EndByte: end,
		Signature: sig,
		Exported:  name[0] >= 'A' && name[0] <= 'Z',
	})
}

func treeSignature(n *gts.Node, lang *gts.Language, src []byte) string {
	start := int(n.StartByte())
	end := int(n.EndByte())
	if body := n.ChildByFieldName("body", lang); body != nil {
		end = int(body.StartByte())
	}
	if start < 0 || end > len(src) || start >= end {
		return ""
	}
	return cleanSignature(string(src[start:end]))
}

func walkGeneric(ctx context.Context, root *gts.Node, lang *gts.Language, src []byte, out *FileSymbols, seenDef, seenRef map[string]bool) error {
	seen := 0
	var walk func(n *gts.Node, depth int) error
	walk = func(n *gts.Node, depth int) error {
		if n == nil || depth > 80 {
			return nil
		}
		seen++
		if err := ctxCheckEvery(ctx, seen); err != nil {
			return err
		}
		typ := n.Type(lang)
		if kind, ok := defNodeTypes[typ]; ok {
			name := n.ChildByFieldName("name", lang)
			if name == nil {
				for i := 0; i < n.NamedChildCount(); i++ {
					c := n.NamedChild(i)
					switch c.Type(lang) {
					case "identifier", "field_identifier", "type_identifier", "property_identifier", "constant":
						name = c
					}
					if name != nil {
						break
					}
				}
			}
			if name != nil {
				addTreeDef(out, src, n, name, kind, lang, seenDef)
			}
		}

		switch typ {
		case "identifier", "field_identifier", "type_identifier", "property_identifier", "constant", "variable_name":
			text := strings.TrimSpace(n.Text(src))
			line := int(n.StartPoint().Row) + 1
			if len(text) >= 2 && len(text) < 200 {
				key := fmt.Sprintf("%d:%s", line, text)
				if !seenRef[key] {
					seenRef[key] = true
					out.Refs = append(out.Refs, Ref{Name: text, Line: line, Kind: "identifier"})
				}
			}
		}

		for i := 0; i < n.NamedChildCount(); i++ {
			if err := walk(n.NamedChild(i), depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root, 0)
}
