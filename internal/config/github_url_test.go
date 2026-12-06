package config

import (
	"net/url"
	"strings"
	"testing"
)

// TestConfigValidateRejectsPlaintextGitHubAPIURL pins the round-2 security
// finding: GITHUB_API_URL carries the installation token and the App JWT, so a
// plaintext remote host must fail validation instead of leaking credentials.
func TestConfigValidateRejectsPlaintextGitHubAPIURL(t *testing.T) {
	c := validConfig()
	c.GitHub.BaseURL = "http://ghe.example/api/v3"
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "GITHUB_API_URL") {
		t.Fatalf("err = %v, want a GITHUB_API_URL problem", err)
	}
	if !strings.Contains(err.Error(), "requires https") {
		t.Fatalf("err = %v, want an https requirement", err)
	}
}

func TestConfigValidateAcceptsLoopbackAndHTTPSGitHubAPIURL(t *testing.T) {
	for _, raw := range []string{
		"http://127.0.0.1:8080",
		"http://127.0.0.1:8080/api/v3",
		"http://localhost:8080/api/v3",
		"http://[::1]:8080",
		"https://127.0.0.1:8443/api/v3",
		"https://ghe.example/api/v3",
		"https://api.github.com",
	} {
		c := validConfig()
		c.GitHub.BaseURL = raw
		if err := c.Validate(); err != nil {
			t.Errorf("GITHUB_API_URL=%q rejected: %v", raw, err)
		}
	}
}

func TestConfigValidateRejectsMalformedGitHubAPIURL(t *testing.T) {
	for _, raw := range []string{
		"ghe.example/api/v3",
		"ftp://ghe.example/api/v3",
		"https://",
		"://ghe.example",
	} {
		c := validConfig()
		c.GitHub.BaseURL = raw
		if err := c.Validate(); err == nil {
			t.Errorf("GITHUB_API_URL=%q accepted, want a validation error", raw)
		}
	}
}

// TestValidateGitHubAPIURL pins the rule shape itself, independent of the
// rest of Config.Validate.
func TestValidateGitHubAPIURL(t *testing.T) {
	ok := []string{
		"https://api.github.com",
		"https://ghe.example/api/v3",
		"http://127.0.0.1:8080/api/v3",
		"http://localhost:8080",
	}
	for _, raw := range ok {
		if err := ValidateGitHubAPIURL(raw); err != nil {
			t.Errorf("ValidateGitHubAPIURL(%q) = %v, want nil", raw, err)
		}
	}

	bad := []string{
		"",
		"   ",
		"http://ghe.example/api/v3",
		"http://10.0.0.5/api/v3",
		"ftp://ghe.example/api/v3",
		"https://",
	}
	for _, raw := range bad {
		if err := ValidateGitHubAPIURL(raw); err == nil {
			t.Errorf("ValidateGitHubAPIURL(%q) = nil, want an error", raw)
		}
	}
}

// TestGitHubRedirectAllowed pins the redirect rule the HTTP client applies: a
// token-bearing request may not be downgraded to cleartext on a remote host.
func TestGitHubRedirectAllowed(t *testing.T) {
	mustParse := func(raw string) *url.URL {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", raw, err)
		}
		return u
	}
	allowed := []string{
		"https://ghe.example/api/v3",
		"https://127.0.0.1:8443/api/v3",
		"http://127.0.0.1:8080/api/v3",
		"http://localhost:8080/api/v3",
	}
	for _, raw := range allowed {
		if !GitHubRedirectAllowed(mustParse(raw)) {
			t.Errorf("GitHubRedirectAllowed(%q) = false, want true", raw)
		}
	}
	denied := []string{
		"http://ghe.example/api/v3",
		"http://10.0.0.5/api/v3",
		"ftp://ghe.example/api/v3",
	}
	for _, raw := range denied {
		if GitHubRedirectAllowed(mustParse(raw)) {
			t.Errorf("GitHubRedirectAllowed(%q) = true, want false", raw)
		}
	}
	if GitHubRedirectAllowed(nil) {
		t.Error("GitHubRedirectAllowed(nil) = true, want false")
	}
}
