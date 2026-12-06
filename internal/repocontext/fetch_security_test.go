package repocontext

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/diff"
)

// ---------------------------------------------------------------------------
// ref validation and cache-root confinement (engine.go)
// ---------------------------------------------------------------------------

func TestValidateRef(t *testing.T) {
	valid := []string{
		"main",
		"refs/heads/feature-x",
		"v1.2.3",
		"release/2024.01",
		"0123456789abcdef0123456789abcdef01234567",
		"abc1234",
		"ABC1234",
	}
	for _, ref := range valid {
		if err := validateRef(ref); err != nil {
			t.Errorf("validateRef(%q) = %v, want nil", ref, err)
		}
	}

	invalid := []string{
		"",
		"-main",
		"--upload-pack=touch /tmp/pwned",
		"--output=/tmp/x",
		"../../etc",
		"refs/../main",
		"refs/heads/x..y",
		"a b",
		"a;rm -rf /",
		"a=b",
		"a:b",
		"a\\b",
		"/main",
		"main/",
		"a//b",
		"refs/heads/.",
		"main\n",
		"main\x00",
		strings.Repeat("a", 256),
	}
	for _, ref := range invalid {
		if err := validateRef(ref); err == nil {
			t.Errorf("validateRef(%q) = nil, want error", ref)
		}
	}
}

func TestRepoDirConfinesPaths(t *testing.T) {
	eng := &Engine{opts: Options{CacheDir: t.TempDir()}}
	root := eng.cacheRoot()

	for _, sha := range []string{"../../etc", "..", "-main", "--upload-pack=x", "refs/../main", ""} {
		if _, err := eng.repoDir("o/r", sha); err == nil {
			t.Errorf("repoDir accepted sha %q", sha)
		}
	}

	dir, err := eng.repoDir("../../etc", "main")
	if err != nil {
		t.Fatalf("repoDir(../../etc, main) = %v", err)
	}
	if !within(root, dir) {
		t.Fatalf("repoDir escaped cache root: %q", dir)
	}
	if strings.Contains(dir, "..") {
		t.Fatalf("repoDir kept traversal segments: %q", dir)
	}
}

func TestRemoveRepoDirConfinesToCacheRoot(t *testing.T) {
	base := t.TempDir()
	eng := &Engine{opts: Options{CacheDir: filepath.Join(base, "cache")}}
	root := eng.cacheRoot()

	outside := filepath.Join(base, "victim")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(eng.opts.CacheDir, "victim")
	if err := os.MkdirAll(sibling, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, dir := range []string{outside, sibling, root, filepath.Join(root, "..", "victim")} {
		if err := eng.removeRepoDir(dir); err == nil {
			t.Errorf("removeRepoDir(%q) = nil, want error", dir)
		}
	}
	for _, dir := range []string{outside, sibling} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("%q was removed: %v", dir, err)
		}
	}

	inside := filepath.Join(root, "o__r", "abc1234")
	if err := os.MkdirAll(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := eng.removeRepoDir(inside); err != nil {
		t.Fatalf("removeRepoDir(%q) = %v", inside, err)
	}
	if _, err := os.Stat(inside); !os.IsNotExist(err) {
		t.Fatalf("cached repo dir was not removed: %v", err)
	}
}

func TestEngineRejectsTraversalSHABeforeRemovingAnything(t *testing.T) {
	base := t.TempDir()
	cacheDir := filepath.Join(base, "cache")
	// A directory that a "../.." SHA would resolve to when joined under the
	// cache root. It looks like a cached repo, so a naive build would delete it.
	victim := filepath.Join(cacheDir, "victim")
	if err := os.MkdirAll(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(victim, manifestName), []byte(`{"repo":"o/r"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(victim, "keep.go")
	if err := os.WriteFile(keep, []byte("package keep\n\nfunc Keep() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	src := &fakeSource{tarball: makeTar(t, "o-r-sha/", map[string]string{"a.go": "package a\n"})}
	opts := DefaultOptions()
	opts.CacheDir = cacheDir
	opts.Fetch = "tarball"
	opts.MinDiffChars = 0
	eng := New(src, opts, nil, nil)

	// The repo dir for sha "../../victim" would be cacheDir/victim.
	sha := "../../victim"
	if _, err := eng.repoDir("o/r", sha); err == nil {
		t.Fatalf("repoDir accepted traversal sha %q", sha)
	}

	f, err := diff.ParseFilePatch("a.go", "modified", "@@ -1,1 +1,2 @@\n package a\n+func A() {}\n")
	if err != nil {
		t.Fatal(err)
	}
	text, stats := eng.Context(context.Background(), "o/r", sha, []*diff.File{f})
	if text != "" {
		t.Fatalf("context = %q, want empty", text)
	}
	if !stats.Partial {
		t.Fatalf("stats = %+v, want Partial", stats)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("directory outside the cache root was removed: %v", err)
	}
	if src.calls.Load() != 0 {
		t.Fatalf("tarball fetched for an invalid sha: %d", src.calls.Load())
	}
}

// ---------------------------------------------------------------------------
// tarball extraction (fetch_tar.go)
// ---------------------------------------------------------------------------

// makeTarNames builds a gzipped tarball from fully-specified entry names.
func makeTarNames(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range entries {
		hdr := &tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestArchivePathRejectsUnsafeNames(t *testing.T) {
	cases := map[string]string{
		"repo-sha/pkg/a.go":     "pkg/a.go",
		"repo-sha/a.go":         "a.go",
		"repo-sha/../evil.go":   "",
		"repo-sha/../../evil":   "",
		"../evil.go":            "",
		"a/../../b.go":          "",
		"/etc/passwd":           "",
		"/":                     "",
		".":                     "",
		"":                      "",
		"repo-sha/pkg/..foo.go": "pkg/..foo.go",
	}
	for in, want := range cases {
		if got := archivePath(in); got != want {
			t.Errorf("archivePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFetchTarballRejectsAbsoluteAndParentEntries(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "repo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := &fakeSource{tarball: makeTarNames(t, map[string]string{
		"repo-sha/pkg/ok.go":          "package pkg\n\nfunc A() {}\n",
		"repo-sha/../../evil.go":      "package evil\n",
		"repo-sha/../evil2.go":        "package evil\n",
		"/etc/ekravo-evil.go":         "package evil\n",
		"repo-sha/pkg/../../evil3.go": "package evil\n",
	})}
	if err := fetchTarball(context.Background(), src, "o/r", "sha", dir, DefaultOptions()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "pkg", "ok.go")); err != nil {
		t.Fatalf("valid file missing: %v", err)
	}
	for _, name := range []string{"evil.go", "evil2.go", "evil3.go"} {
		if _, err := os.Stat(filepath.Join(parent, name)); !os.IsNotExist(err) {
			t.Fatalf("%s escaped the extraction dir: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s was extracted inside the repo: %v", name, err)
		}
	}
}

func TestFetchTarballRejectsBomb(t *testing.T) {
	dir := t.TempDir()
	entries := map[string]string{}
	for i := 0; i < 5; i++ {
		entries[fmt.Sprintf("repo-sha/big%d.go", i)] = strings.Repeat("x", 1<<20)
	}
	src := &fakeSource{tarball: makeTarNames(t, entries)}

	opts := DefaultOptions()
	opts.MaxRepoMB = 1 // 4 MiB of uncompressed output allowed
	opts.MaxFileKB = 2048

	err := fetchTarball(context.Background(), src, "o/r", "sha", dir, opts)
	if err == nil {
		t.Fatal("fetchTarball accepted an archive over the uncompressed cap")
	}
	if !errors.Is(err, errTooLarge) {
		t.Fatalf("err = %v, want errTooLarge", err)
	}
	written := 0
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			written++
		}
		return nil
	})
	if written != 4 {
		t.Fatalf("extracted %d files, want 4 (cap is 4 MiB of 1 MiB entries)", written)
	}
}

func TestFetchTarballSkipsOversizeEntry(t *testing.T) {
	dir := t.TempDir()
	src := &fakeSource{tarball: makeTarNames(t, map[string]string{
		"repo-sha/big.go":   strings.Repeat("y", 2048),
		"repo-sha/small.go": "package small\n",
	})}
	opts := DefaultOptions()
	opts.MaxFileKB = 1
	if err := fetchTarball(context.Background(), src, "o/r", "sha", dir, opts); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "small.go")); err != nil {
		t.Fatalf("small file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "big.go")); !os.IsNotExist(err) {
		t.Fatalf("oversize entry was extracted: %v", err)
	}
}

func TestFetchTarballHonoursCancellation(t *testing.T) {
	dir := t.TempDir()
	src := &fakeSource{tarball: makeTar(t, "repo-sha/", map[string]string{"a.go": "package a\n"})}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := fetchTarball(ctx, src, "o/r", "sha", dir, DefaultOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestFetchTarballRejectsBadRef(t *testing.T) {
	src := &fakeSource{}
	err := fetchTarball(context.Background(), src, "o/r", "--upload-pack=/bin/sh", t.TempDir(), DefaultOptions())
	if err == nil {
		t.Fatal("fetchTarball accepted an option-like ref")
	}
	if src.calls.Load() != 0 {
		t.Fatalf("tarball downloaded despite an invalid ref: %d", src.calls.Load())
	}
}

// ---------------------------------------------------------------------------
// git fetch (fetch_git.go)
// ---------------------------------------------------------------------------

// gitShim installs a fake git on PATH that records its arguments. It returns
// the log file path.
func gitShim(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "git.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$EKRAVO_GIT_LOG\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(binDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EKRAVO_GIT_LOG", logPath)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

func TestFetchGitRejectsOptionLikeRef(t *testing.T) {
	logPath := gitShim(t)
	for _, ref := range []string{"--upload-pack=/bin/sh -c id", "--output=/tmp/x", "-omain"} {
		dir := t.TempDir()
		err := fetchGit(context.Background(), &fakeSource{}, "o/r", ref, dir, nil)
		if err == nil {
			t.Fatalf("fetchGit accepted ref %q", ref)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("fetchGit ran git for ref %q: %v", ref, entries)
		}
	}
	if data, err := os.ReadFile(logPath); err == nil && len(bytes.TrimSpace(data)) > 0 {
		t.Fatalf("git was invoked with an unsafe ref:\n%s", data)
	}
}

func TestFetchGitTerminatesOptionsBeforeRef(t *testing.T) {
	logPath := gitShim(t)
	dir := t.TempDir()
	if err := fetchGit(context.Background(), &fakeSource{}, "o/r", "refs/heads/main", dir, []string{"pkg/a.go"}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var fetchLine string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.HasPrefix(line, "fetch ") {
			fetchLine = line
		}
	}
	if fetchLine == "" {
		t.Fatalf("no fetch command recorded:\n%s", data)
	}
	if !strings.HasSuffix(fetchLine, "origin -- refs/heads/main") {
		t.Fatalf("fetch did not terminate options before the ref: %q", fetchLine)
	}
}

// ---------------------------------------------------------------------------
// API fetch (fetch_api.go)
// ---------------------------------------------------------------------------

type apiSource struct {
	mu       sync.Mutex
	tree     []TreeEntry
	files    map[string]string
	fail     map[string]error
	treeErrs error
	treeCall int
	fileCall int
}

func (a *apiSource) RepoSizeKB(context.Context, string) (int, error) { return 10, nil }

func (a *apiSource) Tarball(context.Context, string, string, io.Writer) error {
	return errors.New("tarball unavailable")
}

func (a *apiSource) Tree(context.Context, string, string) ([]TreeEntry, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.treeCall++
	if a.treeErrs != nil {
		return nil, a.treeErrs
	}
	return a.tree, nil
}

func (a *apiSource) FileAt(_ context.Context, _, p, _ string) ([]byte, error) {
	a.mu.Lock()
	a.fileCall++
	a.mu.Unlock()
	if err, ok := a.fail[p]; ok {
		return nil, err
	}
	body, ok := a.files[p]
	if !ok {
		return nil, fmt.Errorf("%s: not found", p)
	}
	return []byte(body), nil
}

func (a *apiSource) GitAuth(context.Context, string) (string, error) { return "", nil }
func (a *apiSource) WebBaseURL() string                              { return "https://github.com" }

func (a *apiSource) calls() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fileCall
}

func TestFetchAPIReturnsPartialSuccess(t *testing.T) {
	dir := t.TempDir()
	src := &apiSource{
		tree: []TreeEntry{
			{Path: "a.go", Size: 20},
			{Path: "b.go", Size: 20},
			{Path: "c.go", Size: 20},
		},
		files: map[string]string{
			"a.go": "package a\n\nfunc A() {}\n",
			"c.go": "package c\n\nfunc C() {}\n",
		},
		fail: map[string]error{"b.go": errors.New("boom")},
	}
	err := fetchAPI(context.Background(), src, "o/r", "abc1234", dir, []string{"a.go", "b.go", "c.go"}, DefaultOptions())
	if err == nil {
		t.Fatal("fetchAPI = nil, want a partial error")
	}
	if !isPartialFetch(err) {
		t.Fatalf("err = %v, want a partialFetchError", err)
	}
	var partial *partialFetchError
	if !errors.As(err, &partial) {
		t.Fatalf("err = %v, want a partialFetchError", err)
	}
	if partial.Wrote != 2 || partial.Failed != 1 {
		t.Fatalf("partial = %+v, want 2 written and 1 failed", partial)
	}
	if !strings.Contains(err.Error(), "b.go") {
		t.Fatalf("err = %v, want it to name b.go", err)
	}
	for _, name := range []string{"a.go", "c.go"} {
		if _, statErr := os.Stat(filepath.Join(dir, name)); statErr != nil {
			t.Fatalf("successful file %s was discarded: %v", name, statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(dir, "b.go")); !os.IsNotExist(statErr) {
		t.Fatalf("failed file was written: %v", statErr)
	}
}

func TestFetchAPIFailsWhenEveryFileFails(t *testing.T) {
	dir := t.TempDir()
	src := &apiSource{
		tree:  []TreeEntry{{Path: "a.go", Size: 20}},
		fail:  map[string]error{"a.go": errors.New("boom")},
		files: map[string]string{},
	}
	err := fetchAPI(context.Background(), src, "o/r", "abc1234", dir, []string{"a.go"}, DefaultOptions())
	if err == nil {
		t.Fatal("fetchAPI = nil, want an error")
	}
	if isPartialFetch(err) {
		t.Fatalf("err = %v, want a plain error", err)
	}
}

func TestFetchAPICapsAggregateBytes(t *testing.T) {
	dir := t.TempDir()
	body := strings.Repeat("z", 400<<10)
	src := &apiSource{
		tree: []TreeEntry{
			{Path: "a.go", Size: len(body)},
			{Path: "b.go", Size: len(body)},
			{Path: "c.go", Size: len(body)},
		},
		files: map[string]string{"a.go": body, "b.go": body, "c.go": body},
	}
	opts := DefaultOptions()
	opts.MaxRepoMB = 1 // aggregate cap becomes 1 MiB
	err := fetchAPI(context.Background(), src, "o/r", "abc1234", dir, []string{"a.go", "b.go", "c.go"}, opts)
	if err == nil {
		t.Fatal("fetchAPI = nil, want a size-limit error")
	}
	if !errors.Is(err, errAPITooLarge) {
		t.Fatalf("err = %v, want errAPITooLarge", err)
	}
	if !strings.Contains(err.Error(), "aggregate limit") {
		t.Fatalf("err = %v, want it to mention the aggregate limit", err)
	}
	var partial *partialFetchError
	if !errors.As(err, &partial) {
		t.Fatalf("err = %v, want a partialFetchError", err)
	}
	if partial.Wrote != 2 || partial.Failed != 1 {
		t.Fatalf("partial = %+v, want 2 written and 1 rejected", partial)
	}
}

func TestFetchAPICapsPerFileBytes(t *testing.T) {
	dir := t.TempDir()
	src := &apiSource{
		tree: []TreeEntry{
			{Path: "big.go", Size: 10},
			{Path: "ok.go", Size: 10},
		},
		files: map[string]string{
			"big.go": strings.Repeat("q", 2<<20),
			"ok.go":  "package ok\n",
		},
	}
	opts := DefaultOptions()
	opts.MaxFileKB = 512
	err := fetchAPI(context.Background(), src, "o/r", "abc1234", dir, []string{"big.go", "ok.go"}, opts)
	if err == nil {
		t.Fatal("fetchAPI = nil, want a per-file size error")
	}
	if !errors.Is(err, errAPITooLarge) {
		t.Fatalf("err = %v, want errAPITooLarge", err)
	}
	if !strings.Contains(err.Error(), "big.go") {
		t.Fatalf("err = %v, want it to name big.go", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "ok.go")); statErr != nil {
		t.Fatalf("successful file was discarded: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "big.go")); !os.IsNotExist(statErr) {
		t.Fatalf("oversize file was written: %v", statErr)
	}
}

func TestFetchAPIRejectsEscapingPath(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "repo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := &apiSource{
		tree:  []TreeEntry{{Path: "../evil.go", Size: 10}},
		files: map[string]string{"../evil.go": "package evil\n"},
	}
	err := fetchAPI(context.Background(), src, "o/r", "abc1234", dir, []string{"../evil.go"}, DefaultOptions())
	if err == nil {
		t.Fatal("fetchAPI = nil, want an escape error")
	}
	if _, statErr := os.Stat(filepath.Join(parent, "evil.go")); !os.IsNotExist(statErr) {
		t.Fatalf("path escaped the repo dir: %v", statErr)
	}
}

func TestFetchAPIHonoursCancellation(t *testing.T) {
	src := &apiSource{tree: []TreeEntry{{Path: "a.go", Size: 10}}, files: map[string]string{"a.go": "package a\n"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := fetchAPI(ctx, src, "o/r", "abc1234", t.TempDir(), []string{"a.go"}, DefaultOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if src.calls() != 0 {
		t.Fatalf("FileAt called after cancellation: %d", src.calls())
	}
}

func TestFetchAPIRejectsBadRef(t *testing.T) {
	src := &apiSource{tree: []TreeEntry{{Path: "a.go", Size: 10}}, files: map[string]string{"a.go": "package a\n"}}
	err := fetchAPI(context.Background(), src, "o/r", "--upload-pack=/bin/sh", t.TempDir(), []string{"a.go"}, DefaultOptions())
	if err == nil {
		t.Fatal("fetchAPI accepted an option-like ref")
	}
	if src.treeCall != 0 {
		t.Fatalf("tree listed despite an invalid ref: %d", src.treeCall)
	}
}

// ---------------------------------------------------------------------------
// engine integration: a partial fetch still produces an index
// ---------------------------------------------------------------------------

func TestEngineBuildsIndexFromPartialAPIFetch(t *testing.T) {
	cacheDir := t.TempDir()
	src := &apiSource{
		tree: []TreeEntry{
			{Path: "changed.go", Size: 40},
			{Path: "caller.go", Size: 40},
			{Path: "broken.go", Size: 40},
		},
		files: map[string]string{
			"changed.go": "package demo\n\nfunc Target() {}\n",
			"caller.go":  "package demo\n\nfunc Caller() { Target() }\n",
		},
		fail: map[string]error{"broken.go": errors.New("boom")},
	}
	opts := DefaultOptions()
	opts.CacheDir = cacheDir
	opts.Fetch = "api"
	opts.Timeout = 5 * time.Second
	eng := New(src, opts, nil, nil)

	ix, _, err := eng.build(context.Background(), "o/r", "abc1234",
		[]string{"changed.go", "caller.go", "broken.go"})
	if err != nil {
		t.Fatalf("build = %v, want a partial index instead", err)
	}
	if ix == nil || len(ix.Files) != 2 {
		t.Fatalf("index files = %d, want 2", len(ix.Files))
	}
	if !ix.Partial {
		t.Fatalf("index is not marked partial: %+v", ix)
	}
	if ix.Source != "api" {
		t.Fatalf("index source = %q, want api", ix.Source)
	}
}

// A repository-controlled directory name must never be read as a
// sparse-checkout flag.
func TestSparseDirsSkipsOptionLikeDirs(t *testing.T) {
	got := sparseDirs([]string{"--all/x.go", "-x/y.go", "pkg/a.go", "pkg/b.go"})
	if len(got) != 1 || got[0] != "pkg" {
		t.Fatalf("sparseDirs = %v, want [pkg]", got)
	}
}

func TestFetchGitSparseCheckoutTerminatesOptions(t *testing.T) {
	logPath := gitShim(t)
	dir := t.TempDir()
	err := fetchGit(context.Background(), &fakeSource{}, "o/r", "refs/heads/main", dir,
		[]string{"--all/x.go", "-x/y.go", "pkg/a.go"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	var sparseLine string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.HasPrefix(line, "sparse-checkout set") {
			sparseLine = line
		}
	}
	if sparseLine != "sparse-checkout set -- pkg" {
		t.Fatalf("sparse-checkout args = %q, want \"sparse-checkout set -- pkg\"", sparseLine)
	}
}
