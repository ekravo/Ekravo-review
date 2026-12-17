// Package textutil holds small string helpers shared by the HTTP clients.
package textutil

// Truncate shortens s to at most max bytes of content and appends an ellipsis
// when it had to cut. The cut is moved back to a rune boundary, so the result
// never contains a partial UTF-8 sequence. A non-positive max yields just the
// ellipsis, mirroring the empty-prefix behaviour of the byte-slicing helpers
// this replaces.
func Truncate(s string, max int) string {
	if max <= 0 {
		return "…"
	}
	if len(s) <= max {
		return s
	}
	// Ranging over a string yields the byte offset of each rune start, so the
	// last offset that is <= max is a safe slice point.
	cut := 0
	for i := range s {
		if i > max {
			break
		}
		cut = i
	}
	return s[:cut] + "…"
}

// TruncateBytes shortens s to at most max bytes without appending anything.
// Like Truncate, the cut is moved back to a rune boundary so the result never
// contains a partial UTF-8 sequence. It is the right helper for a database
// column limit, where an added ellipsis would count against the limit.
func TruncateBytes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := 0
	for i := range s {
		if i > max {
			break
		}
		cut = i
	}
	return s[:cut]
}
