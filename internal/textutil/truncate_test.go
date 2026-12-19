package textutil

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateKeepsShortStrings(t *testing.T) {
	if got := Truncate("hello", 5); got != "hello" {
		t.Fatalf("Truncate(hello, 5) = %q", got)
	}
	if got := Truncate("", 10); got != "" {
		t.Fatalf("Truncate(\"\", 10) = %q", got)
	}
}

func TestTruncateAddsEllipsisOnCut(t *testing.T) {
	if got := Truncate("hello world", 5); got != "hello…" {
		t.Fatalf("Truncate(hello world, 5) = %q", got)
	}
	if got := Truncate("hello", 0); got != "…" {
		t.Fatalf("Truncate(hello, 0) = %q", got)
	}
	if got := Truncate("hello", -3); got != "…" {
		t.Fatalf("Truncate(hello, -3) = %q", got)
	}
}

// TestTruncateIsRuneSafe pins the property the byte-slicing helpers violated:
// a multi-byte rune straddling the limit must not be split.
func TestTruncateIsRuneSafe(t *testing.T) {
	// "é" is two bytes, "世" is three, "🙂" is four.
	for _, s := range []string{
		strings.Repeat("é", 12),
		strings.Repeat("世", 8),
		strings.Repeat("🙂", 6),
		"aé世🙂bcdefghij",
	} {
		for max := 1; max <= len(s)+2; max++ {
			got := Truncate(s, max)
			if !utf8.ValidString(got) {
				t.Fatalf("Truncate(%q, %d) = %q is not valid UTF-8", s, max, got)
			}
			body := strings.TrimSuffix(got, "…")
			if len(body) > max {
				t.Fatalf("Truncate(%q, %d) kept %d bytes", s, max, len(body))
			}
			if !strings.HasPrefix(s, body) {
				t.Fatalf("Truncate(%q, %d) = %q is not a prefix of the input", s, max, got)
			}
		}
	}
}

func TestTruncateExactRuneBoundary(t *testing.T) {
	// Cutting exactly on a rune boundary keeps everything up to that byte.
	if got := Truncate("aébc", 3); got != "aé…" {
		t.Fatalf("Truncate(aébc, 3) = %q, want aé…", got)
	}
	// Cutting one byte into a rune drops the whole rune rather than half of it.
	if got := Truncate("aébc", 2); got != "a…" {
		t.Fatalf("Truncate(aébc, 2) = %q, want a…", got)
	}
	// A single rune longer than max leaves only the ellipsis.
	if got := Truncate("🙂", 1); got != "…" {
		t.Fatalf("Truncate(🙂, 1) = %q, want …", got)
	}
}

// TestTruncateBytesNeverExceedsTheLimit pins the column-limit contract: the
// result fits in max bytes with no ellipsis added and stays valid UTF-8.
func TestTruncateBytesNeverExceedsTheLimit(t *testing.T) {
	if got := TruncateBytes("hello", 5); got != "hello" {
		t.Fatalf("TruncateBytes(hello, 5) = %q", got)
	}
	if got := TruncateBytes("hello world", 5); got != "hello" {
		t.Fatalf("TruncateBytes(hello world, 5) = %q", got)
	}
	if got := TruncateBytes("hello", 0); got != "" {
		t.Fatalf("TruncateBytes(hello, 0) = %q", got)
	}
	for _, s := range []string{
		strings.Repeat("é", 12),
		strings.Repeat("世", 8),
		strings.Repeat("🙂", 6),
		"aé世🙂bcdefghij",
	} {
		for max := 1; max <= len(s)+2; max++ {
			got := TruncateBytes(s, max)
			if !utf8.ValidString(got) {
				t.Fatalf("TruncateBytes(%q, %d) = %q is not valid UTF-8", s, max, got)
			}
			if len(got) > max {
				t.Fatalf("TruncateBytes(%q, %d) kept %d bytes", s, max, len(got))
			}
			if !strings.HasPrefix(s, got) {
				t.Fatalf("TruncateBytes(%q, %d) = %q is not a prefix of the input", s, max, got)
			}
		}
	}
}
