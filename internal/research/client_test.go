package research

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSearchSendsContractAndCaches(t *testing.T) {
	var calls atomic.Int32
	var gotUA, gotAuth string
	var gotBody searchRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		gotUA = r.Header.Get("User-Agent")
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"object":"web.search","query":"go 1.26 os.Root",
			"answer":"os.Root exists since Go 1.24.",
			"results":[
				{"title":"Go docs","url":"https://pkg.go.dev/os#Root","content":"Root is a directory handle."}
			],
			"usage":{"searches":1,"search_cost_credits":0.004}
		}`))
	}))
	defer srv.Close()

	c := New(Options{BaseURL: srv.URL, APIKey: "ekravo_test", Timeout: 5 * time.Second, MaxResults: 3})
	res, err := c.Search(context.Background(), "go 1.26 os.Root")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}

	if gotUA == "" {
		t.Error("missing User-Agent; Cloudflare rejects requests without one")
	}
	if gotAuth != "Bearer ekravo_test" {
		t.Errorf("authorization = %q", gotAuth)
	}
	if gotBody.Query != "go 1.26 os.Root" || gotBody.MaxResults != 3 || gotBody.SearchDepth != "fast" {
		t.Errorf("request body = %+v", gotBody)
	}
	if len(res.Sources) != 1 || res.Sources[0].URL != "https://pkg.go.dev/os#Root" {
		t.Fatalf("sources = %+v", res.Sources)
	}
	if res.Credits != 0.004 {
		t.Errorf("credits = %v", res.Credits)
	}

	if _, err := c.Search(context.Background(), "go 1.26 os.Root"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Errorf("server calls = %d, want 1 (cached)", calls.Load())
	}
}

func TestSearchErrorsAreNotSilent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"web search not enabled","code":"forbidden"}}`, http.StatusForbidden)
	}))
	defer srv.Close()

	c := New(Options{BaseURL: srv.URL, APIKey: "k"})
	_, err := c.Search(context.Background(), "some specific query")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err = %v, want HTTP 403", err)
	}
}

func TestSearchDisabledWithoutConfiguration(t *testing.T) {
	c := New(Options{})
	if _, err := c.Search(context.Background(), "a long enough query"); err != ErrDisabled {
		t.Fatalf("err = %v, want ErrDisabled", err)
	}
}

func TestValidateBaseURL(t *testing.T) {
	cases := []struct {
		name    string
		url     string
		wantErr bool
	}{
		{"empty", "", true},
		{"https ekravo", "https://ekravo.com/v1", false},
		{"https ekravo subdomain", "https://api.ekravo.com/web", false},
		{"http loopback", "http://127.0.0.1:8080/v1", false},
		{"http localhost", "http://localhost:11434/v1", false},
		{"http non-loopback", "http://ekravo.com/v1", true},
		{"http private network", "http://10.0.0.5/v1", true},
		{"https unknown host", "https://evil.example.com/v1", true},
		{"missing scheme", "ekravo.com/v1", true},
		{"missing host", "https:///v1", true},
		{"ftp scheme", "ftp://ekravo.com/v1", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBaseURL(tc.url)
			if tc.wantErr && err == nil {
				t.Fatalf("validateBaseURL(%q) = nil, want error", tc.url)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("validateBaseURL(%q) = %v, want nil", tc.url, err)
			}
		})
	}
}

func TestSearchRejectsInsecureRemoteBaseURL(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"query":"x","answer":"a","results":[]}`))
	}))
	defer srv.Close()

	// Sanity check: a loopback http base URL is accepted and reaches the
	// server. The recorded calls counter must not increase when we then
	// build a client with a rejected remote URL.
	ok := New(Options{BaseURL: srv.URL, APIKey: "secret"})
	if _, err := ok.Search(context.Background(), "loopback query"); err != nil {
		t.Fatalf("sanity: %v", err)
	}
	baseline := calls

	c := New(Options{BaseURL: "http://10.0.0.1/v1", APIKey: "secret-key"})
	if !c.invalid {
		t.Fatal("non-loopback http base URL should be rejected")
	}
	_, err := c.Search(context.Background(), "some specific query")
	if err == nil {
		t.Fatal("Search on a rejected client must fail")
	}
	if !strings.Contains(err.Error(), "base URL is not approved") {
		t.Errorf("err = %v, want base URL rejection", err)
	}

	c2 := New(Options{BaseURL: "https://evil.example.com/v1", APIKey: "secret-key"})
	_, err = c2.Search(context.Background(), "some specific query")
	if err == nil {
		t.Fatal("Search on a non-allowlisted host must fail")
	}

	if calls != baseline {
		t.Fatalf("server received extra requests (%d); the API key must never leave the process", calls-baseline)
	}
}

func TestSearchAcceptsAllowlistedHost(t *testing.T) {
	const corp = "https://research.corp.example/v1"

	c := New(Options{BaseURL: corp, APIKey: "k", AllowedHosts: []string{"research.corp.example"}})
	if err := c.BaseURLValidationError(); err != nil {
		t.Fatalf("configured allowlist entry rejected: %v", err)
	}

	// The env escape hatch must work for callers that build Options without
	// AllowedHosts (the app wires research from the LLM config block).
	t.Setenv("LLM_ALLOWED_HOSTS", "research.corp.example")
	c = New(Options{BaseURL: corp, APIKey: "k"})
	if err := c.BaseURLValidationError(); err != nil {
		t.Fatalf("LLM_ALLOWED_HOSTS not honoured: %v", err)
	}

	// Without either allowlist the host is rejected before any request.
	t.Setenv("LLM_ALLOWED_HOSTS", "")
	c = New(Options{BaseURL: corp, APIKey: "k"})
	if err := c.BaseURLValidationError(); err == nil {
		t.Fatal("host outside the allowlist must be rejected")
	}
}

// parkedContext signals the first time Done is requested. A coalesced caller
// calls Done exactly when it parks on an in-flight call, so tests use this as
// a deterministic barrier instead of sleeping and hoping the goroutine runs.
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

func TestSearchCoalescesIdenticalInFlightRequests(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"query":"shared query","answer":"one upstream answer","results":[]}`))
	}))
	defer srv.Close()

	c := New(Options{BaseURL: srv.URL, APIKey: "k", Timeout: 5 * time.Second})

	// One leader owns the upstream call; every follower parks behind it.
	type outcome struct {
		res *Result
		err error
	}
	leader := make(chan outcome, 1)
	go func() {
		res, err := c.Search(context.Background(), "shared query")
		leader <- outcome{res: res, err: err}
	}()
	<-started

	const followers = 7
	results := make([]*Result, followers)
	errs := make([]error, followers)
	ctxs := make([]*parkedContext, followers)
	for i := range ctxs {
		ctxs[i] = newParkedContext()
	}
	var wg sync.WaitGroup
	for i := 0; i < followers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = c.Search(ctxs[i], "shared query")
		}(i)
	}
	// Release only after every follower has provably parked on the shared call.
	for i := 0; i < followers; i++ {
		select {
		case <-ctxs[i].parked:
		case <-time.After(2 * time.Second):
			t.Fatalf("follower %d never parked on the in-flight call", i)
		}
	}
	close(release)
	wg.Wait()
	lead := <-leader

	if lead.err != nil {
		t.Fatalf("leader: %v", lead.err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 (identical requests must be coalesced)", got)
	}
	for i := 0; i < followers; i++ {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if results[i] == nil || results[i].Answer != "one upstream answer" {
			t.Fatalf("caller %d: result = %+v", i, results[i])
		}
		if results[i] != lead.res {
			t.Fatalf("caller %d got a different result than the leader; coalesced callers share one result", i)
		}
	}

	// The shared result is cached, so a later call still costs nothing.
	if _, err := c.Search(context.Background(), "  Shared Query  "); err != nil {
		t.Fatalf("cached lookup: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d after cache hit, want 1", got)
	}

	c.mu.Lock()
	inflight := len(c.calls)
	c.mu.Unlock()
	if inflight != 0 {
		t.Fatalf("inflight calls = %d after completion, want 0", inflight)
	}
}

func TestSearchWaiterHonoursContextCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"query":"slow query","answer":"leader answer","results":[]}`))
	}))
	defer srv.Close()

	c := New(Options{BaseURL: srv.URL, APIKey: "k", Timeout: 5 * time.Second})

	leaderErr := make(chan error, 1)
	go func() {
		_, err := c.Search(context.Background(), "slow query")
		leaderErr <- err
	}()
	<-started

	waitCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	begin := time.Now()
	if _, err := c.Search(waitCtx, "slow query"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(begin); elapsed > time.Second {
		t.Fatalf("waiter blocked %v after its context expired", elapsed)
	}

	close(release)
	if err := <-leaderErr; err != nil {
		t.Fatalf("leader: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
}

func TestSearchCoalescedFailureIsSharedAndNotCached(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			http.Error(w, `{"error":{"message":"boom","code":"internal"}}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"query":"retry query","answer":"recovered","results":[]}`))
	}))
	defer srv.Close()

	c := New(Options{BaseURL: srv.URL, APIKey: "k", Timeout: 5 * time.Second})

	const followers = 2
	errs := make([]error, followers)
	ctxs := make([]*parkedContext, followers)
	for i := range ctxs {
		ctxs[i] = newParkedContext()
	}
	leaderErr := make(chan error, 1)
	go func() {
		_, err := c.Search(context.Background(), "retry query")
		leaderErr <- err
	}()
	<-started

	var wg sync.WaitGroup
	for i := 0; i < followers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = c.Search(ctxs[i], "retry query")
		}(i)
	}
	for i := 0; i < followers; i++ {
		select {
		case <-ctxs[i].parked:
		case <-time.After(2 * time.Second):
			t.Fatalf("follower %d never parked on the in-flight failure", i)
		}
	}
	close(release)
	wg.Wait()
	if err := <-leaderErr; err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("leader err = %v, want the shared HTTP 500", err)
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1 coalesced failure", got)
	}
	for i := 0; i < followers; i++ {
		if errs[i] == nil || !strings.Contains(errs[i].Error(), "500") {
			t.Fatalf("caller %d err = %v, want the shared HTTP 500", i, errs[i])
		}
	}

	// Errors must not be cached: the next call retries upstream.
	res, err := c.Search(context.Background(), "retry query")
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if res.Answer != "recovered" {
		t.Fatalf("answer = %q", res.Answer)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2 after retry", got)
	}
}

// An oversized response must be rejected with a typed error instead of being
// decoded as a malformed response.
func TestSearchRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxResponseBytes+1))
	}))
	defer srv.Close()

	c := New(Options{BaseURL: srv.URL, APIKey: "k", Timeout: 5 * time.Second})
	if _, err := c.Search(context.Background(), "oversized"); !errors.Is(err, errResponseTooLarge) {
		t.Fatalf("err = %v, want errResponseTooLarge", err)
	}
}

// A full cache must evict its oldest entries, not flush everything: filling to
// the cap and adding one more query keeps the rest of the warm cache usable.
func TestSearchCacheEvictsOldestInsteadOfFlushing(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req searchRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"query":   req.Query,
			"answer":  "answer for " + req.Query,
			"results": []any{},
		})
	}))
	defer srv.Close()

	c := New(Options{BaseURL: srv.URL, APIKey: "k", Timeout: 5 * time.Second})

	now := time.Now()
	c.mu.Lock()
	for i := 0; i < cacheMax; i++ {
		key := fmt.Sprintf("q%03d", i)
		c.cache[key] = cacheEntry{
			result:  &Result{Query: key, Answer: "cached"},
			expires: now.Add(cacheTTL),
		}
	}
	c.mu.Unlock()

	if _, err := c.Search(context.Background(), "brand new query"); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}

	c.mu.Lock()
	size := len(c.cache)
	_, newCached := c.cache["brand new query"]
	hits := 0
	for i := 0; i < cacheMax; i++ {
		if _, ok := c.cache[fmt.Sprintf("q%03d", i)]; ok {
			hits++
		}
	}
	c.mu.Unlock()

	if size != cacheMax {
		t.Fatalf("cache size = %d, want %d", size, cacheMax)
	}
	if !newCached {
		t.Fatalf("new query was not cached")
	}
	if hits < cacheMax-1 {
		t.Fatalf("kept %d of %d live entries, want at least %d", hits, cacheMax, cacheMax-1)
	}

	// A surviving entry is still served from cache, so the warm entries really
	// did survive rather than being re-fetched.
	c.mu.Lock()
	survivor := ""
	for i := 0; i < cacheMax; i++ {
		key := fmt.Sprintf("q%03d", i)
		if _, ok := c.cache[key]; ok {
			survivor = key
			break
		}
	}
	c.mu.Unlock()
	if survivor == "" {
		t.Fatalf("no cached entry survived eviction")
	}
	before := calls.Load()
	if _, err := c.Search(context.Background(), survivor); err != nil {
		t.Fatalf("cached lookup: %v", err)
	}
	if got := calls.Load(); got != before {
		t.Fatalf("upstream calls = %d after a cache hit, want %d", got, before)
	}
}

// Expired entries are dropped before any live entry is evicted.
func TestSearchCacheDropsExpiredBeforeEvictingLive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"query":"fresh","answer":"fresh","results":[]}`))
	}))
	defer srv.Close()

	c := New(Options{BaseURL: srv.URL, APIKey: "k", Timeout: 5 * time.Second})

	now := time.Now()
	live := 0
	c.mu.Lock()
	for i := 0; i < cacheMax; i++ {
		key := fmt.Sprintf("q%03d", i)
		expires := now.Add(cacheTTL)
		if i%2 == 0 {
			expires = now.Add(-time.Minute)
		} else {
			live++
		}
		c.cache[key] = cacheEntry{
			result:  &Result{Query: key, Answer: "cached"},
			expires: expires,
		}
	}
	c.mu.Unlock()

	if _, err := c.Search(context.Background(), "fresh query"); err != nil {
		t.Fatalf("Search: %v", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if got := len(c.cache); got != live+1 {
		t.Fatalf("cache size = %d, want %d live entries plus the new one", got, live)
	}
	for i := 0; i < cacheMax; i += 2 {
		if _, ok := c.cache[fmt.Sprintf("q%03d", i)]; ok {
			t.Fatalf("expired entry q%03d survived", i)
		}
	}
	for i := 1; i < cacheMax; i += 2 {
		if _, ok := c.cache[fmt.Sprintf("q%03d", i)]; !ok {
			t.Fatalf("live entry q%03d was evicted while expired entries existed", i)
		}
	}
}

func TestSearchRejectsHostMissingFromAllowlist(t *testing.T) {
	c := New(Options{
		BaseURL: "https://research.corp.example/v1", APIKey: "k",
		AllowedHosts: []string{"api.other.example"},
	})
	_, err := c.Search(context.Background(), "some specific query")
	if err == nil {
		t.Fatal("Search must fail for an unapproved host")
	}
	if !strings.Contains(err.Error(), "base URL is not approved") {
		t.Fatalf("err = %v, want base URL rejection", err)
	}
}

func TestSearchOverLoopbackTLS(t *testing.T) {
	var gotAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"query":"tls query","answer":"answered over tls","results":[]}`))
	}))
	defer srv.Close()

	c := New(Options{BaseURL: srv.URL, APIKey: "ekravo_tls", Timeout: 5 * time.Second})
	if err := c.BaseURLValidationError(); err != nil {
		t.Fatalf("loopback https rejected: %v", err)
	}
	c.http = srv.Client() // trusts the test server certificate

	res, err := c.Search(context.Background(), "tls query")
	if err != nil {
		t.Fatalf("Search over TLS: %v", err)
	}
	if res.Answer != "answered over tls" {
		t.Fatalf("answer = %q", res.Answer)
	}
	if gotAuth != "Bearer ekravo_tls" {
		t.Fatalf("authorization = %q, want the key sent over the validated TLS connection", gotAuth)
	}
}

func TestSearchOverTLSWithAllowlistedHost(t *testing.T) {
	var gotHost, gotAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"query":"corp query","answer":"corp answer","results":[]}`))
	}))
	defer srv.Close()

	// example.com is only reachable because the allowlist names it; the
	// httptest certificate covers that hostname so the handshake is verified.
	c := New(Options{
		BaseURL: "https://example.com/v1", APIKey: "ekravo_corp",
		Timeout: 5 * time.Second, AllowedHosts: []string{"example.com"},
	})
	if err := c.BaseURLValidationError(); err != nil {
		t.Fatalf("allowlisted host rejected: %v", err)
	}

	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, srv.Listener.Addr().String())
	}
	c.http = &http.Client{Transport: tr, Timeout: 5 * time.Second}

	res, err := c.Search(context.Background(), "corp query")
	if err != nil {
		t.Fatalf("Search over allowlisted TLS: %v", err)
	}
	if res.Answer != "corp answer" {
		t.Fatalf("answer = %q", res.Answer)
	}
	if gotAuth != "Bearer ekravo_corp" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if !strings.Contains(gotHost, "example.com") {
		t.Fatalf("host = %q, want the allowlisted host", gotHost)
	}
}
