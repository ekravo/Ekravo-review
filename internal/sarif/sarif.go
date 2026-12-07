// Package sarif renders review findings as a SARIF 2.1.0 log, so the findings a
// review already produces can be uploaded to GitHub code scanning, an IDE, or
// any other SARIF consumer without a second review pass.
//
// The emitted document follows the 2.1.0 object model: a $schema/version pair, a
// run whose tool.driver names the producer, one reporting descriptor per finding
// category, and one result per finding with a physical location, a message, a
// severity level, a partial fingerprint, and a suppression when a maintainer
// waived it.
package sarif

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/review"
)

// SchemaURI is the canonical SARIF 2.1.0 schema identifier.
const SchemaURI = "https://json.schemastore.org/sarif-2.1.0.json"

// Version is the SARIF version this package emits.
const Version = "2.1.0"

// RuleIDPrefix namespaces every reporting descriptor so a consumer can tell an
// Ekravo rule from any other tool's rule in the same log.
const RuleIDPrefix = "ekravo/"

// Report is the top-level SARIF log.
type Report struct {
	Schema  string `json:"$schema"`
	Version string `json:"version"`
	Runs    []Run  `json:"runs"`
}

// Run is one tool invocation.
type Run struct {
	Tool        Tool         `json:"tool"`
	Invocations []Invocation `json:"invocations,omitempty"`
	Results     []Result     `json:"results"`
}

// Tool describes the producer.
type Tool struct {
	Driver Driver `json:"driver"`
}

// Driver is the tool component that produced the results.
type Driver struct {
	Name           string `json:"name"`
	Version        string `json:"version,omitempty"`
	InformationURI string `json:"informationUri,omitempty"`
	Rules          []Rule `json:"rules,omitempty"`
}

// Rule is a reporting descriptor: one per finding category.
type Rule struct {
	ID                   string            `json:"id"`
	Name                 string            `json:"name,omitempty"`
	ShortDescription     Message           `json:"shortDescription,omitempty"`
	FullDescription      *Message          `json:"fullDescription,omitempty"`
	DefaultConfiguration RuleConfiguration `json:"defaultConfiguration"`
	HelpURI              string            `json:"helpUri,omitempty"`
	Properties           map[string]any    `json:"properties,omitempty"`
}

// RuleConfiguration is a rule's default reporting configuration.
type RuleConfiguration struct {
	Level string `json:"level"`
}

// Message is a SARIF message object.
type Message struct {
	Text string `json:"text"`
}

// Result is one finding.
type Result struct {
	RuleID              string            `json:"ruleId"`
	RuleIndex           int               `json:"ruleIndex"`
	Level               string            `json:"level"`
	Message             Message           `json:"message"`
	Locations           []Location        `json:"locations"`
	PartialFingerprints map[string]string `json:"partialFingerprints,omitempty"`
	Suppressions        []Suppression     `json:"suppressions,omitempty"`
	Properties          map[string]any    `json:"properties,omitempty"`
}

// Location is where a result was found.
type Location struct {
	PhysicalLocation PhysicalLocation `json:"physicalLocation"`
}

// PhysicalLocation is a file region.
type PhysicalLocation struct {
	ArtifactLocation ArtifactLocation `json:"artifactLocation"`
	Region           *Region          `json:"region,omitempty"`
}

// ArtifactLocation identifies the file a result was found in.
type ArtifactLocation struct {
	URI string `json:"uri"`
}

// Region is a line range inside the artifact.
type Region struct {
	StartLine int `json:"startLine"`
}

// Suppression records that a result was accepted rather than fixed. SARIF 2.1.0
// allows kind "inSource" or "external"; a waiver is an external decision, and
// status "accepted" is the value for an accepted risk.
type Suppression struct {
	Kind          string `json:"kind"`
	Status        string `json:"status"`
	Justification string `json:"justification,omitempty"`
}

// FingerprintKey is the partialFingerprints key carrying the review fingerprint,
// so a consumer can correlate SARIF results with the review's own lifecycle
// record across rounds.
const FingerprintKey = "ekravoFingerprint/v1"

// Options configures the log's tool metadata and invocation.
type Options struct {
	// ToolName defaults to "ekravo-review".
	ToolName string
	// Version is the producer version string; empty omits the field.
	Version string
	// InformationURI is the tool's project URL.
	InformationURI string
	// Repo is the reviewed repository (owner/name), recorded in the invocation
	// properties so a multi-repo upload can be attributed.
	Repo string
	// PR is the reviewed pull request number, recorded alongside Repo.
	PR int
	// HeadSHA is the reviewed commit.
	HeadSHA string
	// BlockOn is the severity policy used to fill the per-result "blocking"
	// property. Empty falls back to "high", the default repo policy.
	BlockOn string
	// Now is the invocation timestamp. Zero uses time.Now().
	Now time.Time
}

// Invocation is one run's execution record.
type Invocation struct {
	ExecutionSuccessful bool           `json:"executionSuccessful"`
	StartTimeUTC        string         `json:"startTimeUtc,omitempty"`
	EndTimeUTC          string         `json:"endTimeUtc,omitempty"`
	Properties          map[string]any `json:"properties,omitempty"`
}

// level maps a finding severity to a SARIF result level. Critical and high
// findings are errors because they block a merge under the default policy;
// medium is a warning and low is a note.
func level(s review.Severity) string {
	switch s {
	case review.Critical, review.High:
		return "error"
	case review.Medium:
		return "warning"
	case review.Low:
		return "note"
	default:
		return "warning"
	}
}

// ruleID namespaces a finding category as a rule id.
func ruleID(category string) string {
	category = strings.TrimSpace(strings.ToLower(category))
	if category == "" {
		category = "quality"
	}
	return RuleIDPrefix + category
}

var ruleDescriptions = map[string]string{
	"bug":         "A defect that changes behaviour: wrong result, crash, or broken control flow.",
	"security":    "A security weakness: injection, credential exposure, missing authorization.",
	"performance": "A performance problem: avoidable work on a hot path or unbounded growth.",
	"quality":     "A maintainability problem: duplication, dead code, unclear structure.",
	"test":        "A test problem: missing coverage, brittle assertion, or a test that cannot fail.",
	"docs":        "A documentation problem: missing, stale, or misleading docs.",
}

// Build renders findings as a SARIF 2.1.0 report. Rules are emitted once per
// category present, sorted by id so the output is deterministic. Waived findings
// become results with an accepted suppression: they are still reported, but a
// consumer must not treat them as new work.
func Build(findings []review.Finding, opts Options) Report {
	if opts.ToolName == "" {
		opts.ToolName = "ekravo-review"
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	if opts.BlockOn == "" {
		opts.BlockOn = "high"
	}

	rules := make([]Rule, 0, len(ruleDescriptions))
	index := map[string]int{}
	for _, f := range findings {
		id := ruleID(f.Category)
		if _, ok := index[id]; ok {
			continue
		}
		index[id] = len(rules)
		rules = append(rules, Rule{
			ID:               id,
			Name:             strings.TrimPrefix(id, RuleIDPrefix),
			ShortDescription: Message{Text: shortDescription(f.Category)},
			FullDescription:  &Message{Text: ruleDescriptions[strings.TrimPrefix(id, RuleIDPrefix)]},
			DefaultConfiguration: RuleConfiguration{
				Level: level(f.Severity),
			},
			Properties: map[string]any{"category": strings.TrimPrefix(id, RuleIDPrefix)},
		})
	}
	sort.SliceStable(rules, func(i, j int) bool { return rules[i].ID < rules[j].ID })
	// Re-index after the sort so ruleIndex stays consistent with rules[].
	for i, r := range rules {
		index[r.ID] = i
	}

	results := make([]Result, 0, len(findings))
	for _, f := range findings {
		id := ruleID(f.Category)
		res := Result{
			RuleID:    id,
			RuleIndex: index[id],
			Level:     level(f.Severity),
			Message:   Message{Text: messageText(f)},
			Locations: []Location{{
				PhysicalLocation: PhysicalLocation{
					ArtifactLocation: ArtifactLocation{URI: artifactURI(f.File)},
					Region:           region(f.Line),
				},
			}},
			PartialFingerprints: map[string]string{FingerprintKey: f.Fingerprint()},
			Properties: map[string]any{
				"id":         f.ID(),
				"severity":   string(f.Severity),
				"category":   f.Category,
				"confidence": f.Confidence,
				"blocking":   review.Blocking(f, opts.BlockOn),
			},
		}
		if f.Carried {
			res.Properties["carried"] = true
		}
		if f.Waived {
			res.Properties["waived"] = true
			if f.WaivedBy != "" {
				res.Properties["waived_by"] = f.WaivedBy
			}
			justification := "Waived by a maintainer"
			if f.WaivedBy != "" {
				justification = "Waived by @" + f.WaivedBy
			}
			res.Suppressions = []Suppression{{
				Kind:          "external",
				Status:        "accepted",
				Justification: justification,
			}}
		}
		results = append(results, res)
	}

	inv := Invocation{
		ExecutionSuccessful: true,
		StartTimeUTC:        opts.Now.UTC().Format(time.RFC3339),
		EndTimeUTC:          opts.Now.UTC().Format(time.RFC3339),
	}
	if props := invocationProperties(opts); len(props) > 0 {
		inv.Properties = props
	}

	return Report{
		Schema:  SchemaURI,
		Version: Version,
		Runs: []Run{{
			Tool: Tool{Driver: Driver{
				Name:           opts.ToolName,
				Version:        opts.Version,
				InformationURI: opts.InformationURI,
				Rules:          rules,
			}},
			Invocations: []Invocation{inv},
			Results:     results,
		}},
	}
}

func invocationProperties(opts Options) map[string]any {
	props := map[string]any{}
	if opts.Repo != "" {
		props["repo"] = opts.Repo
	}
	if opts.PR > 0 {
		props["pull_request"] = opts.PR
	}
	if opts.HeadSHA != "" {
		props["head_sha"] = opts.HeadSHA
	}
	return props
}

func shortDescription(category string) string {
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "bug":
		return "Bug"
	case "security":
		return "Security issue"
	case "performance":
		return "Performance issue"
	case "quality":
		return "Code quality issue"
	case "test":
		return "Test issue"
	case "docs":
		return "Documentation issue"
	default:
		return "Review finding"
	}
}

// messageText is the human-readable result message. The title leads, the detail
// and suggested fix follow so an IDE shows the actionable text without a second
// lookup.
func messageText(f review.Finding) string {
	var b strings.Builder
	title := strings.TrimSpace(f.Title)
	if title == "" {
		title = "Review finding"
	}
	b.WriteString(title)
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

// artifactURI normalizes a repository-relative path to the forward-slash form
// SARIF expects.
func artifactURI(path string) string {
	path = strings.TrimSpace(path)
	path = strings.ReplaceAll(path, `\`, "/")
	return strings.TrimPrefix(path, "./")
}

func region(line int) *Region {
	if line <= 0 {
		// A finding without a line has no region; SARIF omits the field rather
		// than reporting an invalid startLine of 0.
		return nil
	}
	return &Region{StartLine: line}
}

// Marshal renders the report as indented JSON, which is what code scanning and
// humans reading an artifact both expect.
func Marshal(r Report) ([]byte, error) {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode sarif: %w", err)
	}
	return append(data, '\n'), nil
}

// Write encodes the report to w.
func Write(w io.Writer, r Report) error {
	data, err := Marshal(r)
	if err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return fmt.Errorf("write sarif: %w", err)
	}
	return nil
}
