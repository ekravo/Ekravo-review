package version

import (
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
