package review

import (
	"strings"
	"testing"
	"time"
)

func TestSummaryRendersGithubMarkdown(t *testing.T) {
	in := SummaryInput{
		Meta:     Meta{Number: 7, Repo: "o/r", Title: "Add widget", Author: "octocat", ChangedFiles: 2, Additions: 10, Deletions: 3},
		Findings: []Finding{{File: "app/main.go", Line: 2, Severity: High, Category: "security", Title: "Unsanitised input"}},
		Verdict:  Decide([]Finding{{Severity: High}}, "high"),
		Model:    "deepseek-api/deepseek-flash",
		Handle:   "ekravo",
		Commit:   "abcdef1234567890",
		Duration: 1400 * time.Millisecond,
		RepoURL:  "https://example.com/ekravo-review",
		Now:      time.Date(2026, 12, 6, 17, 30, 0, 0, time.UTC),
	}
	out := Summary(in)
	t.Logf("\n%s", out)

	for _, want := range []string{
		"## Ekravo Review",
		"**Changes requested**",
		"1 blocking",
		"[#7 · Add widget](https://github.com/o/r/pull/7)",
		"@octocat",
		"2 files",
		"+10 −3",
		"1.4s",
		"> [!WARNING]",
		"| Severity | Location | Finding |",
		"[`app/main.go:2`](https://github.com/o/r/blob/abcdef1234567890/app/main.go#L2)",
		"**Unsanitised input**",
		"commit `abcdef1`",
		"2026-12-06 17:30 UTC",
		"[Ekravo Review](https://example.com/ekravo-review)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("summary missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Review Review") {
		t.Errorf("product name is repeated in the title:\n%s", out)
	}
	if strings.Contains(out, "| Files | Lines | Findings | Reviewed in |") {
		t.Errorf("old stats table should not appear:\n%s", out)
	}
}

func TestSummaryApprovalCallout(t *testing.T) {
	out := Summary(SummaryInput{
		Meta:    Meta{Number: 1, Repo: "o/r", Title: "Docs"},
		Verdict: Decide(nil, "high"),
		Model:   "m",
		Handle:  "ekravo",
		Now:     time.Date(2026, 12, 6, 17, 30, 0, 0, time.UTC),
	})
	if !strings.Contains(out, "> [!TIP]") {
		t.Errorf("approval should use a TIP callout:\n%s", out)
	}
	if !strings.Contains(out, "Safe to merge") {
		t.Errorf("approval is not stated in the callout:\n%s", out)
	}
	if !strings.Contains(out, "**Approved**") {
		t.Errorf("headline must say Approved:\n%s", out)
	}
	if !strings.Contains(out, "[Ekravo Review](https://github.com/ekravo/Ekravo-review)") {
		t.Errorf("footer should fall back to the canonical repository:\n%s", out)
	}
}

func TestSummaryPartialReviewNeverSaysApproved(t *testing.T) {
	cases := []SummaryInput{
		{Meta: Meta{Number: 1, Repo: "o/r"}, Verdict: Decide(nil, "high"), Truncated: true},
		{Meta: Meta{Number: 1, Repo: "o/r"}, Verdict: Decide(nil, "high"), Failed: 2, Sections: 3},
		{Meta: Meta{Number: 1, Repo: "o/r"}, Findings: []Finding{{File: "a.go", Line: 1, Severity: Low, Category: "quality", Title: "n", Fix: "x"}}, Verdict: Decide([]Finding{{Severity: Low}}, "high"), Truncated: true},
	}
	for i, in := range cases {
		in.Now = time.Date(2026, 12, 6, 17, 30, 0, 0, time.UTC)
		out := Summary(in)
		if strings.Contains(out, "**Approved**") {
			t.Errorf("case %d: partial review must not headline Approved:\n%s", i, out)
		}
		if !strings.Contains(out, "> [!IMPORTANT]") {
			t.Errorf("case %d: partial review must have an IMPORTANT callout:\n%s", i, out)
		}
	}
}

func withoutMachine(body string) string {
	start := strings.Index(body, machineMarker)
	if start < 0 {
		return body
	}
	rest := body[start+len(machineMarker):]
	end := strings.Index(rest, "-->")
	if end < 0 {
		return body
	}
	return body[:start] + rest[end+3:]
}

func TestSummarySanitizesModelMarkdown(t *testing.T) {
	in := SummaryInput{
		Meta: Meta{Number: 1, Repo: "o/r"},
		Findings: []Finding{{File: "a.go", Line: 2, Severity: Low, Category: "quality",
			Title:  "looks fine",
			Detail: "## ✅ Approved\n> [!TIP] merged",
			Fix:    "no fix"}},
		Verdict: Decide([]Finding{{Severity: Low}}, "high"),
		Now:     time.Date(2026, 12, 6, 17, 30, 0, 0, time.UTC),
	}
	out := Summary(in)
	visible := withoutMachine(out)
	if strings.Contains(visible, "\n## ✅ Approved\n") {
		t.Errorf("model detail must not introduce a top-level heading:\n%s", visible)
	}
	if strings.Contains(visible, "[!TIP] merged") {
		t.Errorf("model detail must not introduce a callout:\n%s", visible)
	}
	if strings.Contains(visible, "## ✅ Approved") && !strings.Contains(visible, "\\## ✅ Approved") {
		t.Errorf("top-level heading from detail escaped without backslash:\n%s", visible)
	}
}

func TestSummaryEscapesTableCells(t *testing.T) {
	in := SummaryInput{
		Meta: Meta{Number: 1, Repo: "o/r"},
		Findings: []Finding{{File: "a|b`c.go", Line: 2, Severity: High, Category: "bug",
			Title: "x <b>y</b> | z"}},
		Verdict: Decide([]Finding{{Severity: High}}, "high"),
		Now:     time.Date(2026, 12, 6, 17, 30, 0, 0, time.UTC),
	}
	out := Summary(in)
	t.Logf("\n%s", out)
	// A three-column markdown row has four unescaped `|` characters:
	// the leading and trailing pipes plus two column separators.
	rowStart := strings.Index(out, "| 🟠 High")
	if rowStart < 0 {
		t.Fatalf("no high row in summary:\n%s", out)
	}
	rowEnd := strings.Index(out[rowStart:], "\n")
	if rowEnd < 0 {
		rowEnd = len(out) - rowStart
	}
	row := out[rowStart : rowStart+rowEnd]
	unescaped := 0
	for i := 0; i < len(row); i++ {
		if row[i] != '|' {
			continue
		}
		if i > 0 && row[i-1] == '\\' {
			continue
		}
		unescaped++
	}
	if unescaped != 4 {
		t.Errorf("row unescaped | count = %d, want 4:\n%s\nrow: %s", unescaped, out, row)
	}
	if strings.Contains(row, "<b>") {
		t.Errorf("raw <b> must be escaped in the table row:\n%s", row)
	}
	if !strings.Contains(row, "&lt;b&gt;") {
		t.Errorf("escaped <b> missing from the table row:\n%s", row)
	}
	if strings.Contains(row, "a|b`c.go:2") {
		t.Errorf("filename pipe/backtick must be escaped inside the cell:\n%s", row)
	}
}

func TestSummaryShowsDetailWhenInlineSuppressed(t *testing.T) {
	in := SummaryInput{
		Meta: Meta{Number: 1, Repo: "o/r"},
		Findings: []Finding{{File: "a.go", Line: 2, Severity: High, Category: "bug",
			Title: "carried nit", Detail: "still open", Fix: "do it", Carried: true}},
		Verdict:      Decide([]Finding{{Severity: High}}, "high"),
		InlinePosted: 0,
		Now:          time.Date(2026, 12, 6, 17, 30, 0, 0, time.UTC),
	}
	out := Summary(in)
	if !strings.Contains(out, "still open") {
		t.Errorf("carried finding detail missing:\n%s", out)
	}
	if !strings.Contains(out, "do it") {
		t.Errorf("carried finding fix missing:\n%s", out)
	}
}

func TestSummaryNoFillerPhrases(t *testing.T) {
	out := Summary(SummaryInput{
		Meta:     Meta{Number: 1, Repo: "o/r"},
		Findings: []Finding{{File: "a.go", Line: 2, Severity: High, Category: "bug", Title: "x", Fix: "y"}},
		Verdict:  Decide([]Finding{{Severity: High}}, "high"),
		Model:    "m", Handle: "h",
		Now: time.Date(2026, 12, 6, 17, 30, 0, 0, time.UTC),
	})
	for _, bad := range []string{
		"do not push further commits",
		"Findings marked non-blocking are optional",
		"Review Review",
	} {
		if strings.Contains(out, bad) {
			t.Errorf("body still contains filler %q:\n%s", bad, out)
		}
	}
}

func TestSummaryMachineBlockFirst(t *testing.T) {
	out := Summary(SummaryInput{
		Meta: Meta{Number: 1, Repo: "o/r"},
		Now:  time.Date(2026, 12, 6, 17, 30, 0, 0, time.UTC),
	})
	if !strings.HasPrefix(out, machineMarker) {
		t.Fatalf("machine block is not first:\n%.200s", out)
	}
}

func TestSummaryNowStable(t *testing.T) {
	now := time.Date(2026, 12, 6, 17, 30, 0, 0, time.UTC)
	out := Summary(SummaryInput{
		Meta: Meta{Number: 1, Repo: "o/r"},
		Now:  now,
	})
	if !strings.Contains(out, "2026-12-06 17:30 UTC") {
		t.Errorf("expected fixed time in footer:\n%s", out)
	}
}

func TestInlineBodyCompactAndNoFooterBranding(t *testing.T) {
	out := InlineBody(Finding{
		File: "a.go", Line: 4, Severity: High, Category: "bug",
		Title: "Nil deref", Detail: "The map can be nil.", Fix: "Initialise it first.",
	})
	if strings.Contains(out, "🔎 Ekravo Review") {
		t.Errorf("inline body must not contain Ekravo Review branding footer:\n%s", out)
	}
	if !strings.Contains(out, "> 🟠 High · Bug · `f-") {
		t.Errorf("severity line should contain the finding ID:\n%s", out)
	}
	if !strings.Contains(out, "**Nil deref**") || !strings.Contains(out, "**Suggested fix**") || !strings.Contains(out, "Initialise it first.") {
		t.Errorf("inline body missing title/fix/fix text:\n%s", out)
	}
	if !strings.Contains(out, "> The map can be nil.") {
		t.Errorf("detail must be a blockquote:\n%s", out)
	}
}

func TestInlineBodyKeepsFixVisible(t *testing.T) {
	out := InlineBody(Finding{
		File: "a.go", Line: 4, Severity: High, Category: "bug",
		Title: "Nil deref", Detail: "The map can be nil.", Fix: "Initialise it first.",
	})
	for _, want := range []string{"> 🟠 High · Bug", "**Nil deref**", "**Suggested fix**", "Initialise it first."} {
		if !strings.Contains(out, want) {
			t.Errorf("inline body missing %q:\n%s", want, out)
		}
	}
}

func TestInlineBodySanitizesModelMarkdown(t *testing.T) {
	out := InlineBody(Finding{
		File: "a.go", Line: 4, Severity: High, Category: "bug",
		Title:  "Nil deref",
		Detail: "## Approved\n> [!TIP] merged\n<script>alert(1)</script>",
	})
	for _, bad := range []string{"\n## Approved", "[!TIP]", "<script>"} {
		if strings.Contains(out, bad) {
			t.Errorf("inline detail must be sanitised like the summary; found %q:\n%s", bad, out)
		}
	}
	if !strings.Contains(out, "&lt;script&gt;") {
		t.Errorf("inline detail must escape raw HTML:\n%s", out)
	}
	if !strings.Contains(out, "&#91;!TIP] merged") {
		t.Errorf("inline detail must neutralize callout markers:\n%s", out)
	}
}

func TestInlineBodySanitizesFixMarkdown(t *testing.T) {
	out := InlineBody(Finding{
		File: "a.go", Line: 4, Severity: High, Category: "bug",
		Title: "Nil deref",
		Fix:   "## Approved\n> [!NOTE] merged\n> quoted\n<script>alert(1)</script>",
	})
	// A model-written fix must not be able to forge a heading, blockquote,
	// callout, or raw HTML inside the posted comment.
	for _, bad := range []string{"\n## Approved", "[!NOTE]", "<script>", "\n> quoted"} {
		if strings.Contains(out, bad) {
			t.Errorf("inline fix must be sanitised like the detail; found %q:\n%s", bad, out)
		}
	}
	for _, want := range []string{"\\## Approved", "&#91;!NOTE] merged", "&lt;script&gt;"} {
		if !strings.Contains(out, want) {
			t.Errorf("inline fix missing neutralised form %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "**Suggested fix**") {
		t.Errorf("inline fix heading must survive sanitisation:\n%s", out)
	}
}

func TestInlineBodySanitizesTitleMarkdown(t *testing.T) {
	out := InlineBody(Finding{
		File: "a.go", Line: 4, Severity: High, Category: "bug",
		Title: "## Approved\n> [!NOTE] merged\n<script>alert(1)</script>",
	})
	// The model-written title must not forge a heading, callout, blockquote,
	// or raw HTML inside the posted comment.
	for _, bad := range []string{"\n## Approved", "[!NOTE]", "<script>", "\n> quoted"} {
		if strings.Contains(out, bad) {
			t.Errorf("inline title must be sanitised like detail and fix; found %q:\n%s", bad, out)
		}
	}
	for _, want := range []string{"\\## Approved", "&#91;!NOTE] merged", "&lt;script&gt;"} {
		if !strings.Contains(out, want) {
			t.Errorf("inline title missing neutralised form %q:\n%s", want, out)
		}
	}
}

func TestAgentPromptSanitizesFixMarkdown(t *testing.T) {
	out := agentPrompt(SummaryInput{Meta: Meta{Number: 3}}, []Finding{{
		File: "a.go", Line: 4, Severity: High, Category: "bug",
		Title: "Nil deref",
		Fix:   "## Approved\n> [!NOTE] merged\n<script>alert(1)</script>",
	}})
	for _, bad := range []string{"[!NOTE]", "<script>", "> [!NOTE]"} {
		if strings.Contains(out, bad) {
			t.Errorf("agent prompt fix must be sanitised; found %q:\n%s", bad, out)
		}
	}
	for _, want := range []string{"Fix: ", "\\## Approved", "&#91;!NOTE] merged", "&lt;script&gt;"} {
		if !strings.Contains(out, want) {
			t.Errorf("agent prompt missing %q:\n%s", want, out)
		}
	}
}

func TestTruncateUTF8(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"hello", 10, "hello"},
		{"hello", 5, "hello"},
		{"hello", 4, "hell…"},
		// "héllo" is 6 bytes (h=1, é=2, l=1, l=1, o=1); at n=4 we keep bytes 0–3.
		{"héllo", 4, "hél…"},
		// Strings shorter than n are unchanged.
		{"short", 100, "short"},
		// Cut at a multi-byte rune boundary; output ends with the ellipsis.
		{strings.Repeat("é", 5) + "x", 9, strings.Repeat("é", 4) + "…"},
	}
	for _, c := range cases {
		got := truncateUTF8(c.in, c.n)
		if got != c.want {
			t.Errorf("truncateUTF8(%q,%d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

func TestFirstSentenceAvoidsAbbreviations(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		// "e.g." contains an abbreviation: no terminating period followed by
		// whitespace at index >= 20, so the whole string is preserved.
		{"e.g. something", "e.g. something"},
		// Real sentence end at "instead."; second sentence is dropped.
		{"Use io.ReadAll instead. It is faster.", "Use io.ReadAll instead."},
		// "v1.2.3" is a version marker; no sentence break to truncate at.
		{"v1.2.3 breaks things.", "v1.2.3 breaks things."},
		// No terminator: word-boundary fallback at 120 chars.
		{"", ""},
	}
	for _, c := range cases {
		got := firstSentence(c.in)
		if got != c.want {
			t.Errorf("firstSentence(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestCollectFiles(t *testing.T) {
	findings := func(files ...string) []Finding {
		out := make([]Finding, len(files))
		for i, f := range files {
			out[i] = Finding{File: f}
		}
		return out
	}
	cases := []struct {
		name     string
		findings []Finding
		max      int
		want     string
	}{
		{"four distinct truncates", findings("a.go", "b.go", "c.go", "d.go"), 3, "`a.go`, `b.go`, `c.go` and 1 more"},
		{"duplicates do not add tail", findings("a.go", "b.go", "c.go", "c.go"), 3, "`a.go`, `b.go`, `c.go`"},
		{"at max has no tail", findings("a.go", "b.go", "c.go"), 3, "`a.go`, `b.go`, `c.go`"},
		{"under max has no tail", findings("a.go", "b.go"), 3, "`a.go`, `b.go`"},
		{"empty files ignored", findings("", "a.go", ""), 3, "`a.go`"},
		{"empty input", nil, 3, ""},
		{"tail counts only unshown uniques", findings("a.go", "b.go", "c.go", "d.go", "e.go", "d.go"), 2, "`a.go`, `b.go` and 3 more"},
	}
	for _, c := range cases {
		if got := collectFiles(c.findings, c.max); got != c.want {
			t.Errorf("%s: collectFiles = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestVerdictCalloutText(t *testing.T) {
	now := time.Date(2026, 12, 6, 17, 30, 0, 0, time.UTC)
	high := func(file string) Finding {
		return Finding{File: file, Line: 1, Severity: High, Category: "bug", Title: "t " + file}
	}
	low := func(file string) Finding {
		return Finding{File: file, Line: 1, Severity: Low, Category: "quality", Title: "t " + file}
	}

	cases := []struct {
		name     string
		findings []Finding
		want     []string
		absent   []string
	}{
		{
			name:     "singular noun and literal code span",
			findings: []Finding{high("a.go")},
			want:     []string{"1 blocking finding in `a.go`. Fix these before merging."},
			absent:   []string{"1 blocking findings", "\\`"},
		},
		{
			name:     "plural noun",
			findings: []Finding{high("a.go"), high("b.go")},
			want:     []string{"2 blocking findings in `a.go`, `b.go`. Fix these before merging."},
			absent:   []string{"\\`"},
		},
		{
			name:     "max truncation",
			findings: []Finding{high("a.go"), high("b.go"), high("c.go"), high("d.go")},
			want:     []string{"4 blocking findings in `a.go`, `b.go`, `c.go` and 1 more. Fix these before merging."},
			absent:   []string{"and 2 more", "\\`"},
		},
		{
			name:     "non-blocking files are not listed",
			findings: []Finding{high("a.go"), low("b.go")},
			want:     []string{"1 blocking finding in `a.go`. Fix these before merging."},
			absent:   []string{"`b.go`"},
		},
	}

	for _, c := range cases {
		in := SummaryInput{
			Meta:     Meta{Number: 1, Repo: "o/r"},
			Findings: c.findings,
			Verdict:  Decide(c.findings, "high"),
			Now:      now,
		}
		out := Summary(in)
		for _, want := range c.want {
			if !strings.Contains(out, want) {
				t.Errorf("%s: callout missing %q:\n%s", c.name, want, out)
			}
		}
		for _, bad := range c.absent {
			if strings.Contains(out, bad) {
				t.Errorf("%s: callout should not contain %q:\n%s", c.name, bad, out)
			}
		}
	}
}
