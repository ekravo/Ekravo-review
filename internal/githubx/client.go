// Package githubx is a small GitHub REST client: App JWT auth with cached
// installation tokens, pagination, rate-limit-aware retries, and review APIs.
package githubx

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/textutil"
)

const userAgent = "ekravo-review-v2 (+https://github.com/ekravo/Ekravo-review)"

const (
	// defaultMaxResponseBytes bounds a normal JSON response body.
	defaultMaxResponseBytes int64 = 16 << 20
	// blobMaxResponseBytes bounds a git blob response. GitHub allows blobs up
	// to 100 MB and the JSON envelope carries that as base64, so the body can be
	// roughly a third larger than the file itself.
	blobMaxResponseBytes int64 = 160 << 20
	// maxAttempts is the total number of tries for a retryable request.
	maxAttempts = 3
	// sharedCallTimeout bounds work one goroutine performs on behalf of every
	// caller coalesced behind it. It is deliberately independent of the
	// leader's own context: a cancelled leader must not fail its waiters.
	sharedCallTimeout = 30 * time.Second
)

// ErrNotFound is returned for HTTP 404.
var ErrNotFound = errors.New("not found")

// ErrUnsupportedEncoding is returned when GitHub answers with a file encoding
// this client cannot decode.
var ErrUnsupportedEncoding = errors.New("github: unsupported file encoding")

// ErrMissingContent is returned when GitHub returns no inline file content and
// no blob sha to fall back to. It is never replaced by silently returning empty
// bytes.
var ErrMissingContent = errors.New("github: file content unavailable")

// ErrTreeTruncated is returned by ListTree when GitHub truncates a recursive
// tree because the repository exceeds its entry limit. Callers must fall back to
// another fetch strategy rather than treat the listing as complete.
var ErrTreeTruncated = errors.New("github: tree truncated")

// errResponseTooLarge is returned when a response body exceeds the size cap for
// the request. It is a distinct error so a truncated or corrupt payload is
// never mistaken for a response that hit the limit.
var errResponseTooLarge = errors.New("github: response exceeds size limit")

// Error is a non-2xx GitHub response.
type Error struct {
	Status  int
	Message string
	// RateLimited marks a 403 or 429 the client recognised as a rate-limit
	// rejection (a 429, a 403 with no remaining quota, or a secondary rate
	// limit). A plain 403 is an authorization refusal and stays permanent.
	RateLimited bool
}

func (e *Error) Error() string {
	return fmt.Sprintf("github HTTP %d: %s", e.Status, e.Message)
}

// Transient reports whether the response is worth retrying later: a server
// error, or a rate-limit rejection. Callers use it to requeue a review instead
// of failing it for a condition that resolves on its own. A nil error is not
// transient.
func (e *Error) Transient() bool {
	if e == nil {
		return false
	}
	return e.Status >= 500 || e.Status == http.StatusTooManyRequests || e.RateLimited
}

// Client is safe for concurrent use.
type Client struct {
	baseURL string
	token   string
	appID   int64
	key     *rsa.PrivateKey
	http    *http.Client

	// installationID optionally pins the installation for requests that are not
	// scoped to a repository. Repo requests resolve the installation that owns
	// the repo, so one App can serve several accounts without a pin.
	installationID int64

	// log receives rate-limit warnings. It defaults to slog.Default when unset.
	log *slog.Logger

	// rateLimited counts every rate-limited response the client has seen,
	// whether or not the request was retried.
	rateLimited atomic.Int64

	mu        sync.Mutex
	tokens    map[int64]installationToken
	repos     map[string]installationRef
	minting   map[int64]*tokenMint
	resolving map[string]*installationResolve
}

type installationToken struct {
	value  string
	expiry time.Time
}

type installationRef struct {
	id      int64
	expires time.Time
}

// tokenMint is one in-flight installation-token request. Concurrent callers
// wait on done instead of minting a second token.
type tokenMint struct {
	done chan struct{}
	tok  installationToken
	err  error
}

// installationResolve is one in-flight repo -> installation lookup.
type installationResolve struct {
	done chan struct{}
	id   int64
	err  error
}

// BaseURL returns the REST API base URL without a trailing slash. Callers use
// it to derive the web host for clone URLs on GitHub Enterprise.
func (c *Client) BaseURL() string { return c.baseURL }

// SetLogger routes rate-limit warnings through log. Call it before the client
// is shared; a nil logger falls back to slog.Default.
func (c *Client) SetLogger(log *slog.Logger) { c.log = log }

// RateLimitRetries reports how many rate-limited (403 with no remaining quota,
// or 429) responses the client has seen. It is a monotonically increasing
// counter suitable for a metric.
func (c *Client) RateLimitRetries() int64 { return c.rateLimited.Load() }

func (c *Client) logger() *slog.Logger {
	if c.log != nil {
		return c.log
	}
	return slog.Default()
}

// New builds a client from either a personal token or App credentials.
func New(cfg config.GitHub) (*Client, error) {
	c := &Client{
		baseURL:        strings.TrimRight(cfg.BaseURL, "/"),
		token:          cfg.Token,
		appID:          cfg.AppID,
		installationID: cfg.InstallationID,
		http: &http.Client{
			Timeout:       60 * time.Second,
			CheckRedirect: checkRedirect,
		},
		tokens:    map[int64]installationToken{},
		repos:     map[string]installationRef{},
		minting:   map[int64]*tokenMint{},
		resolving: map[string]*installationResolve{},
	}
	if cfg.AppID != 0 && cfg.PrivateKeyPEM != "" {
		key, err := ParsePrivateKey(cfg.PrivateKeyPEM)
		if err != nil {
			return nil, err
		}
		c.key = key
	}
	if c.token == "" && c.key == nil {
		return nil, errors.New("github: no credentials")
	}
	return c, nil
}

// checkRedirect keeps a token-bearing request from being followed into
// cleartext: every request carries the installation token (or the App JWT), so
// a 30x to an http:// host that is not loopback is refused instead of sent.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("github: stopped after 10 redirects")
	}
	if !config.GitHubRedirectAllowed(req.URL) {
		return fmt.Errorf("github: refusing redirect to %s (https required for a non-loopback host)", req.URL.Redacted())
	}
	return nil
}

// ParsePrivateKey accepts PKCS#1 and PKCS#8 PEM keys.
func ParsePrivateKey(pemData string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemData))
	if block == nil {
		return nil, errors.New("github: private key is not PEM")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("github: parse private key: %w", err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("github: private key is not RSA")
	}
	return key, nil
}

func (c *Client) authToken(ctx context.Context) (string, error) {
	if c.key == nil {
		return c.token, nil
	}

	id := c.installationID
	if id == 0 {
		installs, err := c.installations(ctx)
		if err != nil {
			return "", err
		}
		if len(installs) == 0 {
			return "", errors.New("github: app has no installations")
		}
		id = installs[0]
	}
	return c.installationToken(ctx, id)
}

// authTokenForRepo returns a token for the installation that owns repo. This
// is what lets a single App review repositories under different accounts.
func (c *Client) authTokenForRepo(ctx context.Context, repo string) (string, error) {
	if c.key == nil {
		return c.token, nil
	}
	id, err := c.installationForRepo(ctx, repo)
	if err != nil {
		return "", err
	}
	return c.installationToken(ctx, id)
}

const installationCacheTTL = 10 * time.Minute

func (c *Client) installationForRepo(ctx context.Context, repo string) (int64, error) {
	key := strings.ToLower(repo)
	c.mu.Lock()
	if ref, ok := c.repos[key]; ok && time.Now().Before(ref.expires) {
		c.mu.Unlock()
		return ref.id, nil
	}
	if call, ok := c.resolving[key]; ok {
		// Another goroutine is already resolving this repo; wait for its answer
		// instead of repeating the JWT-authenticated lookup.
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.id, call.err
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	call := &installationResolve{done: make(chan struct{})}
	c.resolving[key] = call
	c.mu.Unlock()

	// The result is shared with every waiter, so the lookup must not inherit
	// this caller's cancellation: a leader whose request was cancelled would
	// otherwise fail waiters that still have a healthy context.
	workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedCallTimeout)
	defer cancel()

	id, err := c.resolveInstallation(workCtx, repo)

	c.mu.Lock()
	delete(c.resolving, key)
	if err == nil {
		c.repos[key] = installationRef{id: id, expires: time.Now().Add(installationCacheTTL)}
	}
	c.mu.Unlock()

	call.id, call.err = id, err
	close(call.done)
	return id, err
}

// resolveInstallation performs the actual repo -> installation lookup. Callers
// must serialize it per repo through installationForRepo.
func (c *Client) resolveInstallation(ctx context.Context, repo string) (int64, error) {
	jwt, err := c.jwt()
	if err != nil {
		return 0, err
	}

	var out struct {
		ID int64 `json:"id"`
	}
	err = c.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/installation", repo), nil, &out, jwt)
	if errors.Is(err, ErrNotFound) {
		return 0, fmt.Errorf("github: app is not installed on %s", repo)
	}
	if err != nil {
		return 0, fmt.Errorf("resolve installation for %s: %w", repo, err)
	}
	if out.ID == 0 {
		return 0, fmt.Errorf("github: empty installation for %s", repo)
	}
	return out.ID, nil
}

func (c *Client) installationToken(ctx context.Context, id int64) (string, error) {
	c.mu.Lock()
	if tok, ok := c.tokens[id]; ok && time.Now().Before(tok.expiry) {
		c.mu.Unlock()
		return tok.value, nil
	}
	if call, ok := c.minting[id]; ok {
		// Another goroutine is already minting this token; wait for its result
		// instead of firing a second POST.
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.tok.value, call.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	call := &tokenMint{done: make(chan struct{})}
	c.minting[id] = call
	c.mu.Unlock()

	// See installationForRepo: the mint serves every waiter, so it runs on a
	// context detached from this caller's cancellation, with a bounded timeout.
	workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sharedCallTimeout)
	defer cancel()

	tok, err := c.mintInstallationToken(workCtx, id)

	c.mu.Lock()
	delete(c.minting, id)
	if err == nil {
		c.tokens[id] = tok
	}
	c.mu.Unlock()

	call.tok, call.err = tok, err
	close(call.done)
	return tok.value, err
}

// mintInstallationToken performs the actual token POST. Callers must serialize
// it per installation through installationToken.
func (c *Client) mintInstallationToken(ctx context.Context, id int64) (installationToken, error) {
	jwt, err := c.jwt()
	if err != nil {
		return installationToken{}, err
	}

	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", id)
	if err := c.do(ctx, http.MethodPost, path, nil, &out, jwt); err != nil {
		return installationToken{}, fmt.Errorf("create installation token: %w", err)
	}
	if out.Token == "" {
		return installationToken{}, errors.New("github: empty installation token")
	}

	expiry := out.ExpiresAt
	if expiry.IsZero() {
		expiry = time.Now().Add(50 * time.Minute)
	}
	return installationToken{value: out.Token, expiry: expiry.Add(-2 * time.Minute)}, nil
}

// installations lists every account the App is installed on.
func (c *Client) installations(ctx context.Context) ([]int64, error) {
	jwt, err := c.jwt()
	if err != nil {
		return nil, err
	}
	var ids []int64
	for page := 1; page <= 10; page++ {
		var batch []struct {
			ID int64 `json:"id"`
		}
		path := fmt.Sprintf("/app/installations?per_page=100&page=%d", page)
		if err := c.do(ctx, http.MethodGet, path, nil, &batch, jwt); err != nil {
			return nil, fmt.Errorf("list app installations: %w", err)
		}
		for _, inst := range batch {
			if inst.ID != 0 {
				ids = append(ids, inst.ID)
			}
		}
		if len(batch) < 100 {
			break
		}
	}
	return ids, nil
}

func (c *Client) jwt() (string, error) {
	now := time.Now()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": c.appID,
	})
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(claims)
	input := header + "." + payload
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (c *Client) request(ctx context.Context, method, path string, body, out any) error {
	return c.requestLimited(ctx, method, path, body, out, defaultMaxResponseBytes)
}

func (c *Client) requestLimited(ctx context.Context, method, path string, body, out any, maxBytes int64) error {
	var (
		token string
		err   error
	)
	if repo := repoFromPath(path); repo != "" {
		token, err = c.authTokenForRepo(ctx, repo)
	} else {
		token, err = c.authToken(ctx)
	}
	if err != nil {
		return err
	}
	return c.doRequest(ctx, method, path, body, out, token, retryableMethod(method), maxBytes)
}

// repoFromPath extracts owner/repo from the REST paths this client builds.
func repoFromPath(p string) string {
	if !strings.HasPrefix(p, "/repos/") {
		return ""
	}
	parts := strings.SplitN(strings.TrimPrefix(p, "/repos/"), "/", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "/" + parts[1]
}

// retryableMethod reports whether a request may be retried without risking a
// duplicate write. Only GET and HEAD are safe by default: a 502 on
// POST /pulls/{n}/reviews may arrive after GitHub already created the review.
func retryableMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead:
		return true
	}
	return false
}

func (c *Client) do(ctx context.Context, method, path string, body, out any, token string) error {
	return c.doRequest(ctx, method, path, body, out, token, retryableMethod(method), defaultMaxResponseBytes)
}

func (c *Client) doRequest(ctx context.Context, method, path string, body, out any, token string, allowRetry bool, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = defaultMaxResponseBytes
	}
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("User-Agent", userAgent)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		resp, err := c.http.Do(req)
		if err != nil {
			return err
		}
		// Read one byte past the cap so an oversized body is rejected instead
		// of being handed to the decoder as truncated JSON.
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
		resp.Body.Close()
		if readErr != nil {
			return readErr
		}
		if int64(len(data)) > maxBytes {
			return fmt.Errorf("%w: %s %s returned more than %d bytes", errResponseTooLarge, method, path, maxBytes)
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if out != nil && len(data) > 0 {
				if err := json.Unmarshal(data, out); err != nil {
					return fmt.Errorf("decode github response: %w", err)
				}
			}
			return nil
		}

		if resp.StatusCode == http.StatusNotFound {
			return ErrNotFound
		}

		apiErr := &Error{Status: resp.StatusCode, Message: textutil.Truncate(string(data), 300)}

		if wait, limited := rateLimitWait(resp, data, attempt); limited {
			// Count and log every rate-limit response, retried or not, so the
			// condition is observable.
			apiErr.RateLimited = true
			c.rateLimited.Add(1)
			c.logger().Warn("github rate limited",
				"method", method, "path", path, "status", resp.StatusCode,
				"wait", wait.String(), "retried", allowRetry && attempt < maxAttempts-1,
				"total", c.rateLimited.Load())
			if !allowRetry || attempt == maxAttempts-1 {
				return apiErr
			}
			if err := sleep(ctx, wait); err != nil {
				return err
			}
			continue
		}

		if resp.StatusCode >= 500 && allowRetry {
			if attempt == maxAttempts-1 {
				return apiErr
			}
			if err := sleep(ctx, backoff(attempt, resp.Header.Get("Retry-After"))); err != nil {
				return err
			}
			continue
		}

		// Non-idempotent requests are never retried: a retried write could create
		// a duplicate review or comment.
		return apiErr
	}
	// Unreachable in practice: every iteration above either returns or
	// continues, and the continue branches are guarded by
	// attempt < maxAttempts-1, so the final iteration always returns. Go's
	// terminating-statement rules cannot prove that for a conditional loop, so
	// a trailing return is required to compile. It stays as a defensive
	// fallback rather than a real error path.
	return &Error{Status: 0, Message: "github: retries exhausted"}
}

// rateLimitWait reports whether resp is a rate-limit rejection and how long to
// wait before retrying.
func rateLimitWait(resp *http.Response, body []byte, attempt int) (time.Duration, bool) {
	retryAfter := resp.Header.Get("Retry-After")
	remaining := resp.Header.Get("X-RateLimit-Remaining")

	limited := false
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		limited = true
	case http.StatusForbidden:
		limited = remaining == "0" || retryAfter != "" ||
			strings.Contains(strings.ToLower(string(body)), "secondary rate limit")
	}
	if !limited {
		return 0, false
	}
	return backoff(attempt, retryAfter), true
}

func backoff(attempt int, retryAfter string) time.Duration {
	if n, err := strconv.Atoi(retryAfter); err == nil && n > 0 && n <= 30 {
		return time.Duration(n) * time.Second
	}
	return time.Duration(1<<attempt) * time.Second
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// PullRequest is the subset of GitHub's PR payload the bot uses.
type PullRequest struct {
	Number         int    `json:"number"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	State          string `json:"state"`
	Merged         bool   `json:"merged"`
	Draft          bool   `json:"draft"`
	Mergeable      *bool  `json:"mergeable"`
	MergeableState string `json:"mergeable_state"`
	Additions      int    `json:"additions"`
	Deletions      int    `json:"deletions"`
	ChangedFiles   int    `json:"changed_files"`
	Commits        int    `json:"commits"`
	HTMLURL        string `json:"html_url"`
	User           struct {
		Login string `json:"login"`
	} `json:"user"`
	Base struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
	Head struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// ChangedFile is one file in a PR or comparison.
type ChangedFile struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Changes          int    `json:"changes"`
	Patch            string `json:"patch"`
}

// ReviewComment is one inline comment anchored to a line in the new file.
type ReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// ReviewRequest is the body for POST /pulls/{n}/reviews.
type ReviewRequest struct {
	CommitID string          `json:"commit_id"`
	Body     string          `json:"body"`
	Event    string          `json:"event"`
	Comments []ReviewComment `json:"comments,omitempty"`
}

// IssueComment is a PR conversation comment.
type IssueComment struct {
	ID                int64     `json:"id"`
	Body              string    `json:"body"`
	HTMLURL           string    `json:"html_url"`
	IssueURL          string    `json:"issue_url"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	AuthorAssociation string    `json:"author_association"`
	User              struct {
		Login string `json:"login"`
	} `json:"user"`
}

// GetPullRequest fetches one PR.
func (c *Client) GetPullRequest(ctx context.Context, repo string, number int) (*PullRequest, error) {
	var pr PullRequest
	if err := c.request(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), nil, &pr); err != nil {
		return nil, err
	}
	return &pr, nil
}

// CIState is the combined CI verdict for one commit, merged from GitHub's
// commit-status and check-run APIs.
type CIState string

const (
	// CIStateSuccess means every reported status and check run passed, or was
	// explicitly neutral/skipped.
	CIStateSuccess CIState = "success"
	// CIStatePending means at least one status or check run has not finished.
	CIStatePending CIState = "pending"
	// CIStateFailure means at least one status or check run failed.
	CIStateFailure CIState = "failure"
	// CIStateNone means GitHub reported no commit statuses and no check runs,
	// so the repository has no CI to wait for.
	CIStateNone CIState = "none"
)

// CIStatus is the combined CI verdict GetCommitCI read for one commit.
type CIStatus struct {
	State     CIState
	Statuses  int
	CheckRuns int
	// Failing and Pending name the contexts and check runs behind the verdict
	// so a skipped merge can report why it was skipped.
	Failing []string
	Pending []string
}

// commitStatus is one entry of the legacy commit-status API.
type commitStatus struct {
	Context string `json:"context"`
	State   string `json:"state"`
}

// checkRun is one entry of the checks API.
type checkRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// failingCheckConclusions are the check-run conclusions that block a merge.
// neutral and skipped are deliberate non-failures; an empty conclusion only
// happens on an unfinished run, which is pending.
var failingCheckConclusions = map[string]struct{}{
	"failure":         {},
	"timed_out":       {},
	"cancelled":       {},
	"action_required": {},
	"startup_failure": {},
	"stale":           {},
}

// GetCommitCI returns the combined CI verdict for sha. Both GitHub APIs are
// consulted because a repository may report only commit statuses (classic CI),
// only check runs (Actions and most third-party apps), or both. A 404 from
// either endpoint means GitHub does not know the commit; it contributes no
// evidence and the result is CIStateNone, which is NOT a pass: callers must not
// treat it as green, and a repository without checks does not auto-merge. Any
// other failure is returned so the caller fails closed instead of merging on a
// verdict it could not read.
func (c *Client) GetCommitCI(ctx context.Context, repo, sha string) (CIStatus, error) {
	if repo == "" || sha == "" {
		return CIStatus{}, fmt.Errorf("github: GetCommitCI: repo and sha are required")
	}

	var combined struct {
		Statuses []commitStatus `json:"statuses"`
	}
	err := c.request(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/commits/%s/status", repo, url.PathEscape(sha)), nil, &combined)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return CIStatus{}, fmt.Errorf("github: commit status for %s: %w", sha, err)
	}

	var runs struct {
		CheckRuns []checkRun `json:"check_runs"`
	}
	err = c.request(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/commits/%s/check-runs?per_page=100", repo, url.PathEscape(sha)), nil, &runs)
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			return CIStatus{}, fmt.Errorf("github: check runs for %s: %w", sha, err)
		}
		runs.CheckRuns = nil
	}

	return combineCI(combined.Statuses, runs.CheckRuns), nil
}

// combineCI folds the commit statuses and check runs of one commit into a
// single verdict. A failure always wins over a pending run, and a commit with
// nothing reported has no CI to gate on.
func combineCI(statuses []commitStatus, runs []checkRun) CIStatus {
	out := CIStatus{Statuses: len(statuses), CheckRuns: len(runs)}
	failing, pending := false, false
	for _, st := range statuses {
		switch strings.ToLower(strings.TrimSpace(st.State)) {
		case "success":
		case "pending":
			pending = true
			out.Pending = append(out.Pending, st.Context)
		default:
			// failure, error, and any state this client does not know: never
			// treat an unrecognized state as green.
			failing = true
			out.Failing = append(out.Failing, st.Context)
		}
	}
	for _, run := range runs {
		if !strings.EqualFold(strings.TrimSpace(run.Status), "completed") {
			pending = true
			out.Pending = append(out.Pending, run.Name)
			continue
		}
		if _, bad := failingCheckConclusions[strings.ToLower(strings.TrimSpace(run.Conclusion))]; bad {
			failing = true
			out.Failing = append(out.Failing, run.Name)
		}
	}
	switch {
	case failing:
		out.State = CIStateFailure
	case pending:
		out.State = CIStatePending
	case len(statuses) == 0 && len(runs) == 0:
		out.State = CIStateNone
	default:
		out.State = CIStateSuccess
	}
	return out
}

// ListOpenPullRequests returns every open PR in a repo.
// ListRepos returns every repository the bot can reach across all of the App's
// installations, or the token owner's repositories when running on a PAT. It is
// best-effort discovery for the dashboard, not an authorization check.
func (c *Client) ListRepos(ctx context.Context) ([]string, error) {
	if c.key != nil {
		installs, err := c.installations(ctx)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]struct{})
		out := make([]string, 0, 32)
		for _, id := range installs {
			token, err := c.installationToken(ctx, id)
			if err != nil {
				return nil, fmt.Errorf("installation %d: %w", id, err)
			}
			repos, err := c.listInstallationRepos(ctx, token)
			if err != nil {
				return nil, fmt.Errorf("installation %d: %w", id, err)
			}
			for _, repo := range repos {
				key := strings.ToLower(repo)
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				out = append(out, repo)
			}
		}
		sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i]) < strings.ToLower(out[j]) })
		return out, nil
	}

	var out []string
	for page := 1; page <= 30; page++ {
		var batch []struct {
			FullName string `json:"full_name"`
			Archived bool   `json:"archived"`
			Disabled bool   `json:"disabled"`
		}
		path := fmt.Sprintf("/user/repos?per_page=100&affiliation=owner,organization_member&page=%d", page)
		if err := c.request(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		for _, r := range batch {
			if r.Disabled || r.Archived {
				continue
			}
			out = append(out, r.FullName)
		}
		if len(batch) < 100 {
			break
		}
	}
	return out, nil
}

// listInstallationRepos pages through one installation's visible repositories.
func (c *Client) listInstallationRepos(ctx context.Context, token string) ([]string, error) {
	var out []string
	for page := 1; page <= 30; page++ {
		var batch struct {
			TotalCount   int `json:"total_count"`
			Repositories []struct {
				FullName string `json:"full_name"`
				Archived bool   `json:"archived"`
				Disabled bool   `json:"disabled"`
			} `json:"repositories"`
		}
		path := fmt.Sprintf("/installation/repositories?per_page=100&page=%d", page)
		if err := c.do(ctx, http.MethodGet, path, nil, &batch, token); err != nil {
			return nil, err
		}
		for _, r := range batch.Repositories {
			if r.Disabled || r.Archived {
				continue
			}
			out = append(out, r.FullName)
		}
		if len(batch.Repositories) < 100 || len(out) >= batch.TotalCount {
			break
		}
	}
	return out, nil
}

func (c *Client) ListOpenPullRequests(ctx context.Context, repo string) ([]PullRequest, error) {
	var all []PullRequest
	for page := 1; page <= 30; page++ {
		var batch []PullRequest
		path := fmt.Sprintf("/repos/%s/pulls?state=open&per_page=100&page=%d", repo, page)
		if err := c.request(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			break
		}
	}
	return all, nil
}

// ListChangedFiles returns the full PR diff, paginated.
func (c *Client) ListChangedFiles(ctx context.Context, repo string, number int) ([]ChangedFile, error) {
	var all []ChangedFile
	for page := 1; page <= 30; page++ {
		var batch []ChangedFile
		path := fmt.Sprintf("/repos/%s/pulls/%d/files?per_page=100&page=%d", repo, number, page)
		if err := c.request(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			break
		}
	}
	return all, nil
}

// compareFilesMax is GitHub's documented cap on files returned by the compare
// endpoint.
const compareFilesMax = 300

// comparePageSize is the largest per_page GitHub honours for compare.
const comparePageSize = 100

// CompareFiles returns files changed between two commits.
//
// GitHub caps the compare endpoint at 300 files and paginates with page /
// per_page, so the loop stops on a short page, at the 300-file cap, or when a
// page adds nothing new. Entries are deduped by filename because GitHub can
// repeat a file across pages when the diff is large.
func (c *Client) CompareFiles(ctx context.Context, repo, base, head string) ([]ChangedFile, error) {
	all := make([]ChangedFile, 0, comparePageSize)
	seen := make(map[string]struct{}, comparePageSize)

	for page := 1; len(all) < compareFilesMax; page++ {
		var out struct {
			Files []ChangedFile `json:"files"`
		}
		path := fmt.Sprintf("/repos/%s/compare/%s...%s?per_page=%d&page=%d",
			repo, base, head, comparePageSize, page)
		if err := c.request(ctx, http.MethodGet, path, nil, &out); err != nil {
			return nil, err
		}

		added := 0
		for _, f := range out.Files {
			key := f.Filename
			if key == "" {
				key = f.PreviousFilename
			}
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			all = append(all, f)
			added++
			if len(all) >= compareFilesMax {
				break
			}
		}

		// A short page means the last page; a page with nothing new means the
		// server is ignoring `page` and would repeat itself forever.
		if len(out.Files) < comparePageSize || added == 0 {
			break
		}
	}
	return all, nil
}

// IsAncestor reports whether ancestor is part of descendant's history on the
// same branch. GitHub's compare endpoint reports "ahead" when descendant is
// ahead of ancestor and "identical" when they are the same commit; both mean
// ancestor is reachable from descendant. "behind" and "diverged" do not. A
// 404 (the commit was garbage-collected after a force-push) is not an error:
// the caller must treat the old review as inapplicable.
func (c *Client) IsAncestor(ctx context.Context, repo, ancestor, descendant string) (bool, error) {
	if ancestor == "" || descendant == "" {
		return false, nil
	}
	if ancestor == descendant {
		return true, nil
	}
	var out struct {
		Status string `json:"status"`
	}
	path := fmt.Sprintf("/repos/%s/compare/%s...%s?per_page=1", repo, ancestor, descendant)
	if err := c.request(ctx, http.MethodGet, path, nil, &out); err != nil {
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	switch out.Status {
	case "ahead", "identical":
		return true, nil
	default:
		// "behind" and "diverged" are both force-push/rewritten-history
		// signals. An unknown status fails closed so a full review runs.
		return false, nil
	}
}

// MergeRequest is the body for PUT /pulls/{n}/merge.
type MergeRequest struct {
	CommitTitle   string `json:"commit_title,omitempty"`
	CommitMessage string `json:"commit_message,omitempty"`
	SHA           string `json:"sha,omitempty"`
	MergeMethod   string `json:"merge_method,omitempty"`
}

// MergePullRequest merges a pull request. Pinning SHA prevents merging a commit
// that was never reviewed.
func (c *Client) MergePullRequest(ctx context.Context, repo string, number int, req MergeRequest) (string, error) {
	var out struct {
		SHA     string `json:"sha"`
		Merged  bool   `json:"merged"`
		Message string `json:"message"`
	}
	if err := c.request(ctx, http.MethodPut,
		fmt.Sprintf("/repos/%s/pulls/%d/merge", repo, number), req, &out); err != nil {
		return "", err
	}
	if !out.Merged {
		return "", fmt.Errorf("merge not completed: %s", out.Message)
	}
	return out.SHA, nil
}

// CreateReview posts a review, optionally with inline comments.
func (c *Client) CreateReview(ctx context.Context, repo string, number int, req ReviewRequest) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.request(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, number), req, &out)
	return out.ID, err
}

// CreateReviewComment posts one inline comment anchored to a line in the new
// file. It is the per-comment fallback when GitHub rejects a batched review,
// so the commit id is explicit and pins the anchor to the reviewed head.
func (c *Client) CreateReviewComment(ctx context.Context, repo string, number int, commitID string, comment ReviewComment) (int64, error) {
	body := struct {
		Body     string `json:"body"`
		CommitID string `json:"commit_id,omitempty"`
		Path     string `json:"path"`
		Line     int    `json:"line"`
		Side     string `json:"side,omitempty"`
	}{
		Body:     comment.Body,
		CommitID: commitID,
		Path:     comment.Path,
		Line:     comment.Line,
		Side:     comment.Side,
	}
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.request(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/pulls/%d/comments", repo, number), body, &out)
	return out.ID, err
}

// UpdateReview replaces a review body.
func (c *Client) UpdateReview(ctx context.Context, repo string, number int, reviewID int64, body string) error {
	return c.request(ctx, http.MethodPut,
		fmt.Sprintf("/repos/%s/pulls/%d/reviews/%d", repo, number, reviewID),
		map[string]string{"body": body}, nil)
}

// DeleteReview removes a previous bot review and its inline comments.
func (c *Client) DeleteReview(ctx context.Context, repo string, number int, reviewID int64) error {
	return c.request(ctx, http.MethodDelete,
		fmt.Sprintf("/repos/%s/pulls/%d/reviews/%d", repo, number, reviewID), nil, nil)
}

// CreateIssueComment posts a plain PR comment.
func (c *Client) CreateIssueComment(ctx context.Context, repo string, number int, body string) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	err := c.request(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/issues/%d/comments", repo, number),
		map[string]string{"body": body}, &out)
	return out.ID, err
}

// ListIssueComments returns repository comments created since a timestamp.
func (c *Client) ListIssueComments(ctx context.Context, repo string, since time.Time) ([]IssueComment, error) {
	var all []IssueComment
	for page := 1; page <= 10; page++ {
		var batch []IssueComment
		path := fmt.Sprintf("/repos/%s/issues/comments?per_page=100&page=%d&since=%s",
			repo, page, since.UTC().Format(time.RFC3339))
		if err := c.request(ctx, http.MethodGet, path, nil, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 100 {
			break
		}
	}
	return all, nil
}

// GetPermission returns the repository permission level for a user. It uses
// GitHub's collaborator permission endpoint and returns one of "admin",
// "write", "read", or "none". The endpoint responds 404 for non-collaborators
// instead of "none", so a 404 is normalized to "none".
//
// Both arguments become URL path segments, so they are validated before use:
// repo must be a plain owner/repo (url.PathEscape leaves "/" intact, so it
// cannot be the only defence) and user must be a single segment. Invalid input
// is an error, not "none", so a caller fails closed instead of silently
// granting or denying access.
func (c *Client) GetPermission(ctx context.Context, repo, user string) (string, error) {
	if repo == "" || user == "" {
		return "none", nil
	}
	if !config.ValidRepoName(repo) {
		return "", fmt.Errorf("github: GetPermission: invalid repository %q", repo)
	}
	if !validPathSegment(user) {
		return "", fmt.Errorf("github: GetPermission: invalid user %q", user)
	}
	var out struct {
		Permission string `json:"permission"`
		User       struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	err := c.request(ctx, http.MethodGet,
		fmt.Sprintf("/repos/%s/collaborators/%s/permission",
			url.PathEscape(repo), url.PathEscape(user)), nil, &out)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return "none", nil
		}
		return "", err
	}
	if out.Permission == "" {
		return "none", nil
	}
	return strings.ToLower(out.Permission), nil
}

// validPathSegment reports whether s can be interpolated into a single URL path
// segment without changing the path or the query string.
func validPathSegment(s string) bool {
	if s == "" || s != strings.TrimSpace(s) || len(s) > 100 {
		return false
	}
	if strings.ContainsAny(s, "/?#\\%") || strings.Contains(s, "..") {
		return false
	}
	for _, r := range s {
		// GitHub logins are alphanumerics and hyphens; anything else is either
		// unsafe in a path or not a login at all.
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
		default:
			return false
		}
	}
	return true
}

// contentResponse is the shared shape of the contents API and the blob API.
type contentResponse struct {
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
	SHA      string `json:"sha"`
	Size     int    `json:"size"`
}

// GetFile reads a repository file at the default branch.
func (c *Client) GetFile(ctx context.Context, repo, path string) ([]byte, error) {
	var out contentResponse
	if err := c.request(ctx, http.MethodGet, "/repos/"+repo+"/contents/"+escapeContentPath(path), nil, &out); err != nil {
		return nil, err
	}
	return c.decodeContent(ctx, repo, path, out)
}

// decodeContent turns a contents or blob payload into file bytes. GitHub omits
// inline content for files it will not inline (encoding "none", for files over
// 1 MB or binaries), so those are re-fetched from the blob endpoint. It never
// returns empty bytes for a file it could not read.
func (c *Client) decodeContent(ctx context.Context, repo, filePath string, out contentResponse) ([]byte, error) {
	switch strings.ToLower(out.Encoding) {
	case "base64":
		decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
		if err == nil {
			return decoded, nil
		}
		// A truncated or corrupt inline payload is recoverable through the blob
		// endpoint when the response carried a sha.
		if out.SHA == "" {
			return nil, fmt.Errorf("%w: decode %s: %v", ErrMissingContent, filePath, err)
		}
	case "none", "":
		// Fall through to the blob endpoint below.
	default:
		return nil, fmt.Errorf("%w: %q for %s", ErrUnsupportedEncoding, out.Encoding, filePath)
	}

	if out.SHA == "" {
		return nil, fmt.Errorf("%w: %s has no blob sha (encoding %q, size %d)",
			ErrMissingContent, filePath, out.Encoding, out.Size)
	}
	return c.getBlob(ctx, repo, out.SHA)
}

// getBlob fetches a git blob by sha and decodes its base64 content.
func (c *Client) getBlob(ctx context.Context, repo, sha string) ([]byte, error) {
	var out contentResponse
	path := fmt.Sprintf("/repos/%s/git/blobs/%s", repo, url.PathEscape(sha))
	if err := c.requestLimited(ctx, http.MethodGet, path, nil, &out, blobMaxResponseBytes); err != nil {
		return nil, err
	}
	if strings.ToLower(out.Encoding) != "base64" {
		return nil, fmt.Errorf("%w: blob %s encoding %q", ErrUnsupportedEncoding, sha, out.Encoding)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(out.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("decode blob %s: %w", sha, err)
	}
	return decoded, nil
}
