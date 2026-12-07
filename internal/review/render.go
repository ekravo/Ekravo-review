package review

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

var severityBadge = map[Severity]string{
	Critical: "🔴 Critical",
	High:     "🟠 High",
	Medium:   "🟡 Medium",
	Low:      "🟢 Low",
}

// InlineBody renders the comment attached to one line of the diff. GitHub nests
// these under the changed line, so the severity leads, the title is the largest
// element, and the fix stays above the fold.
func InlineBody(f Finding) string {
	var b strings.Builder

	fmt.Fprintf(&b, "> %s · %s · `%s`\n\n", severityBadge[f.Severity], titleCase(f.Category), f.ID())

	// Titles are model-written too; sanitise them like Detail and Fix so they
	// cannot forge headings, callouts, or raw HTML in the posted comment.
	fmt.Fprintf(&b, "**%s**\n\n", truncateUTF8(sanitizeModelText(f.Title), 200))

	if f.Detail != "" {
		// Sanitise exactly like the summary table (mdCell) so model-written text
		// cannot forge markdown structure in either rendering path.
		b.WriteString(blockquote(sanitizeModelText(f.Detail)))
	}

	if f.Fix != "" {
		b.WriteString("**Suggested fix**\n\n")
		// The suggested fix is model-written too: sanitise it exactly like
		// Detail so it cannot forge headings, callouts, or raw HTML.
		b.WriteString(truncateUTF8(sanitizeModelText(f.Fix), 1000))
		b.WriteString("\n\n")
	}

	if f.Evidence != nil && len(f.Evidence.Sources) > 0 {
		var kept []Source
		for _, s := range f.Evidence.Sources {
			if u, ok := safeURL(s.URL); ok {
				kept = append(kept, Source{Title: s.Title, URL: u})
			}
		}
		if len(kept) > 0 {
			b.WriteString("<details>\n<summary>Sources</summary>\n\n")
			if f.EvidenceNote != "" {
				fmt.Fprintf(&b, "%s\n\n", mdCell(f.EvidenceNote))
			}
			for _, s := range kept {
				fmt.Fprintf(&b, "- [%s](%s)\n", mdCell(s.Title), s.URL)
			}
			b.WriteString("</details>\n")
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

// blockquote prefixes every non-empty line with "> " so model-written detail
// text is rendered as a blockquote, never as live markdown structure.
func blockquote(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i, line := range lines {
		if line == "" {
			lines[i] = ">"
		} else {
			lines[i] = "> " + line
		}
	}
	return strings.Join(lines, "\n") + "\n\n"
}

// SummaryInput is everything the review body needs to describe one run.
type SummaryInput struct {
	Meta     Meta
	Findings []Finding
	Verdict  Verdict
	Dropped  int
	// DroppedReasons counts dropped findings by reason. It is reported in the
	// machine block so an agent can see why coverage shrank.
	DroppedReasons map[string]int
	Model          string
	Handle         string
	Truncated      bool
	Failed         int
	Sections       int
	Incremental    bool
	Commit         string
	Duration       time.Duration
	// SinceSHA is the previously reviewed head when Incremental is true.
	SinceSHA string
	// ResolvedIDs lists fingerprints of previous-round findings that this
	// round no longer reports, so an agent can see its fixes landed. The wire
	// field stays resolved_since_last_round; matching is fingerprint-anchored
	// so a line shift does not read as a fix.
	ResolvedIDs []string
	// InlinePosted is how many findings also got an inline comment.
	InlinePosted int
	// RepoURL is the project link shown in the footer. Empty falls back to the
	// canonical repository, so self-hosted forks can point at their own copy.
	RepoURL string
	// Now is the wall-clock time used in the footer. Zero falls back to
	// time.Now() so callers do not have to set it in tests that don't care.
	Now time.Time
}

// Summary renders the review body shown alongside the inline comments. It is
// plain GitHub-flavored markdown: a compact header, one verdict callout, one
// coverage callout (when applicable), a blocking table, collapsible
// suggestions, a concise agent fix prompt, and a one-line footer.
func Summary(in SummaryInput) string {
	if in.Now.IsZero() {
		in.Now = time.Now()
	}

	var b strings.Builder

	// The machine contract leads the body so byte-budget truncation of the
	// human markdown below can never cut it off.
	b.WriteString(MachineBlock(in))
	b.WriteString("\n")

	partial := in.Truncated || in.Failed > 0

	b.WriteString("## Ekravo Review\n\n")
	b.WriteString(headline(in, partial))
	b.WriteString("\n\n")

	label := fmt.Sprintf("#%d", in.Meta.Number)
	if title := strings.TrimSpace(in.Meta.Title); title != "" {
		label += " · " + title
	}
	if link := prURL(in.Meta.URL, in.Meta.Repo, in.Meta.Number); link != "" {
		fmt.Fprintf(&b, "[%s](%s)", label, link)
	} else {
		b.WriteString(label)
	}

	if in.Meta.Author != "" {
		fmt.Fprintf(&b, " · @%s", in.Meta.Author)
	}
	b.WriteString("\n")

	if meta := metaLine(in); meta != "" {
		fmt.Fprintf(&b, "%s\n", meta)
	}

	b.WriteString("\n")
	b.WriteString(verdictCallout(in, partial))
	if partial {
		b.WriteString(coverageCallout(in))
	}

	if len(in.ResolvedIDs) > 0 {
		fmt.Fprintf(&b, "✔ %s.\n\n", pluralize(len(in.ResolvedIDs), "previous finding resolved", "previous findings resolved"))
	}

	if len(in.Findings) > 0 {
		blk := blockingList(in.Findings, in.Verdict.BlockOn)
		sug := suggestionsList(in.Findings, in.Verdict.BlockOn)
		if len(blk) > 0 {
			b.WriteString("### Blocking\n\n")
			b.WriteString(findingsTable(blk, in.Meta.Repo, in.Commit, in.InlinePosted, len(in.Findings), in.Verdict.BlockOn, false))
			b.WriteString("\n")
		}
		if len(sug) > 0 {
			fmt.Fprintf(&b, "<details>\n<summary><strong>%s</strong></summary>\n\n", pluralize(len(sug), "non-blocking suggestion", "non-blocking suggestions"))
			b.WriteString(findingsTable(sug, in.Meta.Repo, in.Commit, in.InlinePosted, len(in.Findings), in.Verdict.BlockOn, true))
			b.WriteString("\n</details>\n\n")
		}
		if len(blk) > 0 {
			b.WriteString(agentPrompt(in, blk))
		}
	}

	if in.Dropped > 0 {
		fmt.Fprintf(&b, "<sub>%s dropped because they did not point at a changed line in this PR.</sub>\n\n", pluralize(in.Dropped, "finding", "findings"))
	}

	b.WriteString(footer(in))
	return b.String()
}

// partitionByBlocking returns the count of blocking and non-blocking findings.
func partitionByBlocking(findings []Finding, blockOn string) (blocking, suggestions int) {
	for _, f := range findings {
		if Blocking(f, blockOn) {
			blocking++
		} else {
			suggestions++
		}
	}
	return blocking, suggestions
}

func blockingList(findings []Finding, blockOn string) []Finding {
	out := make([]Finding, 0, len(findings))
	for _, f := range findings {
		if Blocking(f, blockOn) {
			out = append(out, f)
		}
	}
	return out
}

func suggestionsList(findings []Finding, blockOn string) []Finding {
	out := make([]Finding, 0, len(findings))
	for _, f := range findings {
		if !Blocking(f, blockOn) {
			out = append(out, f)
		}
	}
	return out
}

// waivedCount counts findings a maintainer accepted.
func waivedCount(findings []Finding) int {
	n := 0
	for _, f := range findings {
		if f.Waived {
			n++
		}
	}
	return n
}

// headline returns the bolded single-line verdict with the finding counts.
func headline(in SummaryInput, partial bool) string {
	blocking, suggestions := partitionByBlocking(in.Findings, in.Verdict.BlockOn)
	waived := waivedCount(in.Findings)
	// A waived finding is neither blocking nor a suggestion: it was accepted.
	suggestions -= waived

	var head string
	switch {
	case partial && in.Verdict.Decision == "changes":
		head = "Changes requested · incomplete review"
	case partial && (in.Verdict.Decision == "approve" || in.Verdict.Decision == "suggestions"):
		head = "Incomplete review — not approved"
	case in.Verdict.Decision == "changes":
		head = "Changes requested"
	case in.Verdict.Decision == "suggestions":
		head = "Approved with suggestions"
	case in.Verdict.Decision == "approve":
		head = "Approved"
	default:
		head = "Review posted"
	}

	var counts []string
	switch {
	case len(in.Findings) == 0:
		counts = append(counts, "No findings")
	default:
		if blocking > 0 {
			counts = append(counts, pluralize(blocking, "blocking", "blocking"))
		}
		if suggestions > 0 {
			counts = append(counts, pluralize(suggestions, "suggestion", "suggestions"))
		}
		if waived > 0 {
			counts = append(counts, pluralize(waived, "waived finding", "waived findings"))
		}
	}
	if len(counts) > 0 {
		return fmt.Sprintf("**%s** · %s", head, strings.Join(counts, " · "))
	}
	return fmt.Sprintf("**%s**", head)
}

// metaLine builds the compact metadata line. Unknown values are omitted so
// reviewers never see "—" placeholders.
func metaLine(in SummaryInput) string {
	var parts []string
	if in.Meta.ChangedFiles > 0 {
		parts = append(parts, fmt.Sprintf("%d files", in.Meta.ChangedFiles))
	}
	if in.Meta.Additions > 0 || in.Meta.Deletions > 0 {
		parts = append(parts, fmt.Sprintf("+%d −%d", in.Meta.Additions, in.Meta.Deletions))
	}
	if in.Duration > 0 {
		parts = append(parts, in.Duration.Round(100*time.Millisecond).String())
	}
	if in.InlinePosted > 0 {
		parts = append(parts, fmt.Sprintf("%d inline comments", in.InlinePosted))
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

// verdictCallout returns the single-line, human-facing verdict callout.
func verdictCallout(in SummaryInput, partial bool) string {
	files := collectFiles(blockingList(in.Findings, in.Verdict.BlockOn), 3)
	switch in.Verdict.Decision {
	case "changes":
		noun := pluralize(in.Verdict.Blocking, "blocking finding", "blocking findings")
		var body string
		if files == "" {
			body = fmt.Sprintf("%s. Fix these before merging.", noun)
		} else {
			body = fmt.Sprintf("%s in %s. Fix these before merging.", noun, files)
		}
		return fmt.Sprintf("> [!WARNING]\n> %s\n\n", body)
	case "suggestions":
		if partial {
			return "> [!IMPORTANT]\n> Part of this diff was not reviewed. Do not treat this as a pass.\n\n"
		}
		return "> [!NOTE]\n> No blocking findings. The notes below are optional.\n\n"
	case "approve":
		if partial {
			return "> [!IMPORTANT]\n> Part of this diff was not reviewed. Do not treat this as a pass.\n\n"
		}
		return "> [!TIP]\n> No issues found. Safe to merge.\n\n"
	default:
		return "> [!IMPORTANT]\n> Verdict could not be determined. Do not treat this as a pass.\n\n"
	}
}

// coverageCallout is emitted only when the review was incomplete; it merges
// the truncation and section-failure messages into one callout.
func coverageCallout(in SummaryInput) string {
	body := "Incomplete review — "
	switch {
	case in.Truncated && in.Failed > 0:
		body += fmt.Sprintf("the diff exceeded the review budget and %d of %d sections failed", in.Failed, in.Sections)
	case in.Truncated:
		body += "the diff exceeded the review budget"
	default:
		body += fmt.Sprintf("%d of %d sections failed", in.Failed, in.Sections)
	}
	body += ". Findings below cover only part of this PR."
	return fmt.Sprintf("> [!IMPORTANT]\n> %s\n\n", mdCell(body))
}

// collectFiles returns a comma-separated list of the unique files touched by
// the findings, each rendered as a literal code span, capped at max with an
// "and N more" tail. The tail counts only unique files that were not shown.
func collectFiles(findings []Finding, max int) string {
	seen := map[string]bool{}
	var all []string
	for _, f := range findings {
		name := strings.TrimSpace(sanitizeModelText(f.File))
		// A backtick inside a file name would terminate the code span early.
		name = strings.ReplaceAll(name, "`", "'")
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		all = append(all, name)
	}

	shown := all
	if max > 0 && len(shown) > max {
		shown = shown[:max]
	}
	quoted := make([]string, len(shown))
	for i, name := range shown {
		quoted[i] = "`" + name + "`"
	}
	out := strings.Join(quoted, ", ")
	if extra := len(all) - len(shown); extra > 0 {
		out += fmt.Sprintf(" and %d more", extra)
	}
	return out
}

func findingsTable(findings []Finding, repo, commit string, inlinePosted int, totalFindings int, blockOn string, showNonBlocking bool) string {
	sorted := append([]Finding(nil), findings...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if a, b := severityRank(sorted[i].Severity), severityRank(sorted[j].Severity); a != b {
			return a > b
		}
		if sorted[i].File != sorted[j].File {
			return sorted[i].File < sorted[j].File
		}
		return sorted[i].Line < sorted[j].Line
	})

	showDetail := inlinePosted < totalFindings

	var b strings.Builder
	b.WriteString("| Severity | Location | Finding |\n")
	b.WriteString("|:--|:--|:--|\n")
	for _, f := range sorted {
		title := truncateUTF8(f.Title, 200)
		finding := "**" + mdCell(title) + "**"
		if category := titleCase(f.Category); category != "" {
			finding += " · " + mdCell(category)
		}
		if showNonBlocking {
			finding += " · _non-blocking_"
		}
		if f.Waived {
			finding += " · _waived"
			if by := mdCell(f.WaivedBy); by != "" {
				finding += " by @" + by
			}
			finding += "_"
		}
		if f.Carried {
			finding += " · _open since previous round_"
		}
		if showDetail || f.Carried {
			if detail := truncateUTF8(f.Detail, 200); detail != "" {
				finding += "<br><sub>" + mdCell(detail) + "</sub>"
			}
			if fix := truncateUTF8(f.Fix, 200); fix != "" {
				finding += "<br><sub>**Fix:** " + mdCell(fix) + "</sub>"
			}
		}

		var location string
		if link := locationURL(repo, commit, f.File, f.Line); link != "" {
			location = fmt.Sprintf("[`%s:%d`](%s)", mdCell(f.File), f.Line, link)
		} else {
			location = fmt.Sprintf("`%s:%d`", mdCell(f.File), f.Line)
		}
		fmt.Fprintf(&b, "| %s | %s | %s |\n", severityBadge[f.Severity], location, finding)
	}
	return b.String()
}

// agentPrompt renders the blocking-findings worklist, ordered by severity then
// file then line, so an automated fixer can act without re-parsing prose.
func agentPrompt(in SummaryInput, blocking []Finding) string {
	sorted := append([]Finding(nil), blocking...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if a, b := severityRank(sorted[i].Severity), severityRank(sorted[j].Severity); a != b {
			return a > b
		}
		if sorted[i].File != sorted[j].File {
			return sorted[i].File < sorted[j].File
		}
		return sorted[i].Line < sorted[j].Line
	})

	var b strings.Builder
	b.WriteString("<details>\n<summary>Agent fix prompt</summary>\n\n")
	b.WriteString("````text\n")
	fmt.Fprintf(&b, "Fix the blocking findings in PR #%d. Do not push commits for non-blocking notes.\n", in.Meta.Number)
	for _, f := range sorted {
		line := fmt.Sprintf("- [BLOCKING] %s %s:%d (%s/%s) %s",
			f.ID(), f.File, f.Line, f.Severity, f.Category,
			strings.ReplaceAll(truncateUTF8(f.Title, 200), "\n", " "))
		if fix := strings.ReplaceAll(truncateUTF8(sanitizeModelText(f.Fix), 200), "\n", " "); fix != "" {
			line += "\n  Fix: " + fix
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	b.WriteString("````\n\n</details>\n\n")
	return b.String()
}

// footer renders the single closing line. The three-command footer is kept as
// CommandsFooter for command responses, never appended to the review body.
func footer(in SummaryInput) string {
	model := in.Model
	if model == "" {
		model = "unknown"
	}
	parts := []string{fmt.Sprintf("Reviewed by `%s`", model)}
	if in.Commit != "" {
		sha := in.Commit
		if len(sha) > 7 {
			sha = sha[:7]
		}
		parts = append(parts, fmt.Sprintf("commit `%s`", sha))
	}
	parts = append(parts, in.Now.UTC().Format("2006-01-02 15:04 MST"))
	repoURL := strings.TrimSpace(in.RepoURL)
	if repoURL == "" {
		repoURL = "https://github.com/ekravo/Ekravo-review"
	}
	if u, ok := safeURL(repoURL); ok {
		parts = append(parts, fmt.Sprintf("[Ekravo Review](%s)", u))
	} else {
		parts = append(parts, "Ekravo Review")
	}
	return fmt.Sprintf("<sub>%s</sub>\n", strings.Join(parts, " · "))
}

// CommandsFooter is appended to command responses.
func CommandsFooter(handle string) string {
	return fmt.Sprintf("<sub>Commands: `@%s review` · `@%s explain` · `@%s summarize`</sub>", handle, handle, handle)
}

func titleCase(s string) string {
	switch s {
	case "bug":
		return "Bug"
	case "security":
		return "Security"
	case "performance":
		return "Performance"
	case "quality":
		return "Code Quality"
	case "test":
		return "Tests"
	case "docs":
		return "Docs"
	default:
		return s
	}
}
