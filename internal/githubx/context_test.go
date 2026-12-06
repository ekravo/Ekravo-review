package githubx

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestListTreeReturnsCompleteListing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/git/trees/main" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if r.URL.Query().Get("recursive") != "1" {
			t.Errorf("recursive = %q", r.URL.Query().Get("recursive"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"truncated": false,
			"tree": []map[string]any{
				{"path": "internal", "type": "tree"},
				{"path": "internal/a.go", "type": "blob", "size": 42},
			},
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	entries, err := c.ListTree(context.Background(), "o/r", "main")
	if err != nil {
		t.Fatalf("ListTree: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(entries))
	}
	if !entries[0].Dir || entries[1].Dir || entries[1].Size != 42 {
		t.Fatalf("entries = %+v", entries)
	}
}

// A truncated recursive tree is a partial listing; callers must not treat it as
// complete.
func TestListTreeRejectsTruncatedListing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"truncated": true,
			"tree": []map[string]any{
				{"path": "a.go", "type": "blob", "size": 1},
			},
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	entries, err := c.ListTree(context.Background(), "o/r", "main")
	if !errors.Is(err, ErrTreeTruncated) {
		t.Fatalf("err = %v, want ErrTreeTruncated", err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d partial entries, want 1", len(entries))
	}

	res, err := c.ListTreeResult(context.Background(), "o/r", "main")
	if err != nil {
		t.Fatalf("ListTreeResult: %v", err)
	}
	if !res.Truncated {
		t.Fatal("ListTreeResult did not report truncation")
	}
	if len(res.Entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(res.Entries))
	}
}

// FileAt has the same large-file problem as GetFile and must use the blob
// endpoint.
func TestFileAtFetchesBlobWhenContentNotInlined(t *testing.T) {
	const body = "package big\n"
	var contentsQuery, blobPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/contents/pkg/big.go":
			contentsQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"encoding": "none",
				"content":  "",
				"sha":      "cafebabe",
				"size":     len(body),
			})
		case "/repos/o/r/git/blobs/cafebabe":
			blobPath = r.URL.Path
			_ = json.NewEncoder(w).Encode(map[string]any{
				"encoding": "base64",
				"content":  base64.StdEncoding.EncodeToString([]byte(body)),
				"size":     len(body),
			})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	data, err := c.FileAt(context.Background(), "o/r", "pkg/big.go", "abc123")
	if err != nil {
		t.Fatalf("FileAt: %v", err)
	}
	if string(data) != body {
		t.Fatalf("content = %q, want %q", data, body)
	}
	if contentsQuery != "ref=abc123" {
		t.Fatalf("contents query = %q, want ref=abc123", contentsQuery)
	}
	if blobPath != "/repos/o/r/git/blobs/cafebabe" {
		t.Fatalf("blob path = %q", blobPath)
	}
}

func TestFileAtWithoutSHAIsTypedError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"encoding": "none",
			"content":  "",
			"size":     2048,
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	data, err := c.FileAt(context.Background(), "o/r", "big.go", "abc123")
	if !errors.Is(err, ErrMissingContent) {
		t.Fatalf("err = %v, want ErrMissingContent", err)
	}
	if len(data) != 0 {
		t.Fatalf("data = %q, want no bytes", data)
	}
}
