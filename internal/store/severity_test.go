package store

import (
	"fmt"
	"strings"
	"testing"
)

// TestHighestSeverityReadsOnlyFindingFields pins the exact-field scan: a
// "severity" token that appears inside a finding's text is data, not a ranking.
func TestHighestSeverityReadsOnlyFindingFields(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"empty", "", ""},
		{"whitespace", "  \n\t ", ""},
		{"not json", "not json at all", ""},
		{"array of findings", `[{"severity":"low"},{"severity":"high"},{"severity":"medium"}]`, "high"},
		{"single finding", `[{"title":"x","severity":"critical"}]`, "critical"},
		{"top-level object", `{"severity":"critical","title":"nested payload"}`, "critical"},
		{"normalises case and space", `[{"severity":" HIGH "}]`, "high"},
		{"unknown severity ignored", `[{"severity":"catastrophic"},{"severity":"low"}]`, "low"},
		{"non-string severity", `[{"severity":3},{"severity":"low"}]`, "low"},

		// A finding whose title, body, or fix text contains the literal JSON
		// fragment must not promote the review. This is the regression the raw
		// substring scan shipped with.
		{"literal key in title", `[{"title":"payload \"severity\":\"critical\" here","severity":"low","body":"b"}]`, "low"},
		{"literal key in body", `[{"title":"t","severity":"low","body":"the word \"severity\": \"critical\" is not a field"}]`, "low"},
		{"literal key in fix", `[{"severity":"medium","fix":"set \"severity\":\"critical\" in the config"}]`, "medium"},
		{"nested object", `[{"severity":"low","meta":{"severity":"critical"}}]`, "low"},
		{"nested array", `[{"severity":"low","tags":[{"severity":"critical"}]}]`, "low"},
		{"trailing garbage", `[{"severity":"high"}] trailing`, "high"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := HighestSeverity(tc.raw); got != tc.want {
				t.Fatalf("HighestSeverity(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// TestHighestSeverityScansWithoutAllocatingPerFinding guards the reason this
// lives in the store instead of decoding: the scan must not allocate per
// finding, because it runs for every saved review.
func TestHighestSeverityScansWithoutAllocatingPerFinding(t *testing.T) {
	const findings = 2000
	blob := &strings.Builder{}
	blob.WriteString("[")
	for i := 0; i < findings; i++ {
		if i > 0 {
			blob.WriteString(",")
		}
		sev := "low"
		if i == findings-1 {
			sev = "high"
		}
		fmt.Fprintf(blob, `{"title":"finding %d","severity":"%s","body":"%s"}`,
			i, sev, strings.Repeat("x", 400))
	}
	blob.WriteString("]")
	raw := blob.String()

	if got := HighestSeverity(raw); got != "high" {
		t.Fatalf("HighestSeverity = %q, want high", got)
	}
	allocs := testing.AllocsPerRun(5, func() { _ = HighestSeverity(raw) })
	// The bound is deliberately loose: allocation counts drift across Go
	// versions and architectures. A per-finding decode would allocate
	// thousands of times, so anything near that still fails.
	if allocs > 64 {
		t.Fatalf("HighestSeverity allocated %.1f times for %d findings; the list path must not decode findings", allocs, findings)
	}
}
