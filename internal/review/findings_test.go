package review

import (
	"strings"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/diff"
)

const patch = "@@ -1,2 +1,4 @@\n context\n+added one\n+added two\n context two\n"

func files(t *testing.T) []*diff.File {
	t.Helper()
	f, err := diff.ParseFilePatch("app/main.go", "modified", patch)
	if err != nil {
		t.Fatal(err)
	}
	return []*diff.File{f}
}

func TestParseFindingsAcceptsModelVariants(t *testing.T) {
	cases := map[string]string{
		"envelope":      `{"findings":[{"file":"app/main.go","line":2,"severity":"high","category":"security","title":"t","fix":"f"}]}`,
		"bare array":    `[{"file":"app/main.go","line":2,"severity":"high","category":"security","title":"t","fix":"f"}]`,
		"issues key":    `{"issues":[{"path":"app/main.go","line":2,"severity":"HIGH","category":"BUG","summary":"t","suggestion":"f"}]}`,
		"nested review": `{"review":{"findings":[{"file":"app/main.go","line":2,"severity":"high","category":"bug","title":"t","fix":"f"}]}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			got, dropped, err := ParseFindings([]byte(raw))
			if err != nil {
				t.Fatalf("ParseFindings: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("findings = %d, want 1 (dropped = %+v)", len(got), dropped)
			}
			if got[0].File != "app/main.go" || got[0].Line != 2 || got[0].Title == "" {
				t.Fatalf("parsed = %+v", got[0])
			}
		})
	}
}

// TestParseFindingsRejectsInvalidWithReason pins R-14: schema violations are
// dropped with a reason instead of being coerced into a plausible finding.
func TestParseFindingsRejectsInvalidWithReason(t *testing.T) {
	valid := `{"file":"app/main.go","line":2,"severity":"high","category":"bug","title":"t","fix":"f"}`
	cases := map[string]struct {
		raw  string
		want string
	}{
		"string line": {
			`{"file":"app/main.go","line":"2","severity":"high","category":"bug","title":"t"}`,
			`field "line": must be integer, got string`,
		},
		"missing title": {
			`{"file":"app/main.go","line":2,"severity":"high","category":"bug"}`,
			`field "title": is required`,
		},
		"unknown severity": {
			`{"file":"app/main.go","line":2,"severity":"blocker","category":"bug","title":"t"}`,
			`field "severity": must be one of critical, high, medium, low`,
		},
		"unknown category": {
			`{"file":"app/main.go","line":2,"severity":"high","category":"style","title":"t"}`,
			`field "category": must be one of bug, security, performance, quality, test, docs`,
		},
		"confidence out of range": {
			`{"file":"app/main.go","line":2,"severity":"high","category":"bug","title":"t","confidence":1.4}`,
			`field "confidence": must be <= 1`,
		},
		"wrong file type": {
			`{"file":42,"line":2,"severity":"high","category":"bug","title":"t"}`,
			`field "file": must be string, got number`,
		},
		"not an object": {
			`["not a finding"]`,
			`finding 2 is not a JSON object`,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			raw := `{"findings":[` + valid + `,` + tc.raw + `]}`
			kept, dropped, err := ParseFindings([]byte(raw))
			if err != nil {
				t.Fatalf("ParseFindings: %v", err)
			}
			if len(kept) != 1 {
				t.Fatalf("kept = %d, want the valid finding to survive", len(kept))
			}
			if len(dropped) != 1 {
				t.Fatalf("dropped = %+v, want exactly one invalid finding", dropped)
			}
			if !strings.Contains(dropped[0].Reason, tc.want) {
				t.Fatalf("reason = %q, want it to contain %q", dropped[0].Reason, tc.want)
			}
		})
	}
}

// TestParseFindingsSchemaIsEmbedded proves the embedded document is a valid
// schema and that the required-field contract is what callers rely on.
func TestParseFindingsSchemaIsEmbedded(t *testing.T) {
	schema, err := loadFindingSchema()
	if err != nil {
		t.Fatalf("embedded schema: %v", err)
	}
	if schema["type"] != "object" {
		t.Fatalf("schema type = %v, want object", schema["type"])
	}
	required, ok := schema["required"].([]any)
	if !ok || len(required) == 0 {
		t.Fatalf("schema required = %v", schema["required"])
	}
}

func TestValidateDropsUnanchoredFindings(t *testing.T) {
	found := []Finding{
		{File: "app/main.go", Line: 2, Severity: High, Category: "security", Title: "real", Fix: "fix", Confidence: 0.9},
		{File: "app/main.go", Line: 999, Severity: Critical, Category: "bug", Title: "fabricated", Fix: "fix"},
		{File: "other/file.go", Line: 2, Severity: Critical, Category: "bug", Title: "wrong file", Fix: "fix"},
	}
	kept, dropped := Validate(found, files(t), 10)
	if len(kept) != 1 || kept[0].Title != "real" {
		t.Fatalf("kept = %+v", kept)
	}
	if len(dropped) != 2 {
		t.Fatalf("dropped = %+v", dropped)
	}
}

func TestValidateAnchorsContextLineToAddedLine(t *testing.T) {
	found := []Finding{{File: "app/main.go", Line: 4, Severity: Medium, Category: "bug", Title: "context line", Fix: "f"}}
	kept, _ := Validate(found, files(t), 10)
	if len(kept) != 1 {
		t.Fatalf("kept = %d", len(kept))
	}
	if kept[0].Line != 3 {
		t.Fatalf("line = %d, want anchored to 3", kept[0].Line)
	}
}

// TestValidateDeletionOnlyHunkNeverAnchorsToOldLine verifies that a finding on
// a removed line is re-anchored to a new-file line, so a RIGHT-side inline
// comment is always valid.
func TestValidateDeletionOnlyHunkNeverAnchorsToOldLine(t *testing.T) {
	// Deleting the last line of a three-line file: the removed line is old line
	// 3, but the new file only has lines 1 and 2.
	p, err := diff.ParseFilePatch("gone.go", "modified", "@@ -1,3 +1,2 @@\n package gone\n \n-func gone() {}\n")
	if err != nil {
		t.Fatal(err)
	}
	found := []Finding{{File: "gone.go", Line: 3, Severity: High, Category: "bug", Title: "removed helper", Fix: "f"}}
	kept, dropped := Validate(found, []*diff.File{p}, 10)
	if len(kept) != 1 {
		t.Fatalf("kept = %d, dropped = %+v", len(kept), dropped)
	}
	if kept[0].Line != 2 {
		t.Fatalf("line = %d, want 2: the nearest new-file context line", kept[0].Line)
	}
	if kept[0].Line > 2 {
		t.Fatalf("line = %d is past the end of the new file", kept[0].Line)
	}
}

// TestValidateDeletionOnlyHunkWithoutContextIsSummaryOnly verifies that a hunk
// with no surviving line drops the finding instead of inventing an anchor.
func TestValidateDeletionOnlyHunkWithoutContextIsSummaryOnly(t *testing.T) {
	p, err := diff.ParseFilePatch("gone.go", "modified", "@@ -10,2 +9,0 @@\n-alpha\n-beta\n")
	if err != nil {
		t.Fatal(err)
	}
	found := []Finding{{File: "gone.go", Line: 10, Severity: High, Category: "bug", Title: "removed", Fix: "f"}}
	kept, dropped := Validate(found, []*diff.File{p}, 10)
	if len(kept) != 0 {
		t.Fatalf("kept = %+v, want none", kept)
	}
	if len(dropped) != 1 || !strings.Contains(dropped[0].Reason, "no new-file line") {
		t.Fatalf("dropped = %+v", dropped)
	}
}

func TestValidateDeduplicates(t *testing.T) {
	found := []Finding{
		{File: "app/main.go", Line: 2, Severity: High, Category: "bug", Title: "same", Fix: "f"},
		{File: "app/main.go", Line: 2, Severity: High, Category: "bug", Title: "SAME", Fix: "f"},
	}
	kept, _ := Validate(found, files(t), 10)
	if len(kept) != 1 {
		t.Fatalf("kept = %d, want 1", len(kept))
	}
}

func TestValidateDropsLowConfidence(t *testing.T) {
	found := []Finding{
		{File: "app/main.go", Line: 2, Severity: High, Category: "bug", Title: "guess", Fix: "f", Confidence: 0.3},
		{File: "app/main.go", Line: 3, Severity: High, Category: "bug", Title: "sure", Fix: "f", Confidence: 0.9},
	}
	kept, dropped := Validate(found, files(t), 10)
	if len(kept) != 1 || kept[0].Title != "sure" {
		t.Fatalf("kept = %+v", kept)
	}
	if len(dropped) != 1 || dropped[0].Reason != "confidence below 0.6" {
		t.Fatalf("dropped = %+v", dropped)
	}
}

func TestValidateUnknownSeverityDefaultsLow(t *testing.T) {
	found := []Finding{{File: "app/main.go", Line: 2, Severity: "blocker", Category: "bug", Title: "weird severity", Fix: "f"}}
	kept, _ := Validate(found, files(t), 10)
	if len(kept) != 1 || kept[0].Severity != Low {
		t.Fatalf("kept = %+v, want severity low", kept)
	}
	if v := Decide(kept, "high"); v.Decision != "suggestions" {
		t.Fatalf("unknown severity must not become blocking: %+v", v)
	}
}

func TestDecideRespectsBlockOn(t *testing.T) {
	critical := []Finding{{Severity: Critical}, {Severity: Low}}

	if v := Decide(critical, "high"); v.Decision != "changes" || v.Blocking != 1 {
		t.Fatalf("high policy: %+v", v)
	}
	if v := Decide(critical, "none"); v.Decision != "suggestions" {
		t.Fatalf("none policy: %+v", v)
	}
	if v := Decide(nil, "high"); v.Decision != "approve" {
		t.Fatalf("clean: %+v", v)
	}
	low := []Finding{{Severity: Low}}
	if v := Decide(low, "high"); v.Decision != "suggestions" {
		t.Fatalf("low only: %+v", v)
	}
}

func TestReviewEventGating(t *testing.T) {
	if got := ReviewEvent("approve", false); got != "COMMENT" {
		t.Errorf("auto-approve off = %s", got)
	}
	if got := ReviewEvent("approve", true); got != "APPROVE" {
		t.Errorf("approve = %s", got)
	}
	if got := ReviewEvent("changes", true); got != "REQUEST_CHANGES" {
		t.Errorf("changes = %s", got)
	}
	if got := ReviewEvent("suggestions", true); got != "APPROVE" {
		t.Errorf("suggestions = %s, want APPROVE (non-blocking notes must not stall an agent waiting for approval)", got)
	}
}

func TestSummaryIncludesVerdictAndFindings(t *testing.T) {
	in := SummaryInput{
		Meta:     Meta{Number: 3, Repo: "o/r", Title: "t", Base: "main", Head: "feat"},
		Findings: []Finding{{File: "app/main.go", Line: 2, Severity: High, Category: "security", Title: "Injection", Fix: "parameterise"}},
		Verdict:  Decide([]Finding{{Severity: High}}, "high"),
		Handle:   "owlbot",
		Model:    "cohere/north-mini-code:free",
	}
	out := Summary(in)
	for _, want := range []string{"o/r/pull/3", "Changes requested", "app/main.go:2", "cohere/north-mini-code:free"} {
		if !contains(out, want) {
			t.Errorf("summary missing %q:\n%s", want, out)
		}
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
