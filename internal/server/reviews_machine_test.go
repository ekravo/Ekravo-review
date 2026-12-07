package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

const testMachineJSON = `{"schema":1,"pr":12,"repo":"o/r","head_sha":"sha12","status":"action_required","verdict":"changes","blocking":1,"counts":{"high":1},"coverage":{"complete":true,"truncated":false,"sections_total":1,"sections_failed":0,"incremental":true,"since_sha":"sha11","dropped":2,"dropped_reasons":{"unknown_file":2},"inline_posted":1},"findings":[{"id":"f-abc","file":"a.go","line":3,"severity":"high","category":"bug","blocking":true,"confidence":0.9,"title":"bad","fix":"fix it"}]}`

func seedMachineReview(t *testing.T, st *store.Store) *store.Review {
	t.Helper()
	rv := &store.Review{
		Repo: "o/r", PR: 12, Title: "Machine review", HeadSHA: "sha12",
		Verdict: "changes", Findings: 1,
		FindingsJSON: `[{"file":"a.go","line":3,"severity":"high","category":"bug","title":"bad","fix":"fix it","confidence":0.9}]`,
		MachineJSON:  testMachineJSON,
	}
	if err := st.SaveReview(context.Background(), rv); err != nil {
		t.Fatalf("SaveReview: %v", err)
	}
	return rv
}

// TestReviewsLookupByRepoAndPR covers R-17: a caller can resolve a review by
// its natural key without first knowing the numeric row id.
func TestReviewsLookupByRepoAndPR(t *testing.T) {
	s, st := dashboardServer(t, "tok")
	seedMachineReview(t, st)
	h := s.Handler()

	rec := get(h, "/api/reviews?repo=o/r&pr=12", "tok")
	if rec.Code != http.StatusOK {
		t.Fatalf("lookup status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Review   store.Review            `json:"review"`
		Findings []review.Finding        `json:"findings"`
		Status   string                  `json:"status"`
		Coverage *review.MachineCoverage `json:"coverage"`
		Machine  review.MachineReview    `json:"machine"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode lookup: %v", err)
	}
	if body.Review.PR != 12 || body.Review.HeadSHA != "sha12" || len(body.Findings) != 1 {
		t.Fatalf("lookup body = %+v", body)
	}
	if body.Status != string(review.StatusActionRequired) || body.Coverage == nil || !body.Coverage.Incremental {
		t.Fatalf("lookup status/coverage = %q/%+v", body.Status, body.Coverage)
	}
	if body.Machine.Status != review.StatusActionRequired || body.Machine.PR != 12 {
		t.Fatalf("lookup machine = %+v", body.Machine)
	}

	if rec := get(h, "/api/reviews?repo=o/r&pr=999", "tok"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown PR status = %d, want 404", rec.Code)
	}
	if rec := get(h, "/api/reviews?repo=not-a-repo&pr=12", "tok"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad repo status = %d, want 400", rec.Code)
	}
	if rec := get(h, "/api/reviews?repo=o/r&pr=zero", "tok"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad PR status = %d, want 400", rec.Code)
	}
}

// TestReviewsListIncludesStatusAndCoverage covers R-18.
func TestReviewsListIncludesStatusAndCoverage(t *testing.T) {
	s, st := dashboardServer(t, "tok")
	seedMachineReview(t, st)

	rec := get(s.Handler(), "/api/reviews", "tok")
	if rec.Code != http.StatusOK {
		t.Fatalf("reviews status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Reviews []struct {
			PR       int                     `json:"pr"`
			Severity string                  `json:"severity"`
			Status   string                  `json:"status"`
			Coverage *review.MachineCoverage `json:"coverage"`
		} `json:"reviews"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode reviews: %v", err)
	}
	var found bool
	for _, item := range body.Reviews {
		if item.PR != 12 {
			continue
		}
		found = true
		if item.Status != string(review.StatusActionRequired) {
			t.Errorf("status = %q", item.Status)
		}
		if item.Coverage == nil || !item.Coverage.Incremental || item.Coverage.SinceSHA != "sha11" {
			t.Errorf("coverage = %+v", item.Coverage)
		}
		if item.Severity != "high" {
			t.Errorf("severity = %q", item.Severity)
		}
	}
	if !found {
		t.Fatalf("review 12 missing from %+v", body.Reviews)
	}
}

// TestReviewDetailIncludesMachine covers R-19.
func TestReviewDetailIncludesMachine(t *testing.T) {
	s, st := dashboardServer(t, "tok")
	seedMachineReview(t, st)
	list, _, err := st.ListReviews(context.Background(), store.ReviewFilter{Limit: 10})
	if err != nil || len(list) == 0 {
		t.Fatalf("ListReviews = %+v, %v", list, err)
	}
	var id int64
	for _, rv := range list {
		if rv.PR == 12 {
			id = rv.ID
		}
	}
	if id == 0 {
		t.Fatal("seeded review has no id")
	}

	rec := get(s.Handler(), "/api/reviews/"+strconv.FormatInt(id, 10), "tok")
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Status   string                  `json:"status"`
		Coverage *review.MachineCoverage `json:"coverage"`
		Machine  review.MachineReview    `json:"machine"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if body.Machine.Schema != review.MachineBlockVersion || body.Machine.Status != review.StatusActionRequired {
		t.Fatalf("machine = %+v", body.Machine)
	}
	if body.Status != string(review.StatusActionRequired) || body.Coverage == nil || body.Coverage.Dropped != 2 {
		t.Fatalf("status/coverage = %q/%+v", body.Status, body.Coverage)
	}
	if len(body.Machine.Findings) != 1 || body.Machine.Findings[0].ID != "f-abc" {
		t.Fatalf("machine findings = %+v", body.Machine.Findings)
	}
}
