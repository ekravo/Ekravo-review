package app

import (
	"context"
	"fmt"
	"strings"

	"github.com/ekravo/Ekravo-review/v2/internal/llm"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

// sectionPayload is the outcome of one review section: findings that passed the
// payload contract, plus the model and token accounting of the call that
// produced them.
type sectionPayload struct {
	findings         []review.Finding
	model            string
	promptTokens     int
	completionTokens int
}

// reviewSectionPayload calls the model for one diff section and validates the
// reply against the review payload schema before any finding is used.
//
// A reply that violates the contract is never coerced or partially kept: the
// model gets exactly one bounded repair attempt, shown its own output and the
// violation list. If the repaired reply is still invalid, the returned
// *review.SchemaError carries every violation and the caller fails the review
// instead of posting findings that were not in the contract.
func (a *App) reviewSectionPayload(ctx context.Context, system, user string, maxOut int) (sectionPayload, error) {
	res, err := a.lm.JSON(ctx, system, user, llm.Options{MaxTokens: maxOut})
	a.metrics.LLMCalls.Add(1)
	if err != nil {
		return sectionPayload{}, err
	}

	out := sectionPayload{
		model:            res.Model,
		promptTokens:     res.Usage.PromptTokens,
		completionTokens: res.Usage.CompletionTokens,
	}

	payload, violations := review.ValidatePayload(res.Raw)
	if len(violations) == 0 {
		out.findings = payload.ToFindings()
		return out, nil
	}

	a.log.Warn("model reply failed schema validation; attempting one repair",
		"model", res.Model, "violations", len(violations), "first", violations[0].Error())

	repairSystem, repairUser := review.RepairPrompt(res.Raw, violations)
	res2, err := a.lm.JSON(ctx, repairSystem, repairUser, llm.Options{MaxTokens: maxOut})
	a.metrics.LLMCalls.Add(1)
	if err != nil {
		// The repair call itself failed (provider error, truncation, timeout).
		// That is an infrastructure failure, not a contract violation, so it is
		// reported as a failed section and the existing requeue path handles it.
		return sectionPayload{}, fmt.Errorf("schema repair call failed: %w", err)
	}

	out.model = res2.Model
	out.promptTokens += res2.Usage.PromptTokens
	out.completionTokens += res2.Usage.CompletionTokens

	payload, violations = review.ValidatePayload(res2.Raw)
	if len(violations) == 0 {
		out.findings = payload.ToFindings()
		return out, nil
	}
	return sectionPayload{}, &review.SchemaError{Attempts: 2, Violations: violations, Raw: res2.Raw}
}

// failSchemaRejected records a schema rejection durably and fails the review
// without posting findings. The audit row and the pull-request comment quote the
// same violation list, so an operator can tell a broken model reply from a
// broken provider.
func (a *App) failSchemaRejected(ctx context.Context, repo string, number int, headSHA string, section int, schemaErr *review.SchemaError) error {
	violations := schemaErr.ViolationStrings()
	reason := fmt.Sprintf("model output failed schema validation after %d attempts (%s); nothing was posted",
		schemaErr.Attempts, strings.Join(firstN(violations, 3), "; "))

	a.log.Error("review payload rejected by schema",
		"repo", repo, "pr", number, "section", section, "violations", len(violations))

	// A rejected attempt still gets a review row so the dashboard shows why the
	// head produced nothing, and so the schema_rejected event has an owner.
	rejected := &store.Review{
		Repo: repo, PR: number, HeadSHA: headSHA, Verdict: "error", State: "open",
		MachineJSON: string(review.FailureJSON(number, repo, reason)),
	}
	if err := a.st.SaveReview(ctx, rejected); err != nil {
		a.log.Warn("could not record rejected review", "repo", repo, "pr", number, "err", err)
	} else if err := a.st.RecordReviewEvent(ctx, rejected.ID, store.EventReviewSchemaRejected, map[string]any{
		"section":    section,
		"attempts":   schemaErr.Attempts,
		"violations": violations,
	}); err != nil {
		a.log.Warn("could not record schema_rejected event", "repo", repo, "pr", number, "err", err)
	}

	a.reportReviewFailure(ctx, repo, number, reason)
	return fmt.Errorf("%s", reason)
}

// firstN returns at most n entries of in, for bounding a violation list that is
// echoed into a comment or a log line.
func firstN(in []string, n int) []string {
	if n <= 0 || len(in) == 0 {
		return nil
	}
	if len(in) <= n {
		return in
	}
	return in[:n]
}
