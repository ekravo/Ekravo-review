package server

// SARIF export tests (audit R-23/R-42). The endpoint must emit a document a code
// scanning upload accepts, and must not re-report a finding a maintainer waived
// or a later round resolved.

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/sarif"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
	"github.com/ekravo/Ekravo-review/v2/internal/version"
)

// sarifServer seeds one review with an open, a resolved, and a waived finding.
func sarifServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	s, st := dashboardServer(t, testToken)
	ctx := context.Background()

	rv, found, err := st.LatestReview(ctx, "o/r", 3)
	if err != nil || !found {
		t.Fatalf("latest review = %v, %v", found, err)
	}
	if _, err := st.SaveReviewFindings(ctx, rv.ID, "o/r", 3, rv.HeadSHA, []store.FindingUpdate{
		{Fingerprint: "fp-open", File: "app/main.go", Line: 12, Severity: "high",
			Category: "security", Title: "SQL injection", Body: "Query built by concatenation."},
		{Fingerprint: "fp-gone", File: "app/util.go", Line: 40, Severity: "medium",
			Category: "performance", Title: "Repeated scan"},
		{Fingerprint: "fp-waived", File: "app/render.go", Line: 7, Severity: "low",
			Category: "docs", Title: "Undocumented flag"},
	}); err != nil {
		t.Fatalf("SaveReviewFindings: %v", err)
	}
	if _, err := st.WaiveFinding(ctx, "o/r", 3, "fp-waived", "maint", "accepted", rv.HeadSHA); err != nil {
		t.Fatalf("WaiveFinding: %v", err)
	}

	// A later round that no longer reports fp-gone resolves it.
	if err := st.SaveReview(ctx, &store.Review{
		Repo: "o/r", PR: 3, Title: "Add dashboard, round 2", HeadSHA: "def", Verdict: "changes",
	}); err != nil {
		t.Fatalf("SaveReview: %v", err)
	}
	latest, found, err := st.LatestReview(ctx, "o/r", 3)
	if err != nil || !found || latest.ID == rv.ID {
		t.Fatalf("second review = %+v, %v, %v", latest, found, err)
	}
	if _, err := st.SaveReviewFindings(ctx, latest.ID, "o/r", 3, latest.HeadSHA, []store.FindingUpdate{
		{Fingerprint: "fp-open", File: "app/main.go", Line: 12, Severity: "high",
			Category: "security", Title: "SQL injection"},
	}); err != nil {
		t.Fatalf("SaveReviewFindings round 2: %v", err)
	}
	return s, st
}

// decodeSARIF unmarshals the response body into the typed document.
func decodeSARIF(t *testing.T, body []byte) sarif.Report {
	t.Helper()
	var rep sarif.Report
	if err := json.Unmarshal(body, &rep); err != nil {
		t.Fatalf("decode sarif: %v\nbody=%s", err, body)
	}
	return rep
}

// TestReviewSARIFEndpointExportsOpenFindings pins the document a code scanning
// upload needs: the 2.1.0 identity, a named driver, one rule per category, and a
// physical location per result. Waived and resolved findings are omitted by
// default so an upload cannot reopen a closed alert.
func TestReviewSARIFEndpointExportsOpenFindings(t *testing.T) {
	s, _ := sarifServer(t)

	rec := apiRequest(t, s, http.MethodGet, "/api/reviews/1/sarif", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sarif status = %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != sarifMediaType {
		t.Fatalf("Content-Type = %q, want %q", ct, sarifMediaType)
	}

	rep := decodeSARIF(t, rec.Body.Bytes())
	if rep.Schema != sarif.SchemaURI || rep.Version != "2.1.0" {
		t.Fatalf("schema/version = %q/%q", rep.Schema, rep.Version)
	}
	if len(rep.Runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(rep.Runs))
	}
	run := rep.Runs[0]
	if run.Tool.Driver.Name != "ekravo-review" {
		t.Fatalf("driver.name = %q", run.Tool.Driver.Name)
	}
	if run.Tool.Driver.Version != version.Version {
		t.Fatalf("driver.version = %q, want %q", run.Tool.Driver.Version, version.Version)
	}

	// Only the open finding is exported, and it carries its rule and location.
	if len(run.Results) != 1 {
		t.Fatalf("results = %+v, want only the open finding", run.Results)
	}
	if len(run.Tool.Driver.Rules) != 1 || run.Tool.Driver.Rules[0].ID != "ekravo/security" {
		t.Fatalf("rules = %+v", run.Tool.Driver.Rules)
	}
	result := run.Results[0]
	if result.RuleID != "ekravo/security" || result.Level != "error" {
		t.Fatalf("result = %+v", result)
	}
	if result.Message.Text == "" || result.Locations[0].PhysicalLocation.ArtifactLocation.URI != "app/main.go" {
		t.Fatalf("result location = %+v", result.Locations)
	}
	if region := result.Locations[0].PhysicalLocation.Region; region == nil || region.StartLine != 12 {
		t.Fatalf("result region = %+v, want startLine 12", region)
	}
}

// TestReviewSARIFEndpointStatusFilter covers ?status=all, an explicit status, and
// the rejected values.
func TestReviewSARIFEndpointStatusFilter(t *testing.T) {
	s, _ := sarifServer(t)

	rec := apiRequest(t, s, http.MethodGet, "/api/reviews/1/sarif?status=all", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=all returned %d body=%s", rec.Code, rec.Body.String())
	}
	all := decodeSARIF(t, rec.Body.Bytes())
	if len(all.Runs[0].Results) != 3 {
		t.Fatalf("results = %d, want the whole lifecycle", len(all.Runs[0].Results))
	}
	if len(all.Runs[0].Tool.Driver.Rules) != 3 {
		t.Fatalf("rules = %+v, want one per category", all.Runs[0].Tool.Driver.Rules)
	}

	byURI := map[string]sarif.Result{}
	for _, r := range all.Runs[0].Results {
		byURI[r.Locations[0].PhysicalLocation.ArtifactLocation.URI] = r
	}
	if _, ok := byURI["app/util.go"]; !ok {
		t.Fatalf("resolved finding missing from status=all: %+v", byURI)
	}
	waived, ok := byURI["app/render.go"]
	if !ok {
		t.Fatalf("waived finding missing from status=all: %+v", byURI)
	}
	if len(waived.Suppressions) != 1 || waived.Suppressions[0].Status != "accepted" {
		t.Fatalf("waived result suppressions = %+v", waived.Suppressions)
	}
	if waived.Level != "note" {
		t.Fatalf("low-severity level = %q, want note", waived.Level)
	}

	rec = apiRequest(t, s, http.MethodGet, "/api/reviews/1/sarif?status=waived", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=waived returned %d body=%s", rec.Code, rec.Body.String())
	}
	waivedOnly := decodeSARIF(t, rec.Body.Bytes())
	if len(waivedOnly.Runs[0].Results) != 1 {
		t.Fatalf("waived results = %d, want 1", len(waivedOnly.Runs[0].Results))
	}

	if rec := apiRequest(t, s, http.MethodGet, "/api/reviews/1/sarif?status=bogus", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown status = %d, want 400", rec.Code)
	}
	if rec := apiRequest(t, s, http.MethodGet, "/api/reviews/999/sarif", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown review = %d, want 404", rec.Code)
	}
}

// TestReviewSARIFEndpointFallsBackToStoredBlob keeps a review written before the
// lifecycle tables usable: the export reads the stored findings blob instead of
// emitting an empty log.
func TestReviewSARIFEndpointFallsBackToStoredBlob(t *testing.T) {
	s, st := dashboardServer(t, testToken)
	ctx := context.Background()
	rv := &store.Review{
		Repo: "o/r", PR: 21, Title: "Legacy review", HeadSHA: "old",
		Verdict:      "changes",
		FindingsJSON: `[{"file":"legacy/a.go","line":4,"severity":"critical","category":"bug","confidence":0.9,"title":"Crash"},{"file":"legacy/b.go","line":9,"severity":"low","category":"docs","title":"Typo","waived":true}]`,
	}
	if err := st.SaveReview(ctx, rv); err != nil {
		t.Fatalf("SaveReview: %v", err)
	}

	rec := apiRequest(t, s, http.MethodGet, "/api/reviews/"+strconv.FormatInt(rv.ID, 10)+"/sarif", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy sarif status = %d body=%s", rec.Code, rec.Body.String())
	}
	rep := decodeSARIF(t, rec.Body.Bytes())
	if len(rep.Runs[0].Results) != 1 {
		t.Fatalf("results = %+v, want only the non-waived finding", rep.Runs[0].Results)
	}
	if got := rep.Runs[0].Results[0].Locations[0].PhysicalLocation.ArtifactLocation.URI; got != "legacy/a.go" {
		t.Fatalf("uri = %q", got)
	}
}

// TestReviewSARIFEndpointOmitsFindingsResolvedByALaterRound pins the blob
// fallback boundary: it applies only when a review has no lifecycle rows at all.
// A review whose findings a later round resolved must export nothing by default,
// or every upload reopens a closed code-scanning alert.
func TestReviewSARIFEndpointOmitsFindingsResolvedByALaterRound(t *testing.T) {
	s, st := dashboardServer(t, testToken)
	ctx := context.Background()

	first := &store.Review{
		Repo: "o/r", PR: 31, Title: "Round 1", HeadSHA: "aaa", Verdict: "changes",
		FindingsJSON: `[{"file":"app/gone.go","line":8,"severity":"high","category":"bug","confidence":0.9,"title":"Nil dereference"}]`,
	}
	if err := st.SaveReview(ctx, first); err != nil {
		t.Fatalf("SaveReview: %v", err)
	}
	if _, err := st.SaveReviewFindings(ctx, first.ID, "o/r", 31, "aaa", []store.FindingUpdate{
		{Fingerprint: "fp-gone", File: "app/gone.go", Line: 8, Severity: "high",
			Category: "bug", Title: "Nil dereference"},
	}); err != nil {
		t.Fatalf("SaveReviewFindings: %v", err)
	}

	second := &store.Review{Repo: "o/r", PR: 31, Title: "Round 2", HeadSHA: "bbb", Verdict: "approve"}
	if err := st.SaveReview(ctx, second); err != nil {
		t.Fatalf("SaveReview: %v", err)
	}
	if _, err := st.SaveReviewFindings(ctx, second.ID, "o/r", 31, "bbb", nil); err != nil {
		t.Fatalf("SaveReviewFindings round 2: %v", err)
	}

	url := "/api/reviews/" + strconv.FormatInt(first.ID, 10) + "/sarif"
	rec := apiRequest(t, s, http.MethodGet, url, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("sarif status = %d body=%s", rec.Code, rec.Body.String())
	}
	rep := decodeSARIF(t, rec.Body.Bytes())
	if len(rep.Runs[0].Results) != 0 {
		t.Fatalf("results = %+v, want none: the finding was resolved by a later round",
			rep.Runs[0].Results)
	}

	// The lifecycle row is still there, so an explicit status=all export shows
	// it; only the default (open) view is empty.
	rec = apiRequest(t, s, http.MethodGet, url+"?status=all", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status=all returned %d body=%s", rec.Code, rec.Body.String())
	}
	if got := len(decodeSARIF(t, rec.Body.Bytes()).Runs[0].Results); got != 1 {
		t.Fatalf("status=all results = %d, want the resolved finding", got)
	}
}
