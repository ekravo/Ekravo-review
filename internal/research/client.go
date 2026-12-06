// Package research calls Ekravo's hosted web-research endpoint. It is used only
// to verify externally checkable review claims, never to explore a codebase.
package research

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/textutil"
)

const (
	userAgent        = "ekravo-review-v2 (+https://github.com/ekravo/Ekravo-review)"
	maxResponseBytes = 4 << 20
	cacheTTL         = time.Hour
	cacheMax         = 256
)

// Source is one result returned by the research backend.
type Source struct {
	Title         string  `json:"title"`
	URL           string  `json:"url"`
	Content       string  `json:"content"`
	Score         float64 `json:"score"`
	PublishedDate string  `json:"published_date"`
}

// Result is one research answer with its sources.
type Result struct {
	Query   string   `json:"query"`
	Answer  string   `json:"answer"`
	Sources []Source `json:"results"`
	Credits float64  `json:"-"`
}

// Options configures the client.
type Options struct {
	BaseURL    string
	APIKey     string
	Timeout    time.Duration
	MaxResults int
	// AllowedHosts lists extra hosts that may receive the API key. It is
	// normally the same allowlist as the LLM client; when empty the client
	// falls back to LLM_ALLOWED_HOSTS so the documented escape hatch works
	// for both clients at once.
	AllowedHosts []string
}

// Client is safe for concurrent use and caches identical queries.
type Client struct {
	baseURL    string
	apiKey     string
	http       *http.Client
	maxResults int

	// invalid is set when the configured base URL fails validation. When
	// true every request is refused before any HTTP traffic is generated,
	// so the API key never leaves the process for a host that has not been
	// explicitly approved.
	invalid    bool
	invalidErr error

	mu    sync.Mutex
	cache map[string]cacheEntry
	calls map[string]*inflightCall
	now   func() time.Time
}

type cacheEntry struct {
	result  *Result
	expires time.Time
}

// inflightCall is one upstream request shared by every caller that asks for
// the same query while it is running. Waiters block on done and then read the
// leader's result, so two identical requests cost one upstream call.
type inflightCall struct {
	done   chan struct{}
	result *Result
	err    error
}

// New builds a research client. A nil-safe zero client returns ErrDisabled.
// The base URL is validated up front against the same shared endpoint rules
// as the LLM client (loopback, built-in providers, LLM_ALLOWED_HOSTS) so
// neither half of the bot can leak the API key to a hostile or misconfigured
// host.
func New(opt Options) *Client {
	timeout := opt.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	maxResults := opt.MaxResults
	if maxResults <= 0 {
		maxResults = 4
	}
	c := &Client{
		baseURL:    strings.TrimRight(opt.BaseURL, "/"),
		apiKey:     opt.APIKey,
		http:       &http.Client{Timeout: timeout},
		maxResults: maxResults,
		cache:      map[string]cacheEntry{},
		calls:      map[string]*inflightCall{},
		now:        time.Now,
	}
	if err := config.ValidateEndpointURL(c.baseURL, config.EffectiveAllowedHosts(opt.AllowedHosts)); err != nil {
		c.invalid = true
		c.invalidErr = fmt.Errorf("research %w", err)
		// See llm.New: surface the reason once at startup instead of leaving
		// operators to guess why web research silently stopped working.
		slog.Warn("research base URL rejected; no request will be sent",
			"base_url", c.baseURL, "err", err,
			"hint", "use https with a known provider, loopback, or add the host to LLM_ALLOWED_HOSTS")
	}
	return c
}

// validateBaseURL applies the shared endpoint rules with no operator
// allowlist. New layers Options.AllowedHosts (or LLM_ALLOWED_HOSTS) on top.
func validateBaseURL(rawURL string) error {
	return config.ValidateEndpointURL(rawURL, nil)
}

// BaseURLValidationError reports why the configured base URL was rejected, or
// nil when the client is usable. Callers use it to log the reason at startup.
func (c *Client) BaseURLValidationError() error {
	if c == nil {
		return nil
	}
	return c.guardBaseURL()
}

// ErrInvalidBaseURL is returned by Search when the client was constructed
// with a base URL that failed validation. It wraps the original validation
// error so callers can surface the real reason.
var ErrInvalidBaseURL = errors.New("research base URL is not approved")

func (c *Client) guardBaseURL() error {
	if c == nil {
		return fmt.Errorf("%w: client is nil", ErrInvalidBaseURL)
	}
	if !c.invalid {
		return nil
	}
	if c.invalidErr != nil {
		return fmt.Errorf("%w: %v", ErrInvalidBaseURL, c.invalidErr)
	}
	return ErrInvalidBaseURL
}

// ErrDisabled is returned when no endpoint or key is configured.
var ErrDisabled = fmt.Errorf("web research is not configured")

// errResponseTooLarge is returned when the research endpoint returns a body
// larger than maxResponseBytes. It is distinct from a decode failure so an
// oversized body is never reported as a malformed response.
var errResponseTooLarge = errors.New("web research: response exceeds size limit")

type searchRequest struct {
	Query         string `json:"query"`
	MaxResults    int    `json:"max_results"`
	SearchDepth   string `json:"search_depth"`
	IncludeAnswer string `json:"include_answer"`
}

type searchResponse struct {
	Query   string   `json:"query"`
	Answer  string   `json:"answer"`
	Results []Source `json:"results"`
	Usage   struct {
		Searches      int     `json:"searches"`
		SearchCredits float64 `json:"search_cost_credits"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
}

// Search runs one query. Results are cached for an hour so repeated reviews of
// the same version claim do not spend credits twice, and identical requests
// that are still in flight are coalesced: one upstream call serves every
// caller, which keeps a burst of reviews from spending duplicate credits.
//
// Coalesced callers share the leader's *Result, exactly like a cache hit, so
// callers must treat the result as read-only. Cancelling the leader's context
// cancels the shared call for everyone; a waiter whose own context expires
// stops waiting and returns that error, and the next call retries upstream.
func (c *Client) Search(ctx context.Context, query string) (*Result, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("empty research query")
	}
	if c == nil || c.baseURL == "" || c.apiKey == "" {
		return nil, ErrDisabled
	}
	if err := c.guardBaseURL(); err != nil {
		return nil, err
	}

	key := strings.ToLower(query)
	c.mu.Lock()
	if entry, ok := c.cache[key]; ok && c.now().Before(entry.expires) {
		c.mu.Unlock()
		return entry.result, nil
	}
	if call, ok := c.calls[key]; ok {
		c.mu.Unlock()
		return call.wait(ctx)
	}
	call := &inflightCall{done: make(chan struct{})}
	if c.calls == nil {
		c.calls = map[string]*inflightCall{}
	}
	c.calls[key] = call
	c.mu.Unlock()

	result, err := c.fetch(ctx, query)

	c.mu.Lock()
	if err == nil && result != nil {
		c.storeLocked(key, result)
	}
	call.result, call.err = result, err
	delete(c.calls, key)
	close(call.done)
	c.mu.Unlock()

	return result, err
}

// storeLocked caches one result. When the cache is full it first drops expired
// entries and then evicts only the oldest live entries, so a burst of distinct
// queries never throws away a warm cache that is still valid. Callers must hold
// c.mu.
func (c *Client) storeLocked(key string, result *Result) {
	now := c.now()
	if len(c.cache) >= cacheMax {
		for k, entry := range c.cache {
			if !now.Before(entry.expires) {
				delete(c.cache, k)
			}
		}
		for len(c.cache) >= cacheMax {
			oldestKey := ""
			var oldest time.Time
			for k, entry := range c.cache {
				if oldestKey == "" || entry.expires.Before(oldest) {
					oldestKey, oldest = k, entry.expires
				}
			}
			delete(c.cache, oldestKey)
		}
	}
	c.cache[key] = cacheEntry{result: result, expires: now.Add(cacheTTL)}
}

// wait blocks until the shared call finishes or the caller's context ends.
func (c *inflightCall) wait(ctx context.Context) (*Result, error) {
	select {
	case <-c.done:
		return c.result, c.err
	case <-ctx.Done():
		return nil, fmt.Errorf("web research: %w", ctx.Err())
	}
}

// fetch performs the upstream request for one query.
func (c *Client) fetch(ctx context.Context, query string) (*Result, error) {
	body := searchRequest{
		Query:         query,
		MaxResults:    c.maxResults,
		SearchDepth:   "fast",
		IncludeAnswer: "basic",
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/web", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	// Ekravo sits behind Cloudflare, which rejects requests without a UA.
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("web research: %w", err)
	}
	defer resp.Body.Close()

	// Read one byte past the cap so an oversized body is rejected instead of
	// being handed to the decoder as truncated JSON.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("web research: read response: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return nil, fmt.Errorf("%w: limit %d bytes", errResponseTooLarge, maxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("web research: HTTP %d: %s", resp.StatusCode, textutil.Truncate(string(raw), 200))
	}

	var parsed searchResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("web research: malformed response: %w", err)
	}
	if parsed.Error != nil {
		return nil, fmt.Errorf("web research: %s", parsed.Error.Message)
	}

	result := &Result{
		Query:   parsed.Query,
		Answer:  strings.TrimSpace(parsed.Answer),
		Sources: parsed.Results,
		Credits: parsed.Usage.SearchCredits,
	}
	if result.Query == "" {
		result.Query = query
	}
	for i := range result.Sources {
		result.Sources[i].Content = textutil.Truncate(result.Sources[i].Content, 2000)
	}

	return result, nil
}
