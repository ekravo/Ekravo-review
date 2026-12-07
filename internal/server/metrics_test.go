package server

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestMetricsExposeDurationFindingsAndQueueDepth covers R-36: the endpoint is
// no longer counters-only. It exports a labelled findings counter, a review
// duration histogram, and the live queue depth gauge.
func TestMetricsExposeDurationFindingsAndQueueDepth(t *testing.T) {
	s, _ := dashboardServer(t, "tok")
	s.handlers.QueueDepth = func() int { return 3 }
	s.metrics.ObserveReviewDuration(2 * time.Second)
	s.metrics.ObserveFinding("high", "bug")
	s.metrics.ObserveFinding("high", "bug")
	s.metrics.ObserveFinding("low", "docs")

	rec := get(s.Handler(), "/metrics", "tok")
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"# TYPE ekravo_review_review_duration_seconds histogram",
		`ekravo_review_review_duration_seconds_bucket{le="1"} 0`,
		`ekravo_review_review_duration_seconds_bucket{le="5"} 1`,
		`ekravo_review_review_duration_seconds_bucket{le="+Inf"} 1`,
		"ekravo_review_review_duration_seconds_sum 2",
		"ekravo_review_review_duration_seconds_count 1",
		"# TYPE ekravo_review_findings_total counter",
		`ekravo_review_findings_total{severity="high",category="bug"} 2`,
		`ekravo_review_findings_total{severity="low",category="docs"} 1`,
		"# TYPE ekravo_review_queue_depth gauge",
		"ekravo_review_queue_depth 3",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q:\n%s", want, body)
		}
	}
}

// TestMetricsLabelsAreEscaped keeps a model-supplied category from breaking the
// exposition format or injecting a second series.
func TestMetricsLabelsAreEscaped(t *testing.T) {
	m := &Metrics{}
	m.ObserveFinding(`hi"gh`, "bad\nlabel\\")
	s, _ := dashboardServer(t, "tok")
	s.metrics = m
	body := get(s.Handler(), "/metrics", "tok").Body.String()
	if !strings.Contains(body, `severity="hi\"gh"`) {
		t.Errorf("quote not escaped:\n%s", body)
	}
	if !strings.Contains(body, `category="bad\nlabel\\"`) {
		t.Errorf("newline/backslash not escaped:\n%s", body)
	}
}

func TestMetricsNilReceiverIsSafe(t *testing.T) {
	var m *Metrics
	m.ObserveReviewDuration(time.Second)
	m.ObserveFinding("high", "bug")
}
