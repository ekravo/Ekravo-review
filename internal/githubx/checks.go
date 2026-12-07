package githubx

// Check runs (audit R-23/R-42). A review is more than a comment: GitHub shows a
// review as a check run only if the App publishes one, so the verdict has to be
// visible on the commit itself, not just in the conversation tab.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// Check-run conclusions this client publishes.
const (
	CheckConclusionSuccess = "success"
	CheckConclusionFailure = "failure"
	CheckConclusionNeutral = "neutral"
)

// Check-run annotation levels. GitHub accepts exactly these three.
const (
	AnnotationNotice  = "notice"
	AnnotationWarning = "warning"
	AnnotationFailure = "failure"
)

// CheckRunAnnotation is one file/line annotation attached to a check run.
type CheckRunAnnotation struct {
	Path            string `json:"path"`
	StartLine       int    `json:"start_line"`
	EndLine         int    `json:"end_line,omitempty"`
	AnnotationLevel string `json:"annotation_level"`
	Message         string `json:"message"`
	Title           string `json:"title,omitempty"`
}

// CheckRunOutput is a check run's rendered output. Annotations are capped by
// GitHub at 50 per request, so callers must cap them too.
type CheckRunOutput struct {
	Title       string               `json:"title"`
	Summary     string               `json:"summary"`
	Annotations []CheckRunAnnotation `json:"annotations,omitempty"`
}

// CheckRunRequest is the payload that creates or updates a check run. Create
// requires name and head_sha; update must omit them, which is why they are
// omitempty rather than always present.
type CheckRunRequest struct {
	Name       string          `json:"name,omitempty"`
	HeadSHA    string          `json:"head_sha,omitempty"`
	Status     string          `json:"status"`
	Conclusion string          `json:"conclusion,omitempty"`
	Output     *CheckRunOutput `json:"output,omitempty"`
}

// CheckRun is one check run GitHub reports for a commit.
type CheckRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// PublishCheckRun creates the check run named req.Name for req.HeadSHA, or
// updates the run already published for that commit and name. The checks API has
// no upsert, so the existing run is looked up first; a lookup that fails (or
// finds nothing) falls through to a create. A missing `checks: write` permission
// surfaces as an *Error from the create, which the caller logs rather than
// failing the review over.
func (c *Client) PublishCheckRun(ctx context.Context, repo string, req CheckRunRequest) (int64, error) {
	if repo == "" || req.Name == "" || req.HeadSHA == "" {
		return 0, fmt.Errorf("github: PublishCheckRun: repo, name, and head_sha are required")
	}
	if id, err := c.checkRunFor(ctx, repo, req.HeadSHA, req.Name); err == nil && id > 0 {
		update := req
		// A PATCH must not carry the create-only identity fields.
		update.Name = ""
		update.HeadSHA = ""
		if err := c.UpdateCheckRun(ctx, repo, id, update); err != nil {
			return 0, err
		}
		return id, nil
	}
	return c.CreateCheckRun(ctx, repo, req)
}

// CreateCheckRun publishes a new check run and returns its id.
func (c *Client) CreateCheckRun(ctx context.Context, repo string, req CheckRunRequest) (int64, error) {
	if req.Status == "" {
		req.Status = "completed"
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := c.request(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/check-runs", repo), req, &out); err != nil {
		return 0, err
	}
	return out.ID, nil
}

// UpdateCheckRun rewrites an existing check run's status, conclusion, and
// output.
func (c *Client) UpdateCheckRun(ctx context.Context, repo string, id int64, req CheckRunRequest) error {
	if req.Status == "" {
		req.Status = "completed"
	}
	return c.request(ctx, http.MethodPatch,
		fmt.Sprintf("/repos/%s/check-runs/%d", repo, id), req, nil)
}

// checkRunFor returns the id of the check run GitHub reports for sha under
// name, or 0 when there is none.
func (c *Client) checkRunFor(ctx context.Context, repo, sha, name string) (int64, error) {
	var out struct {
		CheckRuns []CheckRun `json:"check_runs"`
	}
	path := fmt.Sprintf("/repos/%s/commits/%s/check-runs?per_page=100", repo, url.PathEscape(sha))
	if err := c.request(ctx, http.MethodGet, path, nil, &out); err != nil {
		return 0, err
	}
	for _, run := range out.CheckRuns {
		if run.Name == name {
			return run.ID, nil
		}
	}
	return 0, nil
}
