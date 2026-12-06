package githubx

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// TreeEntry is one entry in a recursive git tree.
type TreeEntry struct {
	Path string
	Size int
	Dir  bool
}

// RepoSizeKB returns GitHub's repository size estimate in kilobytes.
func (c *Client) RepoSizeKB(ctx context.Context, repo string) (int, error) {
	var out struct {
		Size int `json:"size"`
	}
	if err := c.request(ctx, http.MethodGet, "/repos/"+repo, nil, &out); err != nil {
		return 0, err
	}
	return out.Size, nil
}

// DownloadTarball streams the repository archive for a commit.
func (c *Client) DownloadTarball(ctx context.Context, repo, ref string, w io.Writer) error {
	token, err := c.authTokenForRepo(ctx, repo)
	if err != nil {
		return err
	}
	u := c.baseURL + "/repos/" + repo + "/tarball/" + url.PathEscape(ref)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return &Error{Status: resp.StatusCode, Message: strings.TrimSpace(string(body))}
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

// TreeResult is a recursive tree listing plus GitHub's truncation flag.
// Truncated is true when GitHub refused to return the whole tree because the
// repository exceeds its entry limit; Entries is then an incomplete listing.
type TreeResult struct {
	Entries   []TreeEntry
	Truncated bool
}

// ListTree returns the recursive tree for a commit. When GitHub truncates the
// listing it returns the entries it did get together with ErrTreeTruncated, so
// callers never mistake a partial tree for a complete one. Use ListTreeResult to
// inspect the truncation flag without treating it as an error.
func (c *Client) ListTree(ctx context.Context, repo, ref string) ([]TreeEntry, error) {
	res, err := c.ListTreeResult(ctx, repo, ref)
	if err != nil {
		return nil, err
	}
	if res.Truncated {
		return res.Entries, fmt.Errorf("%w: %s@%s has more entries than GitHub returns", ErrTreeTruncated, repo, ref)
	}
	return res.Entries, nil
}

// ListTreeResult returns the recursive tree for a commit together with GitHub's
// truncation flag. A truncated result is not an error here: the caller decides
// whether to fall back to another fetch strategy.
func (c *Client) ListTreeResult(ctx context.Context, repo, ref string) (TreeResult, error) {
	path := "/repos/" + repo + "/git/trees/" + url.PathEscape(ref) + "?recursive=1"
	var out struct {
		Tree []struct {
			Path string `json:"path"`
			Type string `json:"type"`
			Size int    `json:"size"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := c.request(ctx, http.MethodGet, path, nil, &out); err != nil {
		return TreeResult{}, err
	}
	entries := make([]TreeEntry, 0, len(out.Tree))
	for _, e := range out.Tree {
		entries = append(entries, TreeEntry{
			Path: e.Path, Size: e.Size, Dir: e.Type == "tree",
		})
	}
	return TreeResult{Entries: entries, Truncated: out.Truncated}, nil
}

// escapeContentPath percent-encodes each segment of a repository path so that a
// file name containing '?', '#', or a space cannot change the request URL.
func escapeContentPath(filePath string) string {
	segments := strings.Split(filePath, "/")
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}
	return strings.Join(segments, "/")
}

// FileAt reads a file pinned to a commit. Files GitHub refuses to inline
// (encoding "none") are fetched from the blob endpoint; when no blob sha is
// available it returns a typed error instead of empty bytes.
func (c *Client) FileAt(ctx context.Context, repo, filePath, ref string) ([]byte, error) {
	path := "/repos/" + repo + "/contents/" + escapeContentPath(filePath) + "?ref=" + url.QueryEscape(ref)

	var out contentResponse
	if err := c.request(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return c.decodeContent(ctx, repo, filePath, out)
}

// GitAuthHeader builds the git http.extraheader value for a repository token.
// It never puts the token in a URL or a process argument.
func (c *Client) GitAuthHeader(ctx context.Context, repo string) (string, error) {
	token, err := c.authTokenForRepo(ctx, repo)
	if err != nil {
		return "", err
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return "AUTHORIZATION: basic " + basic, nil
}
