package config

import (
	"testing"
)

// setMinimalEnv satisfies Validate so Load can be exercised end to end.
func setMinimalEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GITHUB_TOKEN", "test-token")
	t.Setenv("GITHUB_REPO", "o/r")
	t.Setenv("LLM_API_KEY", "test-key")
	t.Setenv("BOT_TRUSTED_LOGINS", "")
	t.Setenv("POLLER_WATERMARK_FILE", "")
}

func TestLoadDerivesWatermarkFileFromDBPath(t *testing.T) {
	setMinimalEnv(t)
	t.Setenv("DB_PATH", "/var/lib/ekravo/ekravo.db")

	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := "/var/lib/ekravo/poller-watermark.json"; c.Bot.WatermarkFile != want {
		t.Fatalf("WatermarkFile = %q, want %q", c.Bot.WatermarkFile, want)
	}
}

func TestLoadDefaultWatermarkFileSitsNextToDefaultDB(t *testing.T) {
	setMinimalEnv(t)
	t.Setenv("DB_PATH", "")

	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if want := "poller-watermark.json"; c.Bot.WatermarkFile != want {
		t.Fatalf("WatermarkFile = %q, want %q", c.Bot.WatermarkFile, want)
	}
}

func TestLoadHonoursWatermarkFileOverride(t *testing.T) {
	setMinimalEnv(t)
	t.Setenv("POLLER_WATERMARK_FILE", "/tmp/custom-watermark.json")

	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Bot.WatermarkFile != "/tmp/custom-watermark.json" {
		t.Fatalf("WatermarkFile = %q, want the POLLER_WATERMARK_FILE override", c.Bot.WatermarkFile)
	}
}

func TestLoadParsesTrustedLogins(t *testing.T) {
	setMinimalEnv(t)
	t.Setenv("BOT_TRUSTED_LOGINS", " Deploy-Bot , ops-team ,, ")

	c, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"Deploy-Bot", "ops-team"}
	if len(c.Bot.TrustedLogins) != len(want) {
		t.Fatalf("TrustedLogins = %v, want %v", c.Bot.TrustedLogins, want)
	}
	for i := range want {
		if c.Bot.TrustedLogins[i] != want[i] {
			t.Fatalf("TrustedLogins = %v, want %v", c.Bot.TrustedLogins, want)
		}
	}
}
