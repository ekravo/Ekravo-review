package app

// Review check run (audit R-23/R-42). A review that only leaves a comment is
// invisible to branch protection, so every completed review also publishes a
// GitHub check run for the reviewed head SHA. The conclusion is derived from the
// findings the review already computed; the annotations name the blocking ones
// so a developer sees them in the Files changed view.

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/ekravo/Ekravo-review/v2/internal/githubx"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/textutil"
)

const (
	// checkRunName is the check run the bot publishes. It is a stable name so a
	// re-review updates the same run instead of stacking a second one.
	checkRunName = "ekravo-review"
	// maxCheckAnnotations is GitHub's per-request annotation cap.
	maxCheckAnnotations = 50
	// annotationTitleChars and annotationMessageChars bound the annotation text
	// well inside GitHub's limits (255 and 65535 bytes).
	annotationTitleChars   = 200
	annotationMessageChars = 2000
)

// checkRunInput is everything the review pipeline knows when a review finishes.
type checkRunInput struct {
	// HeadSHA is the reviewed commit the check run is attached to.
	HeadSHA string
	// BlockOn is the repository's severity policy. Empty means "high".
	BlockOn string
	// Findings are the validated findings of this round, waived ones included:
	// a waiver is reported in the summary so an accepted risk is visible.
	Findings []review.Finding
	// Skipped marks a review that covered nothing (an empty diff or only
	// ignored files). It is neither a pass nor a failure, so it is neutral.
	Skipped bool
	// Truncated marks a review that did not see the whole diff (the file cap,
	// unparsable patches, or truncated lines).
	Truncated bool
	// Partial marks a review whose result is incomplete for any reason,
	// including a failed section. A partial review is not evidence the pull
	// request is clean.
	Partial bool
}

// buildCheckRun renders the check-run payload for a finished review. It is a
// pure function so the conclusion, the counts, and the annotation cap are
// testable without a GitHub client.
func buildCheckRun(in checkRunInput) githubx.CheckRunRequest {
	blockOn := strings.ToLower(strings.TrimSpace(in.BlockOn))
	if blockOn == "" {
		blockOn = "high"
	}

	counts := map[review.Severity]int{}
	blocking := make([]review.Finding, 0, len(in.Findings))
	waived := 0
	for _, f := range in.Findings {
		if f.Waived {
			waived++
			continue
		}
		counts[f.Severity]++
		if review.Blocking(f, blockOn) {
			blocking = append(blocking, f)
		}
	}

	conclusion := githubx.CheckConclusionSuccess
	title := "No blocking findings"
	switch {
	case in.Skipped:
		conclusion = githubx.CheckConclusionNeutral
		title = "Review skipped"
	case len(blocking) > 0:
		// A blocking finding is a real failure even when the review was also
		// incomplete, so it wins over the neutral below.
		conclusion = githubx.CheckConclusionFailure
		title = fmt.Sprintf("%d blocking finding(s)", len(blocking))
	case in.Truncated || in.Partial:
		// Part of the diff was never reviewed, so a green check would let a
		// branch protection rule merge on a verdict the review never reached.
		// Neutral does not satisfy a required pass check.
		conclusion = githubx.CheckConclusionNeutral
		title = "Incomplete review"
	}

	annotations := make([]githubx.CheckRunAnnotation, 0, min(len(blocking), maxCheckAnnotations))
	for _, f := range blocking {
		if len(annotations) == maxCheckAnnotations {
			break
		}
		path := strings.TrimSpace(strings.ReplaceAll(f.File, `\`, "/"))
		if path == "" || f.Line <= 0 {
			// An annotation needs an artifact and a line; a finding without an
			// anchor still counts as blocking, it just cannot be annotated.
			continue
		}
		annotations = append(annotations, githubx.CheckRunAnnotation{
			Path:            path,
			StartLine:       f.Line,
			EndLine:         f.Line,
			AnnotationLevel: annotationLevel(f.Severity),
			Title:           textutil.Truncate(annotationTitle(f), annotationTitleChars),
			Message:         textutil.Truncate(annotationMessage(f), annotationMessageChars),
		})
	}

	var b strings.Builder
	if in.Skipped {
		b.WriteString("The review covered no reviewable files, so this check is neutral.\n")
	} else {
		fmt.Fprintf(&b, "%d finding(s) reported: %d critical, %d high, %d medium, %d low.\n",
			len(in.Findings), counts[review.Critical], counts[review.High],
			counts[review.Medium], counts[review.Low])
		fmt.Fprintf(&b, "%d blocking at or above %s severity.\n", len(blocking), blockOn)
		if waived > 0 {
			fmt.Fprintf(&b, "%d waived by a maintainer (not blocking).\n", waived)
		}
		if len(blocking) > len(annotations) {
			fmt.Fprintf(&b, "Annotations show %d of %d blocking findings.\n",
				len(annotations), len(blocking))
		}
		if in.Truncated || in.Partial {
			b.WriteString("Part of the diff was not reviewed, so this check is neutral: " +
				"it is not evidence the pull request is clean.\n")
		}
	}

	return githubx.CheckRunRequest{
		Name:       checkRunName,
		HeadSHA:    in.HeadSHA,
		Status:     "completed",
		Conclusion: conclusion,
		Output: &githubx.CheckRunOutput{
			Title:       title,
			Summary:     strings.TrimSpace(b.String()),
			Annotations: annotations,
		},
	}
}

// annotationLevel maps a severity onto GitHub's annotation levels. Anything that
// blocks a merge is a failure; a medium finding is a warning and a low one a
// notice, matching the SARIF level mapping.
func annotationLevel(s review.Severity) string {
	switch s {
	case review.Critical, review.High:
		return githubx.AnnotationFailure
	case review.Medium:
		return githubx.AnnotationWarning
	default:
		return githubx.AnnotationNotice
	}
}

// annotationTitle is the short label of an annotation: the finding title, or a
// category fallback when the model produced none.
func annotationTitle(f review.Finding) string {
	if title := strings.TrimSpace(f.Title); title != "" {
		return title
	}
	if category := strings.TrimSpace(f.Category); category != "" {
		return category + " finding"
	}
	return "Review finding"
}

// annotationMessage is the annotation body: the title, the detail, and the
// suggested fix, which is what a developer needs without opening the PR.
func annotationMessage(f review.Finding) string {
	var b strings.Builder
	b.WriteString(annotationTitle(f))
	if detail := strings.TrimSpace(f.Detail); detail != "" {
		b.WriteString("\n\n")
		b.WriteString(detail)
	}
	if fix := strings.TrimSpace(f.Fix); fix != "" {
		b.WriteString("\n\nFix: ")
		b.WriteString(fix)
	}
	return b.String()
}

// publishCheckRun creates or updates the review check run for in.HeadSHA. A
// missing checks permission, or any other GitHub failure, is logged and
// swallowed: the review itself has already been posted, so failing here would
// turn a successful review into a failed one for a reporting nicety.
func (a *App) publishCheckRun(ctx context.Context, repo string, in checkRunInput) {
	if a.gh == nil || strings.TrimSpace(in.HeadSHA) == "" {
		return
	}
	log := a.log
	if log == nil {
		log = slog.Default()
	}
	req := buildCheckRun(in)
	if _, err := a.gh.PublishCheckRun(ctx, repo, req); err != nil {
		log.Warn("could not publish check run; the review itself is unaffected",
			"repo", repo, "sha", in.HeadSHA, "err", err)
		return
	}
	log.Info("check run published", "repo", repo, "sha", in.HeadSHA,
		"conclusion", req.Conclusion, "annotations", len(req.Output.Annotations))
}
