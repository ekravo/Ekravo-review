package server

// SARIF export (audit R-23/R-42). The findings a review already produced are the
// input: re-encoding them as SARIF 2.1.0 lets a caller upload the review to
// GitHub code scanning or open it in an IDE without a second review pass.

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/sarif"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
	"github.com/ekravo/Ekravo-review/v2/internal/version"
)

// sarifMediaType is the media type the SARIF specification registers.
const sarifMediaType = "application/sarif+json"

// informationURI is the tool URL recorded in the SARIF driver.
const informationURI = "https://github.com/ekravo/Ekravo-review"

// handleReviewSARIF serves GET /api/reviews/{id}/sarif. By default only open
// findings are exported: a waived or resolved finding is not new work, and an
// upload that kept re-reporting it would reopen a closed alert on every run.
// `?status=all` exports the whole lifecycle, and an explicit open/resolved/waived
// selects one state, mirroring /api/reviews/{id}/findings.
func (s *Server) handleReviewSARIF(w http.ResponseWriter, r *http.Request, reviewID int64) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}

	rv, found, err := s.store.ReviewByID(r.Context(), reviewID)
	if err != nil {
		s.log.Error("dashboard review lookup failed", "review", reviewID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "review failed"})
		return
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}

	status := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status")))
	switch status {
	case "":
		status = "open"
	case "open", "resolved", "waived", "all":
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid status"})
		return
	}

	findings, err := s.sarifFindings(r.Context(), rv, status)
	if err != nil {
		s.log.Error("dashboard sarif export failed", "review", reviewID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "sarif failed"})
		return
	}

	report := sarif.Build(findings, sarif.Options{
		Version:        version.Version,
		InformationURI: informationURI,
		Repo:           rv.Repo,
		PR:             rv.PR,
		HeadSHA:        rv.HeadSHA,
		Now:            rv.CreatedAt,
	})
	body, err := sarif.Marshal(report)
	if err != nil {
		s.log.Error("dashboard sarif encode failed", "review", reviewID, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "sarif failed"})
		return
	}

	w.Header().Set("Content-Type", sarifMediaType)
	w.Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="ekravo-review-%d.sarif"`, reviewID))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write(body); err != nil {
		s.log.Debug("sarif response write failed", "review", reviewID, "err", err)
	}
}

// sarifFindings returns the findings to export for one review. The durable
// lifecycle rows are authoritative; a review written before the lifecycle
// tables existed falls back to the findings blob stored on the review row, so an
// older review still exports something useful.
//
// The fallback triggers only when the review has no lifecycle rows at all. An
// empty result set from a status filter is a real answer, not a missing
// history: a review whose findings a later round resolved or waived must export
// nothing, or every upload would reopen a closed code-scanning alert.
func (s *Server) sarifFindings(ctx context.Context, rv *store.Review, status string) ([]review.Finding, error) {
	rows, err := s.store.FindingsByReview(ctx, rv.ID, "")
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return blobFindings(findingsOf(s, rv), status), nil
	}
	out := make([]review.Finding, 0, len(rows))
	for _, st := range rows {
		if status != "all" && string(st.Status) != status {
			continue
		}
		out = append(out, findingFromState(st))
	}
	return out, nil
}

// findingFromState maps a lifecycle row onto the finding shape the SARIF
// builder consumes.
func findingFromState(st store.FindingState) review.Finding {
	path := st.Path
	if strings.TrimSpace(path) == "" {
		path = st.File
	}
	waived := st.Status == store.FindingWaived
	return review.Finding{
		File:     path,
		Line:     st.Line,
		Severity: review.Severity(st.Severity),
		Category: st.Category,
		Title:    st.Title,
		Detail:   st.Body,
		Waived:   waived,
		WaivedBy: st.WaivedBy,
	}
}

// blobFindings filters the legacy findings blob by the requested status. A blob
// carries no lifecycle state, so only open (the default) and all are meaningful:
// a waived finding is still marked, and nothing in a blob is resolved.
func blobFindings(findings []review.Finding, status string) []review.Finding {
	if status == "resolved" {
		return []review.Finding{}
	}
	out := make([]review.Finding, 0, len(findings))
	for _, f := range findings {
		if status == "waived" && !f.Waived {
			continue
		}
		if status == "open" && f.Waived {
			continue
		}
		out = append(out, f)
	}
	return out
}
