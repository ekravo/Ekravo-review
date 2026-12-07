package app

import (
	"context"
	"encoding/json"
	"sort"
	"strconv"
	"strings"

	"github.com/ekravo/Ekravo-review/v2/internal/diff"
	"github.com/ekravo/Ekravo-review/v2/internal/review"
	"github.com/ekravo/Ekravo-review/v2/internal/store"
)

// headTree is the set of paths that exist at the reviewed commit. A nil
// headTree means the listing could not be read (or GitHub truncated it), so a
// path missing from the incremental diff is not proof of deletion.
type headTree map[string]bool

// has reports whether path exists at the reviewed commit.
func (h headTree) has(path string) bool { return h[path] }

// carryForward keeps an incremental re-review honest. The incremental diff
// only shows new commits, so a blocking finding the author never fixed would
// otherwise vanish from the verdict and the PR would approve itself green.
//
// A prior finding is resolved when the new commits edit or remove its anchor
// line, and also when its file is gone from the head tree: a deleted or
// renamed-away file can never be fixed, so carrying the finding forever would
// keep the PR red for good. Findings whose file was not touched at all are
// carried forward. When the head tree is unknown (head == nil) an absent path
// is carried, never resolved: a listing failure must not clear a blocker.
func carryForward(prior []review.Finding, touched []*diff.File, head headTree, blockOn string) (carried, resolved []review.Finding) {
	byPath := make(map[string]*diff.File, len(touched))
	for _, f := range touched {
		byPath[f.Path] = f
		// A rename lands in the diff under its new path; index the old one too
		// so a finding anchored before the rename is found, not treated as an
		// untouched file.
		if f.OldPath != "" && f.OldPath != f.Path {
			byPath[f.OldPath] = f
		}
	}
	for _, p := range prior {
		// Only blocking findings gate the verdict; optional notes are not
		// carried, so the author is never nagged into fixing them.
		if !review.Blocking(p, blockOn) {
			continue
		}
		f := byPath[p.File]
		if f == nil {
			if head != nil && !head.has(p.File) {
				// The file no longer exists at head: deleted, or renamed away
				// with no content change to follow.
				resolved = append(resolved, p)
				continue
			}
			p.Carried = true
			carried = append(carried, p)
			continue
		}
		if f.Path != p.File {
			// The file was renamed: follow it to the new path so the finding
			// stops pointing at a path that no longer exists.
			p.File = f.Path
		}
		if !lineTouched(f, p.Line) {
			p.Carried = true
			carried = append(carried, p)
			continue
		}
		resolved = append(resolved, p)
	}
	return carried, resolved
}

// lineTouched reports whether the incremental diff edited or removed the
// anchor line. Prior findings are anchored in the previous head, which is the
// OLD side of the incremental diff, so hunk old-side spans are the authority.
func lineTouched(f *diff.File, line int) bool {
	for _, h := range f.Hunks {
		if h.OldCount > 0 && line >= h.OldStart && line < h.OldStart+h.OldCount {
			return true
		}
	}
	return false
}

// priorFindings decodes the stored findings of the previous review round.
func priorFindings(prev *store.Review) []review.Finding {
	if prev == nil || strings.TrimSpace(prev.FindingsJSON) == "" {
		return nil
	}
	var out []review.Finding
	if err := json.Unmarshal([]byte(prev.FindingsJSON), &out); err != nil {
		return nil
	}
	return out
}

// mergeCarried combines this round's findings with carried-forward ones,
// dropping any carried finding the model re-reported. Matching is
// fingerprint-anchored, so a re-report that moved to a shifted line still
// supersedes the carried copy; the file:line key is kept as well so a
// reworded re-report on the same anchor wins too.
func mergeCarried(fresh, carried []review.Finding) []review.Finding {
	seen := make(map[string]bool, 2*len(fresh))
	for _, f := range fresh {
		seen[f.Fingerprint()] = true
		seen[f.File+":"+strconv.Itoa(f.Line)] = true
	}
	out := append([]review.Finding(nil), fresh...)
	for _, c := range carried {
		if seen[c.Fingerprint()] || seen[c.File+":"+strconv.Itoa(c.Line)] {
			continue
		}
		out = append(out, c)
	}
	return out
}

// resolvedFingerprints lists previous-round findings this round no longer
// reports. Matching is fingerprint-anchored: an edit that only shifts lines
// does not resolve a defect the model still reports.
// An edited anchor only counts as resolved when the model did not re-report
// a defect on the same file:line; otherwise the fix failed and the finding
// is still open under its new wording. The touched list is the incremental
// diff, whose old side matches the previous head the findings anchor to.
func resolvedFingerprints(prior, current []review.Finding, touched []*diff.File, touchedResolved []review.Finding) []string {
	byPath := make(map[string]*diff.File, len(touched))
	for _, f := range touched {
		byPath[f.Path] = f
		if f.OldPath != "" && f.OldPath != f.Path {
			byPath[f.OldPath] = f
		}
	}
	nowFP := make(map[string]bool, len(current))
	for _, f := range current {
		nowFP[f.Fingerprint()] = true
	}
	reopened := make(map[string]bool, len(touchedResolved))
	for _, p := range touchedResolved {
		for _, f := range current {
			if f.File != p.File {
				continue
			}
			if f.Line == p.Line || lineTouchedNew(byPath[f.File], f.Line) {
				reopened[p.Fingerprint()] = true
				break
			}
		}
	}
	seen := make(map[string]bool, len(prior))
	var out []string
	for _, p := range prior {
		// Follow a rename first: a finding carried under its new path is
		// still open and must never be reported resolved.
		if f := byPath[p.File]; f != nil {
			p.File = f.Path
		}
		fp := p.Fingerprint()
		if nowFP[fp] || reopened[fp] || seen[fp] {
			continue
		}
		seen[fp] = true
		out = append(out, fp)
	}
	sort.Strings(out)
	return out
}

// lineTouchedNew reports whether a new-side line sits inside an edited hunk.
func lineTouchedNew(f *diff.File, line int) bool {
	if f == nil {
		return false
	}
	for _, h := range f.Hunks {
		if h.NewCount > 0 && line >= h.NewStart && line < h.NewStart+h.NewCount {
			return true
		}
	}
	return false
}

// severityOrder ranks severities for display and the inline-comment budget.
func severityOrder(s review.Severity) int {
	switch s {
	case review.Critical:
		return 4
	case review.High:
		return 3
	case review.Medium:
		return 2
	case review.Low:
		return 1
	default:
		return 0
	}
}

// loadPrior fetches the previous review record once per run; callers pass it
// to diffFor and the carry-forward step so the store is not queried twice. A
// review only counts as prior when its head is the current head or an ancestor
// of it, so a force-push cannot resurrect findings from rewritten history.
func (a *App) loadPrior(ctx context.Context, repo string, number int, headSHA string) *store.Review {
	prev, ok, err := a.st.LatestReviewForHead(ctx, repo, number, headSHA, a.ancestryCheck(ctx, repo, headSHA))
	if err != nil || !ok {
		return nil
	}
	return prev
}

// ancestryCheck returns a predicate the store can use to decide whether a
// stored review head is an ancestor of headSHA. A nil GitHub client (a
// hand-built App in a test) yields nil, which makes the store accept only an
// exact head match; the caller then takes the safe full-diff path.
func (a *App) ancestryCheck(ctx context.Context, repo, headSHA string) func(string) bool {
	if a.gh == nil || headSHA == "" {
		return nil
	}
	return func(candidate string) bool {
		ok, err := a.gh.IsAncestor(ctx, repo, candidate, headSHA)
		if err != nil {
			a.log.Warn("could not establish review ancestry; using a full diff",
				"repo", repo, "ancestor", candidate, "head", headSHA, "err", err)
			return false
		}
		return ok
	}
}
