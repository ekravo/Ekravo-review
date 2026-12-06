package store

import "strings"

// severityRank orders the finding severities the reviewer emits. A value that is
// not in the map is not a severity the dashboard knows how to rank.
var severityRank = map[string]int{"critical": 4, "high": 3, "medium": 2, "low": 1}

// HighestSeverity returns the worst finding severity in a stored findings blob.
//
// It walks the raw JSON as tokens instead of unmarshalling every finding: this
// runs once per saved review and once per backfilled row, and the blobs can be
// large. Only a "severity" *key* of a finding object is considered, so a
// finding whose title, body, or fix text contains the literal text
// `"severity":"critical"` cannot promote the review to critical. A key counts
// when its object is the top-level value or a direct element of the top-level
// array, which is the shape the review renderer writes.
//
// Malformed input returns the empty string rather than an error: the dashboard
// must keep rendering a review whose stored findings are unreadable.
func HighestSeverity(raw string) string {
	best, bestRank := "", 0
	n := len(raw)

	// The renderer stores findings as an array of objects, so a finding's own
	// fields sit at depth 2. A bare object (an older or hand-written blob) keeps
	// its fields at depth 1. Anything deeper is a nested value and is ignored.
	first := skipJSONSpace(raw, 0)
	if first >= n {
		return ""
	}
	findingDepth := 1
	switch raw[first] {
	case '[':
		findingDepth = 2
	case '{':
	default:
		return ""
	}

	depth := 0
	for i := 0; i < n; {
		switch raw[i] {
		case '"':
			start := i + 1
			j := start
			for j < n && raw[j] != '"' {
				if raw[j] == '\\' {
					j++
				}
				j++
			}
			key := raw[start:min(j, n)]
			i = min(j+1, n)

			// A string is a key only when the next token is a colon.
			k := skipJSONSpace(raw, i)
			if k >= n || raw[k] != ':' {
				continue
			}
			i = skipJSONSpace(raw, k+1)
			if key != "severity" || depth != findingDepth {
				continue
			}
			if i >= n || raw[i] != '"' {
				continue
			}

			valueStart := i + 1
			m := valueStart
			for m < n && raw[m] != '"' {
				if raw[m] == '\\' {
					m++
				}
				m++
			}
			value := raw[valueStart:min(m, n)]
			i = min(m+1, n)

			severity := value
			if severityRank[severity] == 0 {
				// Only normalise when the stored value is not already canonical.
				severity = strings.ToLower(strings.TrimSpace(value))
			}
			if severityRank[severity] > bestRank {
				best, bestRank = severity, severityRank[severity]
			}
		case '{', '[':
			depth++
			i++
		case '}', ']':
			depth--
			i++
		default:
			i++
		}
	}
	return best
}

func skipJSONSpace(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}
