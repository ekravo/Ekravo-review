package version

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The values below are the defaults used for an unstamped local build. Release
// builds override them with -ldflags, but they must never be empty: the CLI
// prints them and the startup log records them.
func TestBuildMetadataHasUsableDefaults(t *testing.T) {
	cases := []struct {
		name  string
		value string
	}{
		{"Version", Version},
		{"Commit", Commit},
		{"Date", Date},
	}
	for _, tc := range cases {
		if strings.TrimSpace(tc.value) == "" {
			t.Fatalf("%s is empty; a build without -ldflags must still report usable metadata", tc.name)
		}
		if strings.ContainsAny(tc.value, "\n\r") {
			t.Fatalf("%s = %q, want a single-line value", tc.name, tc.value)
		}
	}
}

func TestResolveVersionPrefersLdflagsThenModule(t *testing.T) {
	cases := []struct {
		name    string
		stamped string
		module  string
		want    string
	}{
		{"ldflags wins", "v2.3.4", "v9.9.9", "v2.3.4"},
		{"module fills an unstamped build", DevVersion, "v2.3.4", "v2.3.4"},
		{"devel module keeps the dev marker", DevVersion, "(devel)", DevVersion},
		{"empty module keeps the dev marker", DevVersion, "", DevVersion},
	}
	for _, tc := range cases {
		if got := resolveVersion(tc.stamped, tc.module); got != tc.want {
			t.Errorf("%s: resolveVersion(%q, %q) = %q, want %q",
				tc.name, tc.stamped, tc.module, got, tc.want)
		}
	}
}

// TestLdflagsOverrideBuildMetadata proves the release stamping mechanism: a
// build with -X replaces every default the CLI prints. It builds the real
// command once, so it also catches a rename of the version package path.
func TestLdflagsOverrideBuildMetadata(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the command binary")
	}
	bin := filepath.Join(t.TempDir(), "ekravo-review")
	const pkg = "github.com/ekravo/Ekravo-review/v2/internal/version"
	ldflags := "-s -w -X " + pkg + ".Version=v9.9.9 -X " + pkg + ".Commit=deadbee -X " + pkg + ".Date=2026-01-02T03:04:05Z"
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags", ldflags, "-o", bin, "./cmd/ekravo-review")
	cmd.Dir = "../.."
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "-version").CombinedOutput()
	if err != nil {
		t.Fatalf("stamped binary -version: %v\n%s", err, out)
	}
	got := strings.TrimSpace(string(out))
	want := "ekravo-review v9.9.9 (commit deadbee, built 2026-01-02T03:04:05Z)"
	if got != want {
		t.Fatalf("version output = %q, want %q", got, want)
	}
}
