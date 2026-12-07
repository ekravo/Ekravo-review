package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

// findingUpdates maps this round's validated findings onto the store's
// lifecycle shape. The fingerprint is the identity: the same defect on a
// shifted line keeps one row.
func findingUpdates(findings []review.Finding) []store.FindingUpdate {
	out := make([]store.FindingUpdate, 0, len(findings))
	for _, f := range findings {
		body := strings.TrimSpace(f.Detail)
		if fix := strings.TrimSpace(f.Fix); fix != "" {
			if body != "" {
				body += "\n\n"
			}
			body += "Fix: " + fix
		}
		evidence := strings.TrimSpace(f.EvidenceNote)
		if f.Evidence != nil {
			if raw, err := json.Marshal(f.Evidence); err == nil {
				evidence = string(raw)
			}
		}
		out = append(out, store.FindingUpdate{
			Fingerprint: f.Fingerprint(),
			File:        f.File,
			Line:        f.Line,
			Severity:    string(f.Severity),
			Category:    f.Category,
			Title:       f.Title,
			Body:        body,
			Evidence:    evidence,
		})
	}
	return out
}

// applyStoredWaivers marks findings a maintainer accepted. It is the single
// place stored waivers reach the verdict, so the bot, the CLI and the SARIF
// exporter cannot disagree about what is blocking.
func (a *App) applyStoredWaivers(ctx context.Context, repo string, number int, findings []review.Finding) []review.Finding {
	waived, err := a.st.WaivedFingerprints(ctx, repo, number)
	if err != nil {
		// A waiver read failure must not silently approve a PR: fail open to
		// "no waivers", which keeps the finding blocking.
		a.log.Warn("could not load waivers", "repo", repo, "pr", number, "err", err)
		return findings
	}
	review.ApplyWaivers(findings, waived)
	return findings
}

// recordFindingRound persists the durable lifecycle record for one review
// round. The JSON blob on the reviews row stays authoritative for display; a
// failure here is logged, not fatal, because the review itself already posted.
// A single unusable finding is reported but never discards the rest of the
// round: the store writes each finding independently.
func (a *App) recordFindingRound(ctx context.Context, reviewID int64, repo string, number int, headSHA string, findings []review.Finding) {
	res, err := a.st.SaveReviewFindings(ctx, reviewID, repo, number, headSHA, findingUpdates(findings))
	if err != nil {
		a.log.Warn("could not record every finding; the rest were kept",
			"repo", repo, "pr", number, "review", reviewID, "err", err)
	}
	if res != nil {
		a.log.Debug("finding lifecycle recorded",
			"repo", repo, "pr", number, "observed", len(res.Findings), "resolved", len(res.Resolved))
	}
}

// waiveFinding implements `@bot waive <id> [reason]`. The id is either the
// line-anchored display id from the review summary (f-…) or a fingerprint
// (fp-…); a unique prefix is accepted so a user can copy the short form.
func (a *App) waiveFinding(ctx context.Context, repo string, number int, args, actor string) error {
	fields := strings.Fields(args)
	if len(fields) == 0 {
		return a.commandReply(ctx, repo, number,
			"Usage: `@"+a.cfg.Bot.Handle+" waive <finding-id> [reason]`. The id is the `f-…` value in the review summary.")
	}
	id := strings.ToLower(strings.TrimSpace(fields[0]))
	reason := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(args), fields[0]))

	prev, ok, err := a.st.LatestReview(ctx, repo, number)
	if err != nil {
		return err
	}
	if !ok {
		return a.commandReply(ctx, repo, number,
			"There is no stored review for this pull request yet, so there is no finding to waive.")
	}
	found, ok := matchFinding(priorFindings(prev), id)
	if !ok {
		return a.commandReply(ctx, repo, number,
			fmt.Sprintf("I could not find finding `%s` in the latest review of this pull request.", mdInline(id)))
	}
	if actor == "" {
		actor = "unknown"
	}
	state, err := a.st.WaiveFinding(ctx, repo, number, found.Fingerprint(), actor, reason, prev.HeadSHA)
	if err != nil {
		return err
	}
	a.log.Info("finding waived", "repo", repo, "pr", number,
		"fingerprint", state.Fingerprint, "actor", state.WaivedBy, "reason", state.WaiverReason)

	var b strings.Builder
	fmt.Fprintf(&b, "Waived `%s` (%s:%d, %s severity): **%s**.\n\n",
		found.ID(), found.File, found.Line, found.Severity, mdInline(found.Title))
	fmt.Fprintf(&b, "It no longer blocks this pull request or its auto-merge. Recorded by @%s", mdInline(state.WaivedBy))
	if state.WaiverReason != "" {
		fmt.Fprintf(&b, " (%s)", mdInline(state.WaiverReason))
	}
	b.WriteString(".")
	return a.commandReply(ctx, repo, number, b.String())
}

// matchFinding resolves a user-supplied id against the findings of the latest
// review. An exact display id or fingerprint wins; otherwise a unique prefix of
// either is accepted so a short id copied from a comment resolves.
func matchFinding(findings []review.Finding, id string) (review.Finding, bool) {
	if id == "" {
		return review.Finding{}, false
	}
	var prefixMatches []review.Finding
	for _, f := range findings {
		display := strings.ToLower(f.ID())
		fingerprint := strings.ToLower(f.Fingerprint())
		if id == display || id == fingerprint {
			return f, true
		}
		if strings.HasPrefix(display, id) || strings.HasPrefix(fingerprint, id) {
			prefixMatches = append(prefixMatches, f)
		}
	}
	if len(prefixMatches) == 1 {
		return prefixMatches[0], true
	}
	return review.Finding{}, false
}

// mdInline keeps a model- or user-supplied value inside one markdown code span
// or line so a waiver reply cannot forge structure in the PR thread.
func mdInline(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "`", "'")
	return strings.TrimSpace(s)
}
