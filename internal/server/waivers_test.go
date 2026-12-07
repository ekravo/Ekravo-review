package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

const testToken = "super-secret-token"

// waiverServer returns a dashboard server whose review 1 has one open finding.
func waiverServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	s, st := dashboardServer(t, testToken)
	ctx := context.Background()
	rv, found, err := st.LatestReview(ctx, "o/r", 3)
	if err != nil || !found {
		t.Fatalf("latest review = %v, %v", found, err)
	}
	if _, err := st.SaveReviewFindings(ctx, rv.ID, "o/r", 3, rv.HeadSHA, []store.FindingUpdate{{
		Fingerprint: "fp-a", File: "app/main.go", Line: 12, Severity: "high",
		Category: "bug", Title: "Nil dereference", Body: "Callers pass nil.",
	}}); err != nil {
		t.Fatalf("SaveReviewFindings: %v", err)
	}
	return s, st
}

func apiRequest(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// TestReviewFindingsEndpointFiltersByStatus covers the review-scoped lifecycle
// listing and its status filter.
func TestReviewFindingsEndpointFiltersByStatus(t *testing.T) {
	s, _ := waiverServer(t)

	rec := apiRequest(t, s, http.MethodGet, "/api/reviews/1/findings", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "fp-a") {
		t.Fatalf("findings status = %d body=%s", rec.Code, rec.Body.String())
	}

	rec = apiRequest(t, s, http.MethodGet, "/api/reviews/1/findings?status=open", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("open filter status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Findings []store.FindingState `json:"findings"`
		Counts   map[string]int       `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode findings: %v", err)
	}
	if len(body.Findings) != 1 || body.Findings[0].Status != store.FindingOpen {
		t.Fatalf("open findings = %+v", body.Findings)
	}
	if body.Counts["open"] != 1 {
		t.Fatalf("counts = %+v, want one open", body.Counts)
	}

	rec = apiRequest(t, s, http.MethodGet, "/api/reviews/1/findings?status=resolved", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"findings":[]`) {
		t.Fatalf("resolved filter status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := apiRequest(t, s, http.MethodGet, "/api/reviews/1/findings?status=bogus", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown status = %d, want 400", rec.Code)
	}
	if rec := apiRequest(t, s, http.MethodGet, "/api/reviews/999/findings", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown review = %d, want 404", rec.Code)
	}
}

// TestReviewEventsEndpoint covers the review-scoped audit trail.
func TestReviewEventsEndpoint(t *testing.T) {
	s, _ := waiverServer(t)

	rec := apiRequest(t, s, http.MethodGet, "/api/reviews/1/events", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("events status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Events []store.ReviewEvent `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode events: %v", err)
	}
	if len(body.Events) != 1 || body.Events[0].Type != store.EventReviewFindingCreated {
		t.Fatalf("events = %+v, want one finding_created", body.Events)
	}
	if rec := apiRequest(t, s, http.MethodGet, "/api/reviews/999/events", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown review events = %d, want 404", rec.Code)
	}
}

// TestWaiverEndpointsCreateAndDelete proves POST marks the finding waived and
// DELETE reopens it, so the blocking verdict follows the stored decision.
func TestWaiverEndpointsCreateAndDelete(t *testing.T) {
	s, st := waiverServer(t)
	ctx := context.Background()

	rec := apiRequest(t, s, http.MethodPost, "/api/waivers",
		`{"fingerprint":"fp-a","reason":"accepted risk","created_by":"maint"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create waiver status = %d body=%s", rec.Code, rec.Body.String())
	}
	states, err := st.FindingStates(ctx, "o/r", 3)
	if err != nil {
		t.Fatalf("FindingStates: %v", err)
	}
	if len(states) != 1 || states[0].Status != store.FindingWaived {
		t.Fatalf("states after waiver = %+v, want waived", states)
	}
	waived, err := st.WaivedFingerprints(ctx, "o/r", 3)
	if err != nil {
		t.Fatalf("WaivedFingerprints: %v", err)
	}
	if waived["fp-a"] != "maint" {
		t.Fatalf("waived = %+v, want fp-a by maint", waived)
	}

	rec = apiRequest(t, s, http.MethodDelete, "/api/waivers/fp-a", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete waiver status = %d body=%s", rec.Code, rec.Body.String())
	}
	states, err = st.FindingStates(ctx, "o/r", 3)
	if err != nil {
		t.Fatalf("FindingStates after delete: %v", err)
	}
	if len(states) != 1 || states[0].Status != store.FindingOpen {
		t.Fatalf("states after delete = %+v, want open", states)
	}
	if rec := apiRequest(t, s, http.MethodDelete, "/api/waivers/fp-a", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("second delete = %d, want 404", rec.Code)
	}
	if rec := apiRequest(t, s, http.MethodPost, "/api/waivers", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty fingerprint = %d, want 400", rec.Code)
	}
}

// TestReviewDetailIncludesFindingCounts proves the review detail exposes the
// per-status totals alongside the legacy findings blob.
func TestReviewDetailIncludesFindingCounts(t *testing.T) {
	s, _ := waiverServer(t)

	rec := apiRequest(t, s, http.MethodGet, "/api/reviews/1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("review detail status = %d", rec.Code)
	}
	var body struct {
		FindingCounts map[string]int `json:"finding_counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if body.FindingCounts["open"] != 1 {
		t.Fatalf("finding_counts = %+v, want one open", body.FindingCounts)
	}
}
