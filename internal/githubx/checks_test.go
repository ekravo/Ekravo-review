package githubx

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
)

// checksStub serves the check-runs endpoints and records what the client sent.
type checksStub struct {
	mu sync.Mutex
	// existing is what the list endpoint reports for the commit.
	existing []CheckRun
	// createStatus and updateStatus force an HTTP status for that call.
	createStatus int
	updateStatus int
	created      []CheckRunRequest
	updated      []CheckRunRequest
	updatePaths  []string
	creates      int
}

func (s *checksStub) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()

		writeJSON := func(code int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(v)
		}

		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/check-runs"):
			writeJSON(http.StatusOK, map[string]any{
				"total_count": len(s.existing), "check_runs": s.existing,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/check-runs":
			if s.createStatus != 0 {
				writeJSON(s.createStatus, map[string]string{"message": "Resource not accessible by integration"})
				return
			}
			var req CheckRunRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(http.StatusBadRequest, map[string]string{"message": "bad request"})
				return
			}
			s.created = append(s.created, req)
			s.creates++
			writeJSON(http.StatusCreated, map[string]any{"id": 42, "name": req.Name})
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, "/repos/o/r/check-runs/"):
			if s.updateStatus != 0 {
				writeJSON(s.updateStatus, map[string]string{"message": "Resource not accessible by integration"})
				return
			}
			var req CheckRunRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(http.StatusBadRequest, map[string]string{"message": "bad request"})
				return
			}
			s.updated = append(s.updated, req)
			s.updatePaths = append(s.updatePaths, r.URL.Path)
			writeJSON(http.StatusOK, map[string]any{"id": 7})
		default:
			writeJSON(http.StatusNotFound, map[string]string{"message": "Not Found"})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newChecksClient(t *testing.T, stub *checksStub) *Client {
	t.Helper()
	c, err := New(config.GitHub{Token: "t", BaseURL: stub.server(t).URL})
	if err != nil {
		t.Fatalf("githubx.New: %v", err)
	}
	return c
}

func completedRequest() CheckRunRequest {
	return CheckRunRequest{
		Name:       "ekravo-review",
		HeadSHA:    "abc",
		Status:     "completed",
		Conclusion: CheckConclusionFailure,
		Output: &CheckRunOutput{
			Title:   "1 blocking finding",
			Summary: "1 blocking at or above high severity.",
			Annotations: []CheckRunAnnotation{{
				Path: "app/main.go", StartLine: 12, EndLine: 12,
				AnnotationLevel: AnnotationFailure, Message: "Nil dereference",
			}},
		},
	}
}

// TestPublishCheckRunCreates covers the first review of a commit: no run exists,
// so the payload carries the identity fields and the full output.
func TestPublishCheckRunCreates(t *testing.T) {
	stub := &checksStub{}
	c := newChecksClient(t, stub)

	id, err := c.PublishCheckRun(context.Background(), "o/r", completedRequest())
	if err != nil {
		t.Fatalf("PublishCheckRun: %v", err)
	}
	if id != 42 {
		t.Fatalf("id = %d, want the created run's id", id)
	}
	if stub.creates != 1 || len(stub.updated) != 0 {
		t.Fatalf("creates = %d, updates = %d; want one create", stub.creates, len(stub.updated))
	}
	got := stub.created[0]
	if got.Name != "ekravo-review" || got.HeadSHA != "abc" || got.Status != "completed" {
		t.Fatalf("create payload = %+v", got)
	}
	if got.Conclusion != CheckConclusionFailure {
		t.Fatalf("conclusion = %q", got.Conclusion)
	}
	if got.Output == nil || len(got.Output.Annotations) != 1 {
		t.Fatalf("output = %+v", got.Output)
	}
	if got.Output.Annotations[0].Path != "app/main.go" || got.Output.Annotations[0].StartLine != 12 {
		t.Fatalf("annotation = %+v", got.Output.Annotations[0])
	}
}

// TestPublishCheckRunUpdatesExisting proves a re-review of the same commit
// rewrites the existing run instead of stacking a duplicate.
func TestPublishCheckRunUpdatesExisting(t *testing.T) {
	stub := &checksStub{existing: []CheckRun{
		{ID: 7, Name: "other-check", HeadSHA: "abc", Status: "completed"},
		{ID: 9, Name: "ekravo-review", HeadSHA: "abc", Status: "completed"},
	}}
	c := newChecksClient(t, stub)

	id, err := c.PublishCheckRun(context.Background(), "o/r", completedRequest())
	if err != nil {
		t.Fatalf("PublishCheckRun: %v", err)
	}
	if id != 9 {
		t.Fatalf("id = %d, want the existing run's id", id)
	}
	if stub.creates != 0 || len(stub.updated) != 1 {
		t.Fatalf("creates = %d, updates = %d; want one update", stub.creates, len(stub.updated))
	}
	if stub.updatePaths[0] != "/repos/o/r/check-runs/9" {
		t.Fatalf("update path = %q", stub.updatePaths[0])
	}
	got := stub.updated[0]
	if got.Name != "" || got.HeadSHA != "" {
		t.Fatalf("update payload carried create-only fields: %+v", got)
	}
	if got.Status != "completed" || got.Conclusion != CheckConclusionFailure {
		t.Fatalf("update payload = %+v", got)
	}
}

// TestPublishCheckRunRejectsMissingIdentity keeps a malformed request from
// reaching GitHub.
func TestPublishCheckRunRejectsMissingIdentity(t *testing.T) {
	stub := &checksStub{}
	c := newChecksClient(t, stub)

	cases := []struct {
		name string
		repo string
		req  CheckRunRequest
	}{
		{"no repo", "", completedRequest()},
		{"no name", "o/r", CheckRunRequest{HeadSHA: "abc"}},
		{"no sha", "o/r", CheckRunRequest{Name: "ekravo-review"}},
	}
	for _, tc := range cases {
		if _, err := c.PublishCheckRun(context.Background(), tc.repo, tc.req); err == nil {
			t.Fatalf("%s: expected an error", tc.name)
		}
	}
	if stub.creates != 0 {
		t.Fatalf("creates = %d, want 0 for rejected requests", stub.creates)
	}
}

// TestPublishCheckRunSurfacesPermissionFailure proves a missing checks:write
// permission reaches the caller as a GitHub error rather than a silent success,
// so the app can log it.
func TestPublishCheckRunSurfacesPermissionFailure(t *testing.T) {
	stub := &checksStub{createStatus: http.StatusForbidden}
	c := newChecksClient(t, stub)

	_, err := c.PublishCheckRun(context.Background(), "o/r", completedRequest())
	if err == nil {
		t.Fatal("expected an error for a 403 from the checks API")
	}
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("err = %v, want a 403 *Error", err)
	}
}
