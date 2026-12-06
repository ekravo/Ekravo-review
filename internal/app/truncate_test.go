package app

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ekravo/Ekravo-review/v2/internal/research"
)

// TestClampBodyTruncatesOnRuneBoundary pins the review-body truncation: the
// posted markdown must stay valid UTF-8 and carry a visible marker.
func TestClampBodyTruncatesOnRuneBoundary(t *testing.T) {
	body := strings.Repeat("é", maxBodyChars) // 2 bytes per rune
	got := clampBody(body)
	if !utf8.ValidString(got) {
		t.Fatal("clamped body is not valid UTF-8")
	}
	if !strings.HasSuffix(got, "\n\n… (review body truncated)") {
		t.Fatalf("clamped body must end with the truncation marker, got suffix %q", got[len(got)-40:])
	}
	if len(got) > maxBodyChars+len("\n\n… (review body truncated)") {
		t.Fatalf("clamped body length = %d, want at most %d", len(got), maxBodyChars+len("\n\n… (review body truncated)"))
	}
	if !strings.HasPrefix(got, strings.Repeat("é", maxBodyChars/2)) {
		t.Fatal("clamped body must keep the leading runes intact")
	}
	if short := clampBody("small"); short != "small" {
		t.Fatalf("short body changed: %q", short)
	}
}

// TestTruncateContextIsRuneSafe covers the reference-code window with no
// newline: the cut must never split a multi-byte rune.
func TestTruncateContextIsRuneSafe(t *testing.T) {
	got := truncateContext("éééé", 3)
	if !utf8.ValidString(got) {
		t.Fatalf("truncateContext returned invalid UTF-8: %q", got)
	}
	if got != "é" {
		t.Fatalf("truncateContext = %q, want %q", got, "é")
	}
	if line := truncateContext("abc\ndefgh", 6); line != "abc\n" {
		t.Fatalf("truncateContext line cut = %q, want %q", line, "abc\n")
	}
	if exact := truncateContext("short", 10); exact != "short" {
		t.Fatalf("truncateContext under budget = %q, want %q", exact, "short")
	}
}

// TestConvertEvidenceTruncatesOnRuneBoundary pins that evidence answers and
// source snippets are cut with textutil.Truncate rather than a byte slice, so a
// multi-byte rune straddling the limit never becomes invalid UTF-8.
func TestConvertEvidenceTruncatesOnRuneBoundary(t *testing.T) {
	res := &research.Result{
		Query:   "q",
		Answer:  "  " + strings.Repeat("世", 500) + "  ",
		Sources: []research.Source{{Title: "T", URL: "https://example.com/1", Content: strings.Repeat("é", 400)}},
	}
	ev := convertEvidence(res)
	if len(ev.Sources) != 1 {
		t.Fatalf("sources = %d, want 1", len(ev.Sources))
	}
	snippet := ev.Sources[0].Snippet
	if !utf8.ValidString(ev.Answer) || !utf8.ValidString(snippet) {
		t.Fatalf("convertEvidence split a rune: answer=%q snippet=%q", ev.Answer, snippet)
	}
	if strings.HasPrefix(ev.Answer, " ") || !strings.HasSuffix(ev.Answer, "…") {
		t.Fatalf("answer = %q, want trimmed and truncated", ev.Answer)
	}
	if body := strings.TrimSuffix(ev.Answer, "…"); len(body) > 1200 {
		t.Fatalf("answer body = %d bytes, want at most 1200", len(body))
	}
	if !strings.HasSuffix(snippet, "…") {
		t.Fatalf("snippet = %q, want truncated", snippet)
	}
	if body := strings.TrimSuffix(snippet, "…"); len(body) > 500 {
		t.Fatalf("snippet body = %d bytes, want at most 500", len(body))
	}
}
