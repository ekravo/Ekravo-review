package config

import (
	"strings"
	"testing"
)

func TestValidateEndpointURLAllowsKnownProviders(t *testing.T) {
	// Regression: the previous validator only allowed ekravo.com, which broke
	// every deployment pointed at a mainstream provider.
	ok := []string{
		"https://ekravo.com/v1",
		"https://api.ekravo.com/v1",
		"https://api.openai.com/v1",
		"https://openrouter.ai/api/v1",
		"https://api.deepseek.com/v1",
		"https://api.anthropic.com/v1",
		"https://generativelanguage.googleapis.com/v1beta",
		"https://us-central1-aiplatform.googleapis.com/v1",
		"https://api.mistral.ai/v1",
		"https://api.groq.com/openai/v1",
		"https://api.together.xyz/v1",
		"https://api.x.ai/v1",
		"https://api.ollama.com/v1",
		"https://my-resource.openai.azure.com/openai/v1",
	}
	for _, raw := range ok {
		if err := ValidateEndpointURL(raw, nil); err != nil {
			t.Errorf("ValidateEndpointURL(%q) = %v, want nil", raw, err)
		}
	}
}

func TestValidateEndpointURLAllowsLoopbackOnlyOverHTTP(t *testing.T) {
	ok := []string{
		"http://127.0.0.1:8080/v1",
		"http://127.0.0.1/v1",
		"http://localhost:11434/v1",
		"http://[::1]:8080/v1",
		"https://127.0.0.1:8443/v1",
		"https://localhost/v1",
	}
	for _, raw := range ok {
		if err := ValidateEndpointURL(raw, nil); err != nil {
			t.Errorf("ValidateEndpointURL(%q) = %v, want nil", raw, err)
		}
	}

	// Plain http is only tolerated for loopback: a corporate gateway or a
	// public provider must be reached over TLS before a key is attached.
	bad := []string{
		"http://10.0.0.5/v1",
		"http://192.168.1.10:8000/v1",
		"http://api.openai.com/v1",
		"http://ekravo.com/v1",
		"http://gateway.corp.example/v1",
	}
	for _, raw := range bad {
		err := ValidateEndpointURL(raw, nil)
		if err == nil {
			t.Errorf("ValidateEndpointURL(%q) = nil, want error", raw)
			continue
		}
		if !strings.Contains(err.Error(), "requires https") {
			t.Errorf("ValidateEndpointURL(%q) = %v, want https requirement", raw, err)
		}
	}
}

func TestValidateEndpointURLRejectsEverythingElse(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"https://evil.example.com/v1",
		"https://ekravo.com.evil.example/v1",
		"https://notekravo.com/v1",
		"ftp://ekravo.com/v1",
		"file:///etc/passwd",
		"ekravo.com/v1",
		"https:///v1",
		"::::",
	}
	for _, raw := range bad {
		if err := ValidateEndpointURL(raw, nil); err == nil {
			t.Errorf("ValidateEndpointURL(%q) = nil, want error", raw)
		}
	}
}

func TestValidateEndpointURLCustomAllowlist(t *testing.T) {
	const corp = "https://llm.corp.example/v1"

	if err := ValidateEndpointURL(corp, nil); err == nil {
		t.Fatal("host outside the built-in list must be rejected without an allowlist")
	} else if !strings.Contains(err.Error(), "LLM_ALLOWED_HOSTS") {
		t.Errorf("err = %v, want a hint about LLM_ALLOWED_HOSTS", err)
	}

	if err := ValidateEndpointURL(corp, []string{"llm.corp.example"}); err != nil {
		t.Fatalf("explicit allowlist entry rejected: %v", err)
	}

	// Suffix patterns admit sibling hosts but not the bare domain.
	wildcard := []string{"*.corp.example"}
	if err := ValidateEndpointURL("https://other.corp.example/v1", wildcard); err != nil {
		t.Errorf("wildcard should admit subdomains: %v", err)
	}
	if err := ValidateEndpointURL("https://corp.example/v1", wildcard); err == nil {
		t.Error("wildcard must not match the bare domain")
	}

	// A different host on the list does not help.
	if err := ValidateEndpointURL(corp, []string{"api.other.example"}); err == nil {
		t.Error("unrelated allowlist entry must not approve the host")
	}

	// https is still mandatory for allowlisted remote hosts.
	if err := ValidateEndpointURL("http://llm.corp.example/v1", []string{"llm.corp.example"}); err == nil {
		t.Error("allowlisted host must still require https")
	}
}

func TestNormalizeAllowedHosts(t *testing.T) {
	got := NormalizeAllowedHosts([]string{
		" LLM.Corp.Example ",
		"https://api.corp.example/v1",
		"api.corp.example:8443",
		"*.gateway.internal",
		"*.gateway.internal",
		"*",
		"bad host",
		"",
	})
	want := []string{"llm.corp.example", "api.corp.example", "*.gateway.internal"}
	if len(got) != len(want) {
		t.Fatalf("NormalizeAllowedHosts = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("NormalizeAllowedHosts = %v, want %v", got, want)
		}
	}
}

func TestAllowedHostsFromEnv(t *testing.T) {
	t.Setenv("LLM_ALLOWED_HOSTS", "llm.corp.example, https://second.example:8443/v1")
	got := AllowedHostsFromEnv()
	if len(got) != 2 || got[0] != "llm.corp.example" || got[1] != "second.example" {
		t.Fatalf("AllowedHostsFromEnv = %v", got)
	}
}

func TestEffectiveAllowedHostsPrefersConfig(t *testing.T) {
	t.Setenv("LLM_ALLOWED_HOSTS", "from-env.example")

	got := EffectiveAllowedHosts(nil)
	if len(got) != 1 || got[0] != "from-env.example" {
		t.Fatalf("empty config should fall back to env, got %v", got)
	}

	got = EffectiveAllowedHosts([]string{"from-config.example"})
	if len(got) != 1 || got[0] != "from-config.example" {
		t.Fatalf("config should win over env, got %v", got)
	}
}

func TestConfigValidateChecksLLMBaseURL(t *testing.T) {
	c := validConfig()
	c.LLM.BaseURL = "https://api.openrouter.ai/v1"
	if err := c.Validate(); err != nil {
		t.Fatalf("known provider rejected: %v", err)
	}

	c = validConfig()
	c.LLM.BaseURL = "https://llm.corp.example/v1"
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "LLM_ALLOWED_HOSTS") {
		t.Fatalf("err = %v, want a LLM_ALLOWED_HOSTS hint", err)
	}

	c.LLM.AllowedHosts = []string{"llm.corp.example"}
	if err := c.Validate(); err != nil {
		t.Fatalf("allowlisted host rejected: %v", err)
	}

	c = validConfig()
	c.LLM.BaseURL = "https://llm.corp.example/v1"
	t.Setenv("LLM_ALLOWED_HOSTS", "llm.corp.example")
	if err := c.Validate(); err != nil {
		t.Fatalf("env allowlist not honoured: %v", err)
	}
}

func TestConfigValidateRejectsMalformedAllowlistEntry(t *testing.T) {
	c := validConfig()
	c.LLM.AllowedHosts = []string{"*"}
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "LLM_ALLOWED_HOSTS entry") {
		t.Fatalf("err = %v, want a malformed entry problem", err)
	}
}

func TestKnownProviderHostsIncludesEkravo(t *testing.T) {
	hosts := KnownProviderHosts()
	if len(hosts) < 5 {
		t.Fatalf("built-in provider list is suspiciously small: %v", hosts)
	}
	found := false
	for _, h := range hosts {
		if h == "ekravo.com" {
			found = true
		}
		if h != strings.ToLower(h) {
			t.Errorf("provider host %q must be lowercase", h)
		}
	}
	if !found {
		t.Fatal("built-in provider list must include ekravo.com")
	}
}
