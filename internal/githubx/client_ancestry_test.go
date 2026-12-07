package githubx

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestIsAncestorUsesCompareStatus covers the force-push guard: only "ahead"
// and "identical" mean the old reviewed head is reachable from the new one.
func TestIsAncestorUsesCompareStatus(t *testing.T) {
	cases := []struct {
		status string
		want   bool
	}{
		{"ahead", true},
		{"identical", true},
		{"behind", false},
		{"diverged", false},
		{"", false},
	}
	for _, tc := range cases {
		t.Run(tc.status, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Path, "/repos/o/r/compare/old...new") {
					t.Errorf("unexpected path %s", r.URL.Path)
				}
				if got := r.URL.Query().Get("per_page"); got != "1" {
					t.Errorf("per_page = %q, want 1", got)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"` + tc.status + `","files":[]}`))
			}))
			defer srv.Close()

			got, err := newTestClient(t, srv).IsAncestor(context.Background(), "o/r", "old", "new")
			if err != nil {
				t.Fatalf("IsAncestor: %v", err)
			}
			if got != tc.want {
				t.Fatalf("status %q: IsAncestor = %v, want %v", tc.status, got, tc.want)
			}
		})
	}
}

func TestIsAncestorMissingCommitIsNotAncestor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	}))
	defer srv.Close()

	got, err := newTestClient(t, srv).IsAncestor(context.Background(), "o/r", "gone", "new")
	if err != nil || got {
		t.Fatalf("IsAncestor for a garbage-collected commit = %v, %v; want false, nil", got, err)
	}
}

func TestIsAncestorSameSHA(t *testing.T) {
	// A forced recheck compares the head with itself; no API call is needed.
	got, err := (&Client{}).IsAncestor(context.Background(), "o/r", "sha", "sha")
	if err != nil || !got {
		t.Fatalf("same SHA = %v, %v; want true, nil", got, err)
	}
}
