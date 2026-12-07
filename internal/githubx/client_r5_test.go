package githubx

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
)

// newTestClient builds a PAT client pointed at srv.
func newTestClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := New(config.GitHub{Token: "t", BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func filesPayload(names []string) map[string]any {
	files := make([]map[string]any, 0, len(names))
	for _, n := range names {
		files = append(files, map[string]any{"filename": n, "status": "modified"})
	}
	return map[string]any{"files": files}
}

func seqNames(from, n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, fmt.Sprintf("f%04d.go", from+i))
	}
	return out
}

// A PR with more than 300 changed files must yield each file exactly once and
// must stop at GitHub's 300-file compare cap.
func TestCompareFilesStopsAtThreeHundredUniqueFiles(t *testing.T) {
	var mu sync.Mutex
	var pages []int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/repos/o/r/compare/base...head") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if got := r.URL.Query().Get("per_page"); got != "100" {
			t.Errorf("per_page = %q, want 100", got)
		}
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil {
			t.Errorf("bad page %q", r.URL.Query().Get("page"))
			page = 1
		}
		mu.Lock()
		pages = append(pages, page)
		mu.Unlock()

		// Every page is full, so only the 300-file cap can stop the loop.
		_ = json.NewEncoder(w).Encode(filesPayload(seqNames((page-1)*100, 100)))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	files, err := c.CompareFiles(context.Background(), "o/r", "base", "head")
	if err != nil {
		t.Fatalf("CompareFiles: %v", err)
	}
	if len(files) != compareFilesMax {
		t.Fatalf("got %d files, want %d", len(files), compareFilesMax)
	}
	seen := map[string]int{}
	for _, f := range files {
		seen[f.Filename]++
	}
	if len(seen) != compareFilesMax {
		t.Fatalf("got %d distinct files, want %d", len(seen), compareFilesMax)
	}
	for name, n := range seen {
		if n != 1 {
			t.Fatalf("%s appeared %d times", name, n)
		}
	}
	mu.Lock()
	gotPages := append([]int(nil), pages...)
	mu.Unlock()
	if len(gotPages) != 3 {
		t.Fatalf("requested pages %v, want 3 pages", gotPages)
	}
}

// GitHub's compare endpoint can repeat a page when `page` is ignored; the client
// must dedupe by filename and stop rather than append the same files forever.
func TestCompareFilesDedupesRepeatedPages(t *testing.T) {
	var mu sync.Mutex
	var calls int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(filesPayload(seqNames(0, 100)))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	files, err := c.CompareFiles(context.Background(), "o/r", "base", "head")
	if err != nil {
		t.Fatalf("CompareFiles: %v", err)
	}
	if len(files) != 100 {
		t.Fatalf("got %d files, want 100 unique", len(files))
	}
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("made %d requests, want 2 (second page adds nothing)", gotCalls)
	}
}

func TestCompareFilesStopsOnShortPage(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(filesPayload(seqNames(0, 12)))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	files, err := c.CompareFiles(context.Background(), "o/r", "base", "head")
	if err != nil {
		t.Fatalf("CompareFiles: %v", err)
	}
	if len(files) != 12 {
		t.Fatalf("got %d files, want 12", len(files))
	}
	if calls != 1 {
		t.Fatalf("made %d requests, want 1", calls)
	}
}

// Large files come back from the contents API as {"encoding":"none"} with no
// inline content; the client must fetch the blob instead of returning nothing.
func TestGetFileFetchesBlobWhenContentNotInlined(t *testing.T) {
	const body = "tone: strict\n"
	var blobPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/contents/.ekravo.yml":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"encoding": "none",
				"content":  "",
				"sha":      "blobsha1",
				"size":     len(body),
			})
		case "/repos/o/r/git/blobs/blobsha1":
			blobPath = r.URL.Path
			_ = json.NewEncoder(w).Encode(map[string]any{
				"encoding": "base64",
				"content":  base64.StdEncoding.EncodeToString([]byte(body)) + "\n",
				"size":     len(body),
			})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	data, err := c.GetFile(context.Background(), "o/r", ".ekravo.yml")
	if err != nil {
		t.Fatalf("GetFile: %v", err)
	}
	if string(data) != body {
		t.Fatalf("content = %q, want %q", data, body)
	}
	if blobPath != "/repos/o/r/git/blobs/blobsha1" {
		t.Fatalf("blob path = %q", blobPath)
	}
}

// Without a blob sha there is nothing to fall back to, so the client must report
// a typed error rather than silently returning empty bytes.
func TestGetFileWithoutSHAIsTypedError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"encoding": "none",
			"content":  "",
			"size":     4096,
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	data, err := c.GetFile(context.Background(), "o/r", "big.go")
	if !errors.Is(err, ErrMissingContent) {
		t.Fatalf("err = %v, want ErrMissingContent", err)
	}
	if len(data) != 0 {
		t.Fatalf("data = %q, want no bytes", data)
	}
}

func TestGetFileRejectsUnknownEncoding(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"encoding": "utf-16", "content": "x", "sha": "s"})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	if _, err := c.GetFile(context.Background(), "o/r", "f.txt"); !errors.Is(err, ErrUnsupportedEncoding) {
		t.Fatalf("err = %v, want ErrUnsupportedEncoding", err)
	}
}

// CreateReviewComment is the per-comment fallback used when a batched review
// is rejected. It must pin the reviewed commit and send the anchor fields.
func TestCreateReviewCommentPostsIndividualComment(t *testing.T) {
	var got struct {
		Body     string `json:"body"`
		CommitID string `json:"commit_id"`
		Path     string `json:"path"`
		Line     int    `json:"line"`
		Side     string `json:"side"`
	}
	var posts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/o/r/pulls/3/comments" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		atomic.AddInt32(&posts, 1)
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 55})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	id, err := c.CreateReviewComment(context.Background(), "o/r", 3, "sha-3", ReviewComment{
		Path: "a.go", Line: 4, Side: "RIGHT", Body: "inline body",
	})
	if err != nil {
		t.Fatalf("CreateReviewComment: %v", err)
	}
	if id != 55 || atomic.LoadInt32(&posts) != 1 {
		t.Fatalf("id/posts = %d/%d", id, posts)
	}
	if got.Body != "inline body" || got.CommitID != "sha-3" || got.Path != "a.go" || got.Line != 4 || got.Side != "RIGHT" {
		t.Fatalf("posted body = %+v", got)
	}
}

// A retried POST could create a duplicate review or comment, so writes must be
// attempted exactly once even when the server errors.
func TestPostIsNotRetried(t *testing.T) {
	cases := []struct {
		name string
		path string
		call func(c *Client) error
	}{
		{
			name: "review",
			path: "/repos/o/r/pulls/1/reviews",
			call: func(c *Client) error {
				_, err := c.CreateReview(context.Background(), "o/r", 1, ReviewRequest{Event: "COMMENT", Body: "hi"})
				return err
			},
		},
		{
			name: "issue comment",
			path: "/repos/o/r/issues/1/comments",
			call: func(c *Client) error {
				_, err := c.CreateIssueComment(context.Background(), "o/r", 1, "hi")
				return err
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var posts int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				atomic.AddInt32(&posts, 1)
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "bad gateway"})
			}))
			defer srv.Close()

			c := newTestClient(t, srv)
			if err := tc.call(c); err == nil {
				t.Fatal("expected the 502 to surface as an error")
			}
			if got := atomic.LoadInt32(&posts); got != 1 {
				t.Fatalf("POST sent %d times, want exactly 1", got)
			}
		})
	}
}

// Reads stay retryable.
func TestGetIsRetriedOnServerError(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&calls, 1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "boom"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"number": 1, "title": "ok"})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	pr, err := c.GetPullRequest(context.Background(), "o/r", 1)
	if err != nil {
		t.Fatalf("GetPullRequest: %v", err)
	}
	if pr.Title != "ok" {
		t.Fatalf("title = %q", pr.Title)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("GET sent %d times, want 3", got)
	}
}

func TestRateLimitIsRetriedAndCounted(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		headers map[string]string
	}{
		{
			name:    "429",
			status:  http.StatusTooManyRequests,
			headers: map[string]string{"Retry-After": "1"},
		},
		{
			name:    "403 exhausted quota",
			status:  http.StatusForbidden,
			headers: map[string]string{"X-RateLimit-Remaining": "0", "Retry-After": "1"},
		},
		{
			name:   "403 secondary limit body",
			status: http.StatusForbidden,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if atomic.AddInt32(&calls, 1) == 1 {
					for k, v := range tc.headers {
						w.Header().Set(k, v)
					}
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(map[string]string{
						"message": "You have exceeded a secondary rate limit",
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"number": 1, "title": "ok"})
			}))
			defer srv.Close()

			c := newTestClient(t, srv)
			if _, err := c.GetPullRequest(context.Background(), "o/r", 1); err != nil {
				t.Fatalf("GetPullRequest: %v", err)
			}
			if got := atomic.LoadInt32(&calls); got != 2 {
				t.Fatalf("GET sent %d times, want 2 (one retry)", got)
			}
			if got := c.RateLimitRetries(); got != 1 {
				t.Fatalf("RateLimitRetries = %d, want 1", got)
			}
		})
	}
}

// A rate-limited write is counted but never retried, so it cannot double-write.
func TestRateLimitedPostIsCountedButNotRetried(t *testing.T) {
	var posts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&posts, 1)
		w.Header().Set("Retry-After", "1")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "rate limited"})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	if _, err := c.CreateReview(context.Background(), "o/r", 1, ReviewRequest{Event: "COMMENT"}); err == nil {
		t.Fatal("expected the rate limit to surface as an error")
	}
	if got := atomic.LoadInt32(&posts); got != 1 {
		t.Fatalf("POST sent %d times, want 1", got)
	}
	if got := c.RateLimitRetries(); got != 1 {
		t.Fatalf("RateLimitRetries = %d, want 1", got)
	}
}

// Concurrent token requests must mint one installation token, not one per
// caller.
// parkedContext signals the first time Done is requested. A coalesced caller
// calls Done exactly when it parks on an in-flight request, so tests can wait
// for that instead of sleeping and hoping the goroutine is scheduled.
type parkedContext struct {
	context.Context
	once   sync.Once
	parked chan struct{}
}

func newParkedContext() *parkedContext {
	return &parkedContext{Context: context.Background(), parked: make(chan struct{})}
}

func (p *parkedContext) Done() <-chan struct{} {
	p.once.Do(func() { close(p.parked) })
	return p.Context.Done()
}

func TestConcurrentTokenRequestsMintOnce(t *testing.T) {
	var mints int32
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/installations/7/access_tokens" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if atomic.AddInt32(&mints, 1) == 1 {
			// Hold the first mint open until every follower has parked.
			close(started)
			<-release
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "inst-token",
			"expires_at": time.Now().Add(time.Hour),
		})
	}))
	defer srv.Close()

	c, err := New(config.GitHub{AppID: 42, PrivateKeyPEM: testKeyPEM(t), BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	leaderErr := make(chan error, 1)
	go func() {
		tok, err := c.installationToken(context.Background(), 7)
		if err == nil && tok != "inst-token" {
			err = fmt.Errorf("leader token = %q", tok)
		}
		leaderErr <- err
	}()
	<-started

	const followers = 11
	ctxs := make([]*parkedContext, followers)
	for i := range ctxs {
		ctxs[i] = newParkedContext()
	}
	var wg sync.WaitGroup
	errs := make(chan error, followers)
	for i := 0; i < followers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tok, err := c.installationToken(ctxs[i], 7)
			if err != nil {
				errs <- err
				return
			}
			if tok != "inst-token" {
				errs <- fmt.Errorf("token = %q", tok)
			}
		}(i)
	}
	for i := 0; i < followers; i++ {
		select {
		case <-ctxs[i].parked:
		case <-time.After(2 * time.Second):
			t.Fatalf("caller %d never parked on the in-flight mint", i)
		}
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent mint: %v", err)
	}
	if err := <-leaderErr; err != nil {
		t.Fatalf("leader: %v", err)
	}
	if got := atomic.LoadInt32(&mints); got != 1 {
		t.Fatalf("minted %d tokens, want 1", got)
	}

	// The cached token keeps serving later callers.
	if _, err := c.installationToken(context.Background(), 7); err != nil {
		t.Fatalf("cached token: %v", err)
	}
	if got := atomic.LoadInt32(&mints); got != 1 {
		t.Fatalf("minted %d tokens after cache hit, want 1", got)
	}
}

// A leader whose own context is cancelled must not fail the waiters that
// coalesced behind its token mint.
func TestCancelledLeaderStillMintsForWaiter(t *testing.T) {
	var mints int32
	started := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/app/installations/7/access_tokens" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if atomic.AddInt32(&mints, 1) == 1 {
			close(started)
			<-release
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "inst-token",
			"expires_at": time.Now().Add(time.Hour),
		})
	}))
	defer srv.Close()

	c, err := New(config.GitHub{AppID: 42, PrivateKeyPEM: testKeyPEM(t), BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := c.installationToken(leaderCtx, 7)
		leaderErr <- err
	}()
	<-started
	// The leader's request is now in flight; cancelling it must not abort the
	// shared mint.
	cancelLeader()

	waiterCtx := newParkedContext()
	waiter := make(chan struct{})
	var (
		waiterToken string
		waiterErr   error
	)
	go func() {
		defer close(waiter)
		waiterToken, waiterErr = c.installationToken(waiterCtx, 7)
	}()
	// Release only after the waiter has provably parked on the in-flight mint.
	select {
	case <-waiterCtx.parked:
	case <-time.After(2 * time.Second):
		t.Fatal("waiter never parked on the in-flight mint")
	}
	close(release)
	<-waiter
	<-leaderErr

	if waiterErr != nil {
		t.Fatalf("waiter err = %v, want the shared token", waiterErr)
	}
	if waiterToken != "inst-token" {
		t.Fatalf("waiter token = %q, want inst-token", waiterToken)
	}
	if got := atomic.LoadInt32(&mints); got != 1 {
		t.Fatalf("minted %d tokens, want 1", got)
	}
}

// The installation lookup has the same leader-cancellation hazard as the token
// mint: a cancelled leader must not fail a waiter with a live context.
func TestCancelledLeaderStillResolvesInstallationForWaiter(t *testing.T) {
	var installs int32
	started := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/installation" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if atomic.AddInt32(&installs, 1) == 1 {
			close(started)
			<-release
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 7})
	}))
	defer srv.Close()

	c, err := New(config.GitHub{AppID: 42, PrivateKeyPEM: testKeyPEM(t), BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := c.installationForRepo(leaderCtx, "o/r")
		leaderErr <- err
	}()
	<-started
	cancelLeader()

	waiterCtx := newParkedContext()
	waiter := make(chan struct{})
	var (
		waiterID  int64
		waiterErr error
	)
	go func() {
		defer close(waiter)
		waiterID, waiterErr = c.installationForRepo(waiterCtx, "o/r")
	}()
	select {
	case <-waiterCtx.parked:
	case <-time.After(2 * time.Second):
		t.Fatal("waiter never parked on the in-flight installation lookup")
	}
	close(release)
	<-waiter
	<-leaderErr

	if waiterErr != nil {
		t.Fatalf("waiter err = %v, want the shared installation", waiterErr)
	}
	if waiterID != 7 {
		t.Fatalf("waiter installation = %d, want 7", waiterID)
	}
	if got := atomic.LoadInt32(&installs); got != 1 {
		t.Fatalf("installation lookups = %d, want 1", got)
	}
}

// An oversized response must be rejected with a typed error instead of being
// decoded as truncated JSON.
func TestOversizedResponseIsTypedError(t *testing.T) {
	const limit = 64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		size := limit
		if strings.HasSuffix(r.URL.Path, "/over") {
			size = limit + 1
		}
		_, _ = w.Write(bytes.Repeat([]byte("a"), size))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	var out struct{}
	if err := c.requestLimited(context.Background(), http.MethodGet, "/under", nil, nil, limit); err != nil {
		t.Fatalf("body at the cap: %v, want no error", err)
	}
	err := c.requestLimited(context.Background(), http.MethodGet, "/over", nil, &out, limit)
	if !errors.Is(err, errResponseTooLarge) {
		t.Fatalf("err = %v, want errResponseTooLarge", err)
	}
}

// GetFile escapes each path segment, so a repo-controlled file name cannot
// rewrite the authenticated request URL.
func TestGetFileEscapesPath(t *testing.T) {
	var gotURI string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.RequestURI
		_ = json.NewEncoder(w).Encode(map[string]any{
			"encoding": "base64",
			"content":  base64.StdEncoding.EncodeToString([]byte("ok")),
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	if _, err := c.GetFile(context.Background(), "o/r", "a?ref=other/b#c/d e.txt"); err != nil {
		t.Fatalf("GetFile: %v", err)
	}
	want := "/repos/o/r/contents/a%3Fref=other/b%23c/d%20e.txt"
	if gotURI != want {
		t.Fatalf("request URI = %q, want %q", gotURI, want)
	}
}

// Concurrent repo requests must resolve the installation and mint the token
// once, not once per caller.
func TestConcurrentRepoRequestsResolveInstallationOnce(t *testing.T) {
	var installs, mints int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/installation":
			atomic.AddInt32(&installs, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 7})
		case "/app/installations/7/access_tokens":
			atomic.AddInt32(&mints, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      "inst-token",
				"expires_at": time.Now().Add(time.Hour),
			})
		case "/repos/o/r/pulls/1":
			if got := r.Header.Get("Authorization"); got != "Bearer inst-token" {
				t.Errorf("authorization = %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 1, "title": "ok"})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c, err := New(config.GitHub{AppID: 42, PrivateKeyPEM: testKeyPEM(t), BaseURL: srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const callers = 10
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	start := make(chan struct{})
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := c.GetPullRequest(context.Background(), "o/r", 1); err != nil {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent request: %v", err)
	}
	if got := atomic.LoadInt32(&installs); got != 1 {
		t.Fatalf("installation lookups = %d, want 1", got)
	}
	if got := atomic.LoadInt32(&mints); got != 1 {
		t.Fatalf("token mints = %d, want 1", got)
	}
}
