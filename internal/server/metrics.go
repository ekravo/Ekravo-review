package server

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// reviewDurationBuckets is the histogram boundary set in seconds. The bounds
// span a fast single-section review through the ten-minute review deadline.
var reviewDurationBuckets = [...]float64{1, 5, 15, 30, 60, 120, 300, 600}

// reviewDurationBucketCount mirrors len(reviewDurationBuckets) as a constant so
// the Metrics struct can hold a fixed array without initialisation.
const reviewDurationBucketCount = 8

// ObserveReviewDuration records one completed review attempt.
func (m *Metrics) ObserveReviewDuration(d time.Duration) {
	if m == nil {
		return
	}
	seconds := d.Seconds()
	if seconds < 0 {
		seconds = 0
	}
	m.durationMu.Lock()
	defer m.durationMu.Unlock()
	for i, bound := range reviewDurationBuckets {
		if seconds <= bound {
			m.durationBuckets[i]++
		}
	}
	m.durationSum += seconds
	m.durationCount++
}

// ObserveFinding records one finding for the severity/category labels.
func (m *Metrics) ObserveFinding(severity, category string) {
	if m == nil {
		return
	}
	severity = strings.TrimSpace(severity)
	category = strings.TrimSpace(category)
	if severity == "" {
		severity = "unknown"
	}
	if category == "" {
		category = "unknown"
	}
	key := severity + "\x00" + category
	m.findingsMu.Lock()
	defer m.findingsMu.Unlock()
	if m.findings == nil {
		m.findings = map[string]int64{}
	}
	m.findings[key]++
}

// writeDuration emits the review-duration histogram in Prometheus text form.
func (m *Metrics) writeDuration(w io.Writer) {
	m.durationMu.Lock()
	counts := m.durationBuckets
	sum := m.durationSum
	count := m.durationCount
	m.durationMu.Unlock()

	fmt.Fprintln(w, "# HELP ekravo_review_review_duration_seconds Time spent reviewing one pull request.")
	fmt.Fprintln(w, "# TYPE ekravo_review_review_duration_seconds histogram")
	for i, bound := range reviewDurationBuckets {
		fmt.Fprintf(w, "ekravo_review_review_duration_seconds_bucket{le=%q} %d\n",
			formatBucket(bound), counts[i])
	}
	fmt.Fprintf(w, "ekravo_review_review_duration_seconds_bucket{le=\"+Inf\"} %d\n", count)
	fmt.Fprintf(w, "ekravo_review_review_duration_seconds_sum %s\n", strconv.FormatFloat(sum, 'g', -1, 64))
	fmt.Fprintf(w, "ekravo_review_review_duration_seconds_count %d\n", count)
}

// writeFindings emits the labelled findings counter, sorted so the output is
// stable across scrapes.
func (m *Metrics) writeFindings(w io.Writer) {
	m.findingsMu.Lock()
	values := make(map[string]int64, len(m.findings))
	for k, v := range m.findings {
		values[k] = v
	}
	m.findingsMu.Unlock()

	fmt.Fprintln(w, "# HELP ekravo_review_findings_total Findings reported by severity and category.")
	fmt.Fprintln(w, "# TYPE ekravo_review_findings_total counter")
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		severity, category, _ := strings.Cut(k, "\x00")
		// The quotes are literal: escapeLabel already escaped the backslash,
		// newline, and quote characters Prometheus forbids in a label value.
		fmt.Fprintf(w, "ekravo_review_findings_total{severity=\"%s\",category=\"%s\"} %d\n",
			escapeLabel(severity), escapeLabel(category), values[k])
	}
}

// formatBucket prints a bucket boundary the way Prometheus expects: an integer
// when the value is integral, otherwise the shortest exact decimal.
func formatBucket(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// escapeLabel escapes the three characters Prometheus label values cannot carry
// literally. Severity and category come from model output, so this is not
// optional even though the schema constrains them.
func escapeLabel(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}
