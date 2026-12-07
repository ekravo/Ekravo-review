package githubx

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// ciStub serves the commit-status and check-runs endpoints for one commit.
type ciStub struct {
	statuses   []map[string]string
	checkRuns  []map[string]string
	statusCode int
	runsCode   int
	statusHits atomic.Int32
	runsHits   atomic.Int32
}

func (s *ciStub) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON := func(code int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(v)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/status"):
			s.statusHits.Add(1)
			if s.statusCode != 0 {
				writeJSON(s.statusCode, map[string]string{"message": "nope"})
				return
			}
			state := "pending"
			switch len(s.statuses) {
			case 0:
				state = "pending"
			default:
				state = s.statuses[0]["state"]
			}
			writeJSON(http.StatusOK, map[string]any{
				"state": state, "total_count": len(s.statuses), "statuses": s.statuses,
			})
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			s.runsHits.Add(1)
			if s.runsCode != 0 {
				writeJSON(s.runsCode, map[string]string{"message": "nope"})
				return
			}
			writeJSON(http.StatusOK, map[string]any{
				"total_count": len(s.checkRuns), "check_runs": s.checkRuns,
			})
		default:
			writeJSON(http.StatusNotFound, map[string]string{"message": "Not Found"})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestGetCommitCICombinesStatusesAndCheckRuns(t *testing.T) {
	cases := []struct {
		name      string
		statuses  []map[string]string
		checkRuns []map[string]string
		want      CIState
	}{
		{
			name:     "green commit status",
			statuses: []map[string]string{{"context": "ci/build", "state": "success"}},
			want:     CIStateSuccess,
		},
		{
			name:     "red commit status",
			statuses: []map[string]string{{"context": "ci/build", "state": "failure"}},
			want:     CIStateFailure,
		},
		{
			name:     "pending commit status",
			statuses: []map[string]string{{"context": "ci/build", "state": "pending"}},
			want:     CIStatePending,
		},
		{
			name:     "error commit status is a failure",
			statuses: []map[string]string{{"context": "ci/build", "state": "error"}},
			want:     CIStateFailure,
		},
		{
			name:      "green check run",
			checkRuns: []map[string]string{{"name": "build", "status": "completed", "conclusion": "success"}},
			want:      CIStateSuccess,
		},
		{
			name:      "neutral and skipped check runs pass",
			checkRuns: []map[string]string{{"name": "lint", "status": "completed", "conclusion": "neutral"}, {"name": "docs", "status": "completed", "conclusion": "skipped"}},
			want:      CIStateSuccess,
		},
		{
			name:      "failing check run",
			checkRuns: []map[string]string{{"name": "build", "status": "completed", "conclusion": "failure"}},
			want:      CIStateFailure,
		},
		{
			name:      "timed out check run",
			checkRuns: []map[string]string{{"name": "build", "status": "completed", "conclusion": "timed_out"}},
			want:      CIStateFailure,
		},
		{
			name:      "unfinished check run is pending",
			checkRuns: []map[string]string{{"name": "build", "status": "in_progress", "conclusion": ""}},
			want:      CIStatePending,
		},
		{
			name:      "failure wins over pending",
			statuses:  []map[string]string{{"context": "ci/build", "state": "pending"}},
			checkRuns: []map[string]string{{"name": "build", "status": "completed", "conclusion": "failure"}},
			want:      CIStateFailure,
		},
		{
			name: "no CI reported",
			want: CIStateNone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &ciStub{statuses: tc.statuses, checkRuns: tc.checkRuns}
			c := newTestClient(t, stub.server(t))

			status, err := c.GetCommitCI(context.Background(), "o/r", "abc123")
			if err != nil {
				t.Fatalf("GetCommitCI: %v", err)
			}
			if status.State != tc.want {
				t.Fatalf("state = %q, want %q", status.State, tc.want)
			}
			if status.Statuses != len(tc.statuses) || status.CheckRuns != len(tc.checkRuns) {
				t.Fatalf("counts = %d/%d, want %d/%d",
					status.Statuses, status.CheckRuns, len(tc.statuses), len(tc.checkRuns))
			}
			if stub.statusHits.Load() != 1 || stub.runsHits.Load() != 1 {
				t.Fatalf("endpoint hits = %d/%d, want 1/1",
					stub.statusHits.Load(), stub.runsHits.Load())
			}
		})
	}
}

func TestGetCommitCITreats404AsNoCI(t *testing.T) {
	stub := &ciStub{statusCode: http.StatusNotFound, runsCode: http.StatusNotFound}
	c := newTestClient(t, stub.server(t))

	status, err := c.GetCommitCI(context.Background(), "o/r", "abc123")
	if err != nil {
		t.Fatalf("GetCommitCI: %v", err)
	}
	if status.State != CIStateNone {
		t.Fatalf("state = %q, want %q for an unknown commit", status.State, CIStateNone)
	}
}

func TestGetCommitCIPropagatesErrors(t *testing.T) {
	stub := &ciStub{statusCode: http.StatusInternalServerError, runsCode: http.StatusInternalServerError}
	c := newTestClient(t, stub.server(t))

	if _, err := c.GetCommitCI(context.Background(), "o/r", "abc123"); err == nil {
		t.Fatal("GetCommitCI returned no error for a failing status endpoint")
	}

	// A failing check-runs endpoint must not be read as green either.
	ok := &ciStub{statuses: []map[string]string{{"context": "ci/build", "state": "success"}},
		runsCode: http.StatusInternalServerError}
	c = newTestClient(t, ok.server(t))
	if _, err := c.GetCommitCI(context.Background(), "o/r", "abc123"); err == nil {
		t.Fatal("GetCommitCI returned no error for a failing check-runs endpoint")
	}
}

func TestGetCommitCIValidatesInput(t *testing.T) {
	stub := &ciStub{}
	c := newTestClient(t, stub.server(t))
	if _, err := c.GetCommitCI(context.Background(), "", "abc"); err == nil {
		t.Fatal("GetCommitCI accepted an empty repository")
	}
	if _, err := c.GetCommitCI(context.Background(), "o/r", ""); err == nil {
		t.Fatal("GetCommitCI accepted an empty sha")
	}
}
