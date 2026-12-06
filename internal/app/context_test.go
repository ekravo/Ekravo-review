package app

import (
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/repocontext"
)

func TestWebBaseURLKeepsGHESHost(t *testing.T) {
	cases := map[string]string{
		"":                                    "https://github.com",
		"https://api.github.com":              "https://github.com",
		"https://api.github.com/":             "https://github.com",
		"https://github.com":                  "https://github.com",
		"https://ghe.example.com":             "https://ghe.example.com",
		"https://ghe.example.com/api/v3":      "https://ghe.example.com",
		"https://ghe.example.com/api/v3/":     "https://ghe.example.com",
		"ghe.example.com/api/v3":              "https://ghe.example.com",
		"https://ghe.example.com:8443/api/v3": "https://ghe.example.com:8443",
		"http://ghe.internal/api/v3":          "http://ghe.internal",
	}
	for in, want := range cases {
		if got := webBaseURL(in); got != want {
			t.Errorf("webBaseURL(%q) = %q, want %q", in, got, want)
		}
	}

	// A GHES base must never be rewritten to github.com: that would clone a
	// same-named public repository and send the enterprise token there.
	for _, in := range []string{"ghe.example.com/api/v3", "https://ghe.example.com/api/v3", "://broken"} {
		if got := webBaseURL(in); got == "https://github.com" {
			t.Errorf("webBaseURL(%q) fell back to github.com", in)
		}
	}
}

func TestContextOptionsKeepDefaultsForZeroConfig(t *testing.T) {
	def := repocontext.DefaultOptions()
	got := contextOptions(config.Context{})

	if got.Fetch != def.Fetch || got.CacheDir != def.CacheDir ||
		got.MaxChars != def.MaxChars || got.MaxTotalChars != def.MaxTotalChars ||
		got.MaxFiles != def.MaxFiles || got.MaxFileKB != def.MaxFileKB ||
		got.MaxRepoMB != def.MaxRepoMB || got.CacheRows != def.CacheRows ||
		got.RatioMax != def.RatioMax || got.MinDiffChars != def.MinDiffChars ||
		got.Timeout != def.Timeout || got.Workers != def.Workers {
		t.Fatalf("zero config clobbered engine defaults: got %+v, want %+v", got, def)
	}
	if !got.SimHash || !got.Learnings {
		t.Fatalf("zero config switched off simhash/learnings: %+v", got)
	}
}

func TestContextOptionsHonourExplicitValues(t *testing.T) {
	got := contextOptions(config.Context{Mode: "on", MaxChars: 4000, Fetch: "git"})
	if got.MaxChars != 4000 {
		t.Fatalf("MaxChars = %d, want 4000", got.MaxChars)
	}
	if got.Fetch != "git" {
		t.Fatalf("Fetch = %q, want git", got.Fetch)
	}
	if want := repocontext.DefaultOptions().MaxFiles; got.MaxFiles != want {
		t.Fatalf("MaxFiles = %d, want the default %d", got.MaxFiles, want)
	}
}
