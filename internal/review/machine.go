package review

import (
	"encoding/json"
	"fmt"
	"strings"
)

// MachineBlockVersion is the schema version of the hidden JSON contract.
// Bump it only for breaking changes; agents pin on the marker prefix.
const MachineBlockVersion = 1

// machineMarker opens the hidden HTML comment every review body carries.
// It is a stable, versioned delimiter an agent can locate without parsing
// markdown, and it never renders in the GitHub UI.
const machineMarker = "<!-- ekravo-review:v1"

// MachineStatus is the closed enum an automated reader gates on. It answers
// "what should I do next?" without interpreting prose:
//   - action_required: fix the blocking findings and push again
//   - pass: nothing to fix; the reviewed head is clean
//   - pass_with_suggestions: mergeable; notes are optional — do not push more commits for them
//   - incomplete: the review did not cover the whole diff; do not treat as a pass
//   - error: the review failed; retry
type MachineStatus string

const (
	StatusActionRequired  MachineStatus = "action_required"
	StatusPass            MachineStatus = "pass"
	StatusPassSuggestions MachineStatus = "pass_with_suggestions"
	StatusIncomplete      MachineStatus = "incomplete"
	StatusError           MachineStatus = "error"
)

// MachineFinding is one finding in the machine block.
type MachineFinding struct {
	ID         string   `json:"id"`
	File       string   `json:"file"`
	Line       int      `json:"line"`
	Severity   Severity `json:"severity"`
	Category   string   `json:"category"`
	Blocking   bool     `json:"blocking"`
	Confidence float64  `json:"confidence"`
	Title      string   `json:"title"`
	Detail     string   `json:"detail,omitempty"`
	Fix        string   `json:"fix"`
	Carried    bool     `json:"carried,omitempty"`
	// Evidence is the web-verified support attached to a finding. It is
	// omitted when the finding was not checked against sources.
	Evidence     *Evidence `json:"evidence,omitempty"`
	EvidenceNote string    `json:"evidence_note,omitempty"`
	// Waived reports that a maintainer accepted the finding, so it is not
	// blocking and must not be treated as work to do.
	Waived   bool   `json:"waived,omitempty"`
	WaivedBy string `json:"waived_by,omitempty"`
}

// MachineCoverage tells the reader how much of the PR this review saw.
type MachineCoverage struct {
	Complete       bool   `json:"complete"`
	Truncated      bool   `json:"truncated"`
	SectionsTotal  int    `json:"sections_total"`
	SectionsFailed int    `json:"sections_failed"`
	Incremental    bool   `json:"incremental"`
	SinceSHA       string `json:"since_sha,omitempty"`
	Dropped        int    `json:"dropped"`
	// DroppedReasons breaks Dropped down by why a finding was discarded, so a
	// reader can tell "the model hallucinated files" from "the per-file cap
	// bit". The values sum to Dropped; the field is additive and omitted when
	// nothing was dropped.
	DroppedReasons map[string]int `json:"dropped_reasons,omitempty"`
	InlinePosted   int            `json:"inline_posted"`
}

// MachineReview is the JSON payload inside the hidden marker. Everything an
// agent needs — verdict, worklist, done-condition, coverage — in one parse.
type MachineReview struct {
	Schema   int              `json:"schema"`
	PR       int              `json:"pr"`
	Repo     string           `json:"repo,omitempty"`
	HeadSHA  string           `json:"head_sha"`
	Status   MachineStatus    `json:"status"`
	Verdict  string           `json:"verdict"`
	Blocking int              `json:"blocking"`
	Counts   map[Severity]int `json:"counts"`
	// Waived counts findings a maintainer accepted; they are excluded from
	// Blocking and from the verdict.
	Waived   int              `json:"waived,omitempty"`
	Coverage MachineCoverage  `json:"coverage"`
	Findings []MachineFinding `json:"findings"`
	// Reason explains an incomplete block that was produced without a model
	// run (empty diff, no reviewable files). It is additive and omitted for a
	// normal review.
	Reason string `json:"reason,omitempty"`
	// ResolvedIDs holds fingerprints (not line-anchored IDs) of prior
	// findings this round no longer reports.
	ResolvedIDs []string `json:"resolved_since_last_round,omitempty"`
}

// StatusOf maps a verdict and coverage flags to the machine status enum.
// A partial review can never report a pass: green on part of a diff is not
// green, and an agent must keep the PR open until a complete pass exists.
func StatusOf(v Verdict, truncated bool, failed int) MachineStatus {
	if truncated || failed > 0 {
		return StatusIncomplete
	}
	switch v.Decision {
	case "changes":
		return StatusActionRequired
	case "suggestions":
		return StatusPassSuggestions
	case "approve":
		return StatusPass
	default:
		return StatusIncomplete
	}
}

// BuildMachine assembles the machine contract for a summary. It is exported so
// the review service can persist exactly what it posts, and the dashboard API
// can serve the same status, coverage, and findings without re-parsing prose.
func BuildMachine(in SummaryInput) MachineReview {
	status := StatusOf(in.Verdict, in.Truncated, in.Failed)
	m := MachineReview{
		Schema:   MachineBlockVersion,
		PR:       in.Meta.Number,
		Repo:     in.Meta.Repo,
		HeadSHA:  in.Commit,
		Status:   status,
		Verdict:  in.Verdict.Decision,
		Blocking: in.Verdict.Blocking,
		Counts:   in.Verdict.Counts,
		Waived:   in.Verdict.Waived,
		Coverage: MachineCoverage{
			Complete:       status == StatusPass || status == StatusPassSuggestions || status == StatusActionRequired,
			Truncated:      in.Truncated,
			SectionsTotal:  in.Sections,
			SectionsFailed: in.Failed,
			Incremental:    in.Incremental,
			SinceSHA:       in.SinceSHA,
			Dropped:        in.Dropped,
			DroppedReasons: in.DroppedReasons,
			InlinePosted:   in.InlinePosted,
		},
		Findings:    make([]MachineFinding, 0, len(in.Findings)),
		ResolvedIDs: in.ResolvedIDs,
	}
	for _, f := range in.Findings {
		m.Findings = append(m.Findings, MachineFinding{
			ID:           f.ID(),
			File:         f.File,
			Line:         f.Line,
			Severity:     f.Severity,
			Category:     f.Category,
			Blocking:     Blocking(f, in.Verdict.BlockOn),
			Confidence:   f.Confidence,
			Title:        neutralizeTerminator(f.Title),
			Detail:       neutralizeTerminator(f.Detail),
			Fix:          neutralizeTerminator(f.Fix),
			Carried:      f.Carried,
			Evidence:     f.Evidence,
			EvidenceNote: neutralizeTerminator(f.EvidenceNote),
			Waived:       f.Waived,
			WaivedBy:     f.WaivedBy,
		})
	}
	return m
}

// MachineJSON marshals the machine contract for storage. A marshal failure is
// impossible for the plain struct in practice; callers may treat a nil result
// as "not recorded" and the API falls back to the stored verdict.
func MachineJSON(in SummaryInput) []byte {
	data, err := json.Marshal(BuildMachine(in))
	if err != nil {
		return nil
	}
	return data
}

// MachineBlock renders the hidden JSON comment for a summary. It is placed
// at the very top of the body so a byte-budget truncation can never cut it.
func MachineBlock(in SummaryInput) string {
	data, err := json.Marshal(BuildMachine(in))
	if err != nil {
		// Marshal of plain structs cannot fail in practice; fall back to a
		// minimal error block rather than emitting broken JSON.
		return machineMarker + "\n{\"schema\":1,\"status\":\"error\"}\n-->\n"
	}
	return machineMarker + "\n" + string(data) + "\n-->\n"
}

// Reasons a review produced an incomplete machine block without consulting
// the model. They are part of the wire contract: readers match on them.
const (
	// ReasonEmptyDiff is emitted when the pull request has no changed files.
	ReasonEmptyDiff = "empty_diff"
	// ReasonNoReviewableFiles is emitted when the diff exists but every file
	// was ignored, removed, or unparsable.
	ReasonNoReviewableFiles = "no_reviewable_files"
)

// IncompleteMachine builds the machine contract for a review that ran but
// covered nothing, so an automated reader sees status "incomplete" with a
// reason instead of a missing block it would wait on forever.
func IncompleteMachine(pr int, repo, reason string) MachineReview {
	return MachineReview{
		Schema:   MachineBlockVersion,
		PR:       pr,
		Repo:     repo,
		Status:   StatusIncomplete,
		Reason:   neutralizeTerminator(reason),
		Coverage: MachineCoverage{},
	}
}

// IncompleteBlock renders the machine contract for a review that ran but
// covered nothing, so an automated reader sees status "incomplete" with a
// reason instead of a missing block it would wait on forever.
func IncompleteBlock(pr int, repo, reason string) string {
	m := IncompleteMachine(pr, repo, reason)
	data, err := json.Marshal(m)
	if err != nil {
		return machineMarker + "\n{\"schema\":1,\"status\":\"incomplete\"}\n-->\n"
	}
	return fmt.Sprintf("%s\n%s\n-->\n", machineMarker, data)
}

// FailureBlock renders the machine contract for a failed review, so an agent
// can distinguish "review errored, retry" from a verdict without prose.
func FailureBlock(pr int, repo, reason string) string {
	data := FailureJSON(pr, repo, reason)
	if data == nil {
		return machineMarker + "\n{\"schema\":1,\"status\":\"error\"}\n-->\n"
	}
	return fmt.Sprintf("%s\n%s\n-->\n", machineMarker, data)
}

// FailureJSON marshals the machine contract for a failed review. It is the
// stored form of the same object FailureBlock renders, so the dashboard and the
// pull request body cannot disagree about why a review produced nothing.
func FailureJSON(pr int, repo, reason string) []byte {
	reason = neutralizeTerminator(reason)
	data, err := json.Marshal(struct {
		Schema int           `json:"schema"`
		PR     int           `json:"pr"`
		Repo   string        `json:"repo,omitempty"`
		Status MachineStatus `json:"status"`
		Error  string        `json:"error"`
	}{MachineBlockVersion, pr, repo, StatusError, reason})
	if err != nil {
		return nil
	}
	return data
}

// neutralizeTerminator keeps a model-written "-->" from closing the hidden
// machine comment early. It must run before json.Marshal, which escapes '>'.
func neutralizeTerminator(s string) string {
	return strings.ReplaceAll(s, "-->", "-- >")
}
