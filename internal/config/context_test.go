package config

import "testing"

func TestDefaultContextKeepsTriStateDefaults(t *testing.T) {
	def := DefaultContext()
	if !def.LearningsEnabled() || !def.SimHashEnabled() {
		t.Fatal("documented defaults must keep learnings and simhash on")
	}
	if def.MaxChars != 10_000 || def.MaxTotalChars != 30_000 || def.RatioMax != 0.35 {
		t.Fatalf("defaults = %+v", def)
	}
}

func TestContextWithDefaultsDoesNotClobberDefaults(t *testing.T) {
	got := Context{Mode: "on"}.WithDefaults()
	def := DefaultContext()

	if got.Fetch != def.Fetch || got.CacheDir != def.CacheDir ||
		got.MaxChars != def.MaxChars || got.MaxTotalChars != def.MaxTotalChars ||
		got.MaxFiles != def.MaxFiles || got.MaxFileKB != def.MaxFileKB ||
		got.MaxRepoMB != def.MaxRepoMB || got.CacheRows != def.CacheRows ||
		got.RatioMax != def.RatioMax || got.MinDiffChars != def.MinDiffChars ||
		got.Timeout != def.Timeout || got.Workers != def.Workers {
		t.Fatalf("zero fields clobbered the defaults: %+v", got)
	}
	if !got.LearningsEnabled() || !got.SimHashEnabled() {
		t.Fatalf("zero-value context switched off learnings/simhash: %+v", got)
	}
	if got.Mode != "on" {
		t.Fatalf("Mode = %q, want the configured value", got.Mode)
	}
}

func TestContextWithDefaultsHonoursExplicitValues(t *testing.T) {
	off := false
	got := Context{Mode: "on", MaxChars: 5000, SimHash: &off}.WithDefaults()
	if got.MaxChars != 5000 {
		t.Fatalf("MaxChars = %d, want 5000", got.MaxChars)
	}
	if got.SimHashEnabled() {
		t.Fatal("an explicit false must disable simhash")
	}
	if !got.LearningsEnabled() {
		t.Fatal("learnings default must stay on")
	}
}

func TestLoadContextMatchesDefaultContext(t *testing.T) {
	setMinimalEnv(t)
	for _, key := range []string{
		"CONTEXT_MODE", "CONTEXT_FETCH", "CONTEXT_CACHE_DIR", "CONTEXT_MAX_CHARS",
		"CONTEXT_MAX_TOTAL_CHARS", "CONTEXT_MAX_FILES", "CONTEXT_MAX_FILE_KB",
		"CONTEXT_MAX_REPO_MB", "CONTEXT_CACHE_ROWS", "CONTEXT_RATIO_MAX",
		"CONTEXT_MIN_DIFF_CHARS", "CONTEXT_TIMEOUT", "CONTEXT_PARSE_WORKERS",
		"CONTEXT_LANGS", "CONTEXT_LEARNINGS", "CONTEXT_SIMHASH",
	} {
		t.Setenv(key, "")
	}

	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	def := DefaultContext()
	got := c.Context
	if got.Mode != def.Mode || got.Fetch != def.Fetch || got.CacheDir != def.CacheDir ||
		got.MaxChars != def.MaxChars || got.MaxTotalChars != def.MaxTotalChars ||
		got.MaxFiles != def.MaxFiles || got.MaxFileKB != def.MaxFileKB ||
		got.MaxRepoMB != def.MaxRepoMB || got.CacheRows != def.CacheRows ||
		got.RatioMax != def.RatioMax || got.MinDiffChars != def.MinDiffChars ||
		got.Timeout != def.Timeout || got.Workers != def.Workers {
		t.Fatalf("Load context = %+v, want %+v", got, def)
	}
	if !got.LearningsEnabled() || !got.SimHashEnabled() {
		t.Fatal("Load disabled learnings/simhash by default")
	}
}
