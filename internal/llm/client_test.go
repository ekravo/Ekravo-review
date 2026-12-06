package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
)

func testClient(t *testing.T, srv *httptest.Server, models ...string) *Client {
	t.Helper()
	return New(config.LLM{
		BaseURL: srv.URL, APIKey: "test", Models: models,
		Timeout: 5 * time.Second, MaxTokens: 100, Temperature: 0,
	})
}

func writeCompletion(w http.ResponseWriter, content string) {
	writeCompletionWithFinish(w, content, "stop")
}

func writeCompletionWithFinish(w http.ResponseWriter, content, finish string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"model": "served",
		"choices": []any{map[string]any{
			"message":       map[string]any{"content": content},
			"finish_reason": finish,
		}},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
}

func TestPostRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxResponseBytes+1))
	}))
	defer srv.Close()

	c := testClient(t, srv, "m1")
	_, apiErr := c.post(context.Background(), chatRequest{Model: "m1"})
	if !errors.Is(apiErr, ErrResponseTooLarge) {
		t.Fatalf("apiErr = %v, want ErrResponseTooLarge", apiErr)
	}
}

func TestChatFallsBackAfterServerError(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		seen = append(seen, req.Model)
		if req.Model == "primary" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream down"))
			return
		}
		writeCompletion(w, "ok")
	}))
	defer srv.Close()

	c := testClient(t, srv, "primary", "backup")
	res, err := c.Chat(context.Background(), "sys", "user", Options{})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Content != "ok" || res.Model != "backup" {
		t.Fatalf("result = %+v", res)
	}
	if len(seen) != 2 || seen[0] != "primary" || seen[1] != "backup" {
		t.Fatalf("models tried = %v", seen)
	}
	if res.Usage.TotalTokens != 15 {
		t.Errorf("usage = %+v", res.Usage)
	}
}

func TestJSONFallsBackOnInvalidJSON(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		seen = append(seen, req.Model)
		if req.Model == "primary" {
			writeCompletion(w, "Sure! Here is a review of your code.")
			return
		}
		writeCompletion(w, "```json\n{\"findings\":[]}\n```")
	}))
	defer srv.Close()

	c := testClient(t, srv, "primary", "backup")
	res, err := c.JSON(context.Background(), "sys", "user", Options{})
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if res.Model != "backup" {
		t.Fatalf("model = %q, want backup", res.Model)
	}
	if string(res.Raw) != `{"findings":[]}` {
		t.Fatalf("raw = %s", res.Raw)
	}
	if len(seen) != 2 {
		t.Fatalf("calls = %v", seen)
	}
}

func TestChatRetriesWithoutResponseFormatWhenRejected(t *testing.T) {
	var formats []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		formats = append(formats, req.ResponseFormat != nil)
		if req.ResponseFormat != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"response_format is available only for OpenRouter-backed models"}}`))
			return
		}
		writeCompletion(w, `{"findings":[]}`)
	}))
	defer srv.Close()

	c := testClient(t, srv, "only")
	if _, err := c.JSON(context.Background(), "sys", "user", Options{}); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if len(formats) != 2 || !formats[0] || formats[1] {
		t.Fatalf("response_format flags = %v", formats)
	}
}

func TestJSONRetriesWithLargerBudgetWhenTruncated(t *testing.T) {
	var budgets []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		budgets = append(budgets, req.MaxTokens)
		if len(budgets) == 1 {
			writeCompletionWithFinish(w, `{"findings":[{"file":"a.go",`, "length")
			return
		}
		writeCompletion(w, `{"findings":[]}`)
	}))
	defer srv.Close()

	c := testClient(t, srv, "only")
	res, err := c.JSON(context.Background(), "sys", "user", Options{MaxTokens: 512})
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if string(res.Raw) != `{"findings":[]}` {
		t.Fatalf("raw = %s", res.Raw)
	}
	// max_tokens is an upper bound, not a verbosity control: a truncation means
	// the model ran out of room, so the retry must raise the budget.
	if len(budgets) != 2 || budgets[0] != 512 || budgets[1] != 1024 {
		t.Fatalf("budgets = %v, want [512 1024] (retry must double the budget, not halve it)", budgets)
	}
}

func TestJSONRetryUsesConfiguredMaxTokensNotCap(t *testing.T) {
	// The retry budget must be derived from the configured ceiling, not from a
	// hard-coded value: with LLM_MAX_TOKENS=8192 the retry doubles to the cap.
	var budgets []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		budgets = append(budgets, req.MaxTokens)
		if len(budgets) == 1 {
			writeCompletionWithFinish(w, `{"findings":[`, "length")
			return
		}
		writeCompletion(w, `{"findings":[]}`)
	}))
	defer srv.Close()

	c := testClient(t, srv, "only")
	c.maxTokens = 8192
	if _, err := c.JSON(context.Background(), "sys", "user", Options{}); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if len(budgets) != 2 {
		t.Fatalf("budgets = %v, want 2 calls", budgets)
	}
	if budgets[0] != 8192 {
		t.Fatalf("first budget = %d, want 8192", budgets[0])
	}
	if budgets[1] <= budgets[0] {
		t.Fatalf("retry budget %d must be larger than initial %d", budgets[1], budgets[0])
	}
	if budgets[1] != 16384 {
		t.Fatalf("retry budget = %d, want the 16384 cap", budgets[1])
	}
}

// TestLargerBudgetDoublesAndCaps pins the retry-budget rule.
func TestLargerBudgetDoublesAndCaps(t *testing.T) {
	cases := []struct{ in, want int }{
		{0, 512},
		{-1, 512},
		{50, 256},
		{256, 512},
		{512, 1024},
		{4096, 8192},
		{8192, 16384},
		{16384, 16384},
		{100000, 16384},
	}
	for _, c := range cases {
		if got := largerBudget(c.in); got != c.want {
			t.Errorf("largerBudget(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestJSONTruncationFallsBackToNextModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Model == "truncating" {
			writeCompletionWithFinish(w, `{"findings":[`, "length")
			return
		}
		writeCompletion(w, `{"findings":[]}`)
	}))
	defer srv.Close()

	c := testClient(t, srv, "truncating", "backup")
	res, err := c.JSON(context.Background(), "sys", "user", Options{MaxTokens: 50})
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	if res.Model != "backup" {
		t.Fatalf("model = %q, want backup", res.Model)
	}
}

func TestAuthFailureStopsChain(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
	}))
	defer srv.Close()

	c := testClient(t, srv, "a", "b", "c")
	if _, err := c.Chat(context.Background(), "sys", "user", Options{}); err == nil {
		t.Fatal("expected error")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (auth failure is fatal)", calls)
	}
}

func TestForbiddenContinuesChain(t *testing.T) {
	// 403 means "this model cannot serve this request" and must fall through
	// to the next model rather than aborting the entire chain.
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		seen = append(seen, req.Model)
		switch req.Model {
		case "primary":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"model blocked for this region"}}`))
		case "secondary":
			writeCompletion(w, "fallback ok")
		default:
			t.Errorf("unexpected model %q", req.Model)
		}
	}))
	defer srv.Close()

	c := testClient(t, srv, "primary", "secondary")
	res, err := c.Chat(context.Background(), "sys", "user", Options{})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Content != "fallback ok" || res.Model != "secondary" {
		t.Fatalf("result = %+v", res)
	}
	if len(seen) != 2 {
		t.Fatalf("models tried = %v, want primary then secondary", seen)
	}
}

func TestExtractJSONSkipsInvalidBrace(t *testing.T) {
	// The model emitted a stray opening brace followed by prose, then later
	// produced a valid JSON object. The extractor must keep scanning past
	// the first invalid candidate instead of giving up.
	in := "Some preamble {\"this is not\": json} and then the real answer {\"findings\":[{\"file\":\"a.go\"}]} trailing prose"
	got, err := ExtractJSON(in)
	if err != nil {
		t.Fatalf("ExtractJSON: %v", err)
	}
	if string(got) != `{"findings":[{"file":"a.go"}]}` {
		t.Fatalf("got %s, want the second (valid) JSON value", got)
	}
}

func TestExtractJSONSkipsInvalidArray(t *testing.T) {
	in := "[garbage not json] then {\"ok\":1}"
	got, err := ExtractJSON(in)
	if err != nil {
		t.Fatalf("ExtractJSON: %v", err)
	}
	if string(got) != `{"ok":1}` {
		t.Fatalf("got %s", got)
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
		{"https ekravo with trailing slash", "https://ekravo.com/", false},
		{"https unknown host", "https://evil.example.com/v1", true},
		{"http loopback", "http://127.0.0.1:8080/v1", false},
		{"http localhost", "http://localhost:11434/v1", false},
		{"http non-loopback remote", "http://ekravo.com/v1", true},
		{"http non-loopback private", "http://10.0.0.5/v1", true},
		{"https loopback", "https://127.0.0.1:8443/v1", false},
		{"ftp scheme", "ftp://ekravo.com/v1", true},
		{"missing scheme", "ekravo.com/v1", true},
		{"missing host", "https:///v1", true},
		{"not a url", "::::", true},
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

func TestNewRejectsInsecureRemoteBaseURL(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		// If validation worked correctly this handler must never run.
		writeCompletion(w, "should not be reached")
	}))
	defer srv.Close()

	// A loopback http URL is allowed, but the test server host string is
	// bound to 127.0.0.1; we instead force the rejection by handing the
	// client a non-loopback host.
	c := New(config.LLM{
		BaseURL: "http://example.com/v1",
		APIKey:  "secret-key",
		Models:  []string{"only"},
		Timeout: 2 * time.Second,
	})
	if _, err := c.Chat(context.Background(), "sys", "user", Options{}); err == nil {
		t.Fatal("expected Chat to fail without contacting the network")
	}
	if _, err := c.JSON(context.Background(), "sys", "user", Options{}); err == nil {
		t.Fatal("expected JSON to fail without contacting the network")
	}
	if err := c.Ping(context.Background()); err == nil {
		t.Fatal("expected Ping to fail without contacting the network")
	}
	if calls != 0 {
		t.Fatalf("server received %d requests; the API key must never leave the process", calls)
	}
}

func TestNewAllowsLoopbackHTTPServer(t *testing.T) {
	// httptest.NewServer binds a loopback http server; validation must allow
	// it so the existing test fixtures continue to work.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeCompletion(w, "hello from loopback")
	}))
	defer srv.Close()

	c := New(config.LLM{
		BaseURL: srv.URL, APIKey: "k", Models: []string{"only"},
		Timeout: 5 * time.Second, MaxTokens: 64,
	})
	res, err := c.Chat(context.Background(), "sys", "user", Options{})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if res.Content != "hello from loopback" {
		t.Fatalf("content = %q", res.Content)
	}
}

func TestNewRejectsNonLoopbackHTTPAndUnknownHosts(t *testing.T) {
	bad := []string{
		"http://10.0.0.1/v1",
		"http://192.168.1.1/v1",
		"http://ekravo.com/v1",
		"https://evil.example.com/v1",
		"ftp://ekravo.com/v1",
	}
	for _, url := range bad {
		c := New(config.LLM{BaseURL: url, APIKey: "k", Models: []string{"only"}})
		if !c.invalid {
			t.Errorf("URL %q should have been rejected", url)
		}
		if err := c.invalidErr(); err == nil {
			t.Errorf("URL %q: invalidErr() = nil, want error", url)
		}
	}
}

func TestExtractJSON(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
		fail bool
	}{
		{"plain object", `{"findings":[]}`, `{"findings":[]}`, false},
		{"fenced", "```json\n{\"a\":1}\n```", `{"a":1}`, false},
		{"leading prose", `Here you go: {"findings":[{"x":"}{"}]} done`, `{"findings":[{"x":"}{"}]}`, false},
		{"bare array", `[{"a":1}]`, `[{"a":1}]`, false},
		{"empty", "", "", true},
		{"prose only", "no json here", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ExtractJSON(tc.in)
			if tc.fail {
				if err == nil {
					t.Fatalf("expected error, got %s", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ExtractJSON: %v", err)
			}
			if string(got) != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestNewAcceptsKnownProviderHosts(t *testing.T) {
	// Regression: the previous validator only allowed ekravo.com, which made
	// every deployment pointed at a mainstream provider fail every review.
	ok := []string{
		"https://ekravo.com/v1",
		"https://api.openrouter.ai/v1",
		"https://openrouter.ai/api/v1",
		"https://api.deepseek.com/v1",
		"https://api.anthropic.com/v1",
		"https://generativelanguage.googleapis.com/v1beta",
		"https://api.openai.com/v1",
	}
	for _, url := range ok {
		c := New(config.LLM{BaseURL: url, APIKey: "k", Models: []string{"only"}})
		if err := c.BaseURLValidationError(); err != nil {
			t.Errorf("New(%q) rejected: %v", url, err)
		}
	}
}

func TestNewAcceptsAllowlistedHost(t *testing.T) {
	const corp = "https://llm.corp.example/v1"

	c := New(config.LLM{
		BaseURL: corp, APIKey: "k", Models: []string{"only"},
		AllowedHosts: []string{"LLM.Corp.Example"},
	})
	if err := c.BaseURLValidationError(); err != nil {
		t.Fatalf("configured allowlist entry rejected: %v", err)
	}

	// The documented env escape hatch must work for embedders that build a
	// config literal without AllowedHosts.
	t.Setenv("LLM_ALLOWED_HOSTS", "llm.corp.example")
	c = New(config.LLM{BaseURL: corp, APIKey: "k", Models: []string{"only"}})
	if err := c.BaseURLValidationError(); err != nil {
		t.Fatalf("LLM_ALLOWED_HOSTS not honoured: %v", err)
	}

	// An unrelated allowlist entry must not approve the host.
	c = New(config.LLM{
		BaseURL: corp, APIKey: "k", Models: []string{"only"},
		AllowedHosts: []string{"api.other.example"},
	})
	err := c.BaseURLValidationError()
	if err == nil {
		t.Fatal("unrelated allowlist entry must not approve the host")
	}
	if !strings.Contains(err.Error(), "LLM_ALLOWED_HOSTS") {
		t.Errorf("err = %v, want a LLM_ALLOWED_HOSTS hint", err)
	}
}

func TestChatOverLoopbackTLS(t *testing.T) {
	var gotAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		writeCompletion(w, "tls ok")
	}))
	defer srv.Close()

	c := New(config.LLM{
		BaseURL: srv.URL, APIKey: "secret", Models: []string{"only"},
		Timeout: 5 * time.Second, MaxTokens: 64,
	})
	if err := c.BaseURLValidationError(); err != nil {
		t.Fatalf("loopback https rejected: %v", err)
	}
	c.http = srv.Client() // trusts the test server certificate

	res, err := c.Chat(context.Background(), "sys", "user", Options{})
	if err != nil {
		t.Fatalf("Chat over TLS: %v", err)
	}
	if res.Content != "tls ok" {
		t.Fatalf("content = %q", res.Content)
	}
	if gotAuth != "Bearer secret" {
		t.Fatalf("authorization = %q, want the key sent over the validated TLS connection", gotAuth)
	}
}

func TestChatOverTLSWithAllowlistedHost(t *testing.T) {
	var gotHost, gotAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotAuth = r.Header.Get("Authorization")
		writeCompletion(w, "corp ok")
	}))
	defer srv.Close()

	// example.com is not a built-in provider, so it only works because the
	// operator allowlist names it. The httptest certificate is issued for
	// example.com, so this exercises a real TLS handshake and hostname check.
	c := New(config.LLM{
		BaseURL: "https://example.com/v1", APIKey: "secret", Models: []string{"only"},
		Timeout: 5 * time.Second, MaxTokens: 64,
		AllowedHosts: []string{"example.com"},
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

	res, err := c.Chat(context.Background(), "sys", "user", Options{})
	if err != nil {
		t.Fatalf("Chat over allowlisted TLS: %v", err)
	}
	if res.Content != "corp ok" {
		t.Fatalf("content = %q", res.Content)
	}
	if gotAuth != "Bearer secret" {
		t.Fatalf("authorization = %q", gotAuth)
	}
	if !strings.Contains(gotHost, "example.com") {
		t.Fatalf("host = %q, want the allowlisted host", gotHost)
	}
}
