package review

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/ekravo/Ekravo-review/v2/internal/config"
	"github.com/ekravo/Ekravo-review/v2/internal/diff"
)

// Severity is the impact of a finding.
type Severity string

const (
	Critical Severity = "critical"
	High     Severity = "high"
	Medium   Severity = "medium"
	Low      Severity = "low"
)

func severityRank(s Severity) int {
	switch s {
	case Critical:
		return 4
	case High:
		return 3
	case Medium:
		return 2
	case Low:
		return 1
	default:
		return 0
	}
}

// Categories is the closed set of finding categories. It is the single source
// for ValidCategory, the model contract, and the schema sync test, so a new
// category cannot be added to one place and forgotten in another.
var Categories = []string{"bug", "security", "performance", "quality", "test", "docs"}

// ValidCategory reports whether c is one of the supported categories.
func ValidCategory(c string) bool {
	for _, category := range Categories {
		if c == category {
			return true
		}
	}
	return false
}

// Finding is one validated, line-anchored issue.
type Finding struct {
	File       string   `json:"file"`
	Line       int      `json:"line"`
	Severity   Severity `json:"severity"`
	Category   string   `json:"category"`
	Confidence float64  `json:"confidence"`
	Title      string   `json:"title"`
	Detail     string   `json:"detail"`
	Fix        string   `json:"fix"`

	// Evidence is set only when a finding was checked against web sources.
	Evidence     *Evidence `json:"evidence,omitempty"`
	EvidenceNote string    `json:"evidence_note,omitempty"`

	// Carried marks an open finding brought forward from an earlier review
	// round because the new commits did not resolve it.
	Carried bool `json:"carried,omitempty"`

	// Waived marks a finding a maintainer explicitly accepted. A waived finding
	// stays in the summary so the acceptance is visible, but it never blocks the
	// verdict or an auto-merge.
	Waived bool `json:"waived,omitempty"`
	// WaivedBy is the login that waived the finding.
	WaivedBy string `json:"waived_by,omitempty"`
}

// Waiver is the verdict-facing view of a stored waiver: who accepted a finding
// and why. The store keeps the durable record; this is what the decision needs.
type Waiver struct {
	By     string
	Reason string
}

// ApplyWaivers marks every finding whose fingerprint a maintainer waived. It is
// the single place waivers reach the verdict, so the bot, the CLI and the SARIF
// exporter cannot disagree about what is blocking.
func ApplyWaivers(findings []Finding, waived map[string]string) {
	if len(waived) == 0 {
		return
	}
	for i := range findings {
		if by, ok := waived[findings[i].Fingerprint()]; ok {
			findings[i].Waived = true
			findings[i].WaivedBy = by
		}
	}
}

// ID returns a stable identity for a finding across review rounds: the same
// defect on the same added line keeps the same ID, so agents can track what
// is new, still open, and resolved. It is line-anchored, so it is the display
// handle only: any push that shifts the anchor changes the ID. Resolution is
// anchored on Fingerprint instead.
func (f Finding) ID() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%s|%s", f.File, f.Line, f.Category, strings.ToLower(f.Title))))
	return "f-" + hex.EncodeToString(sum[:6])
}

// Fingerprint identifies the defect itself, independent of where it currently
// sits: sha256 of file|category|lower(title) with no line component. Two rounds
// of the same defect share a fingerprint even when an unrelated edit shifted
// the anchor line, which is what carry-forward matching and
// resolved_since_last_round use. It is not a display handle; use ID for that.
func (f Finding) Fingerprint() string {
	sum := sha256.Sum256([]byte(f.File + "|" + f.Category + "|" + strings.ToLower(f.Title)))
	return "fp-" + hex.EncodeToString(sum[:])
}

// Dropped records a finding removed by validation, for logs and metrics.
type Dropped struct {
	Finding Finding
	Reason  string
}

// findingFieldAliases maps canonical finding fields to the names small models
// use instead. Aliases are copied into the canonical key before schema
// validation; values are never coerced, so a wrong type is rejected rather than
// silently converted.
var findingFieldAliases = []struct {
	canonical string
	aliases   []string
}{
	{"file", []string{"path", "filename"}},
	{"line", []string{"line_number", "start_line", "new_line"}},
	{"severity", []string{"priority", "level"}},
	{"category", []string{"type", "kind"}},
	{"confidence", []string{"score"}},
	{"title", []string{"summary", "message", "issue"}},
	{"detail", []string{"details", "description", "body", "explanation"}},
	{"fix", []string{"suggestion", "recommendation", "remediation"}},
}

// ParseFindings accepts the shapes small models actually return:
// {"findings":[...]}, {"issues":[...]}, a bare array, or a nested object.
// Common aliases are mapped to canonical field names, then every item is
// validated against the embedded JSON schema. An item that fails validation is
// dropped with a reason instead of being coerced into a plausible finding.
//
// It is the lenient envelope parser: it salvages the findings it can from a
// sloppy reply. The strict path for the review pipeline is ValidatePayload,
// which rejects the whole reply and reports every violation instead of
// silently keeping a subset.
func ParseFindings(raw []byte) ([]Finding, []Dropped, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, nil, fmt.Errorf("empty model output")
	}

	var items []json.RawMessage
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, nil, fmt.Errorf("decode findings array: %w", err)
		}
	default:
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, nil, fmt.Errorf("decode findings object: %w", err)
		}
		for _, key := range []string{"findings", "issues", "results", "comments"} {
			if v, ok := obj[key]; ok {
				if err := json.Unmarshal(v, &items); err == nil {
					break
				}
			}
		}
		if items == nil {
			// one level of nesting: {"review":{"findings":[...]}}
			for _, v := range obj {
				var nested map[string]json.RawMessage
				if json.Unmarshal(v, &nested) != nil {
					continue
				}
				if f, ok := nested["findings"]; ok && json.Unmarshal(f, &items) == nil {
					break
				}
			}
		}
		if items == nil {
			return nil, nil, fmt.Errorf("no findings array in model output")
		}
	}

	findings := make([]Finding, 0, len(items))
	var dropped []Dropped
	for i, item := range items {
		var m map[string]any
		if err := json.Unmarshal(item, &m); err != nil || m == nil {
			dropped = append(dropped, Dropped{
				Reason: fmt.Sprintf("finding %d is not a JSON object", i+1),
			})
			continue
		}
		normalizeFindingAliases(m)
		if err := validateFindingObject(m); err != nil {
			dropped = append(dropped, Dropped{
				Finding: findingFromMap(m),
				Reason:  err.Error(),
			})
			continue
		}
		findings = append(findings, findingFromMap(m))
	}
	return findings, dropped, nil
}

// normalizeFindingAliases copies a recognized alias into its canonical field
// when the canonical field is absent. It lowercases the closed enums (severity
// and category) but performs no other coercion: type checking stays with the
// schema validator.
func normalizeFindingAliases(m map[string]any) {
	for _, field := range findingFieldAliases {
		if _, present := m[field.canonical]; present {
			continue
		}
		for _, alias := range field.aliases {
			if v, present := m[alias]; present {
				m[field.canonical] = v
				break
			}
		}
	}
	// Drop the alias keys once they have been copied. The schema rejects unknown
	// fields, so leaving an alias behind would make a salvaged finding look
	// invalid and silently discard the value that was just recovered.
	for _, field := range findingFieldAliases {
		for _, alias := range field.aliases {
			if alias == field.canonical {
				continue
			}
			delete(m, alias)
		}
	}
	for _, key := range []string{"severity", "category"} {
		if s, ok := m[key].(string); ok {
			m[key] = strings.ToLower(strings.TrimSpace(s))
		}
	}
}

// findingFromMap builds a Finding from a map that has already passed schema
// validation. Type assertions are safe because the schema enforced them.
func findingFromMap(m map[string]any) Finding {
	return Finding{
		File:       stringValue(m["file"]),
		Line:       intValue(m["line"]),
		Severity:   Severity(stringValue(m["severity"])),
		Category:   stringValue(m["category"]),
		Confidence: floatValue(m["confidence"]),
		Title:      strings.TrimSpace(stringValue(m["title"])),
		Detail:     strings.TrimSpace(stringValue(m["detail"])),
		Fix:        strings.TrimSpace(stringValue(m["fix"])),
	}
}

// Validate enforces the invariant that matters most: every finding points at a
// line that exists in the new file, so a RIGHT-side inline comment can never
// point past the end of the file. Unanchored findings are dropped, not guessed.
func Validate(findings []Finding, files []*diff.File, max int) ([]Finding, []Dropped) {
	byPath := make(map[string]*diff.File, len(files))
	for _, f := range files {
		byPath[f.Path] = f
	}

	seen := map[string]bool{}
	perFile := map[string]int{}
	kept := make([]Finding, 0, len(findings))
	var dropped []Dropped

	for _, f := range findings {
		f.File = normalizePath(f.File, byPath)
		target := byPath[f.File]
		if target == nil {
			dropped = append(dropped, Dropped{f, "file not in diff"})
			continue
		}

		if f.Severity != Critical && f.Severity != High && f.Severity != Medium && f.Severity != Low {
			// An unknown severity is a model formatting failure, not evidence
			// of impact; default to the least blocking level.
			f.Severity = Low
		}
		if !ValidCategory(f.Category) {
			f.Category = "quality"
		}
		f.Title = strings.TrimSpace(f.Title)
		f.Detail = strings.TrimSpace(f.Detail)
		f.Fix = strings.TrimSpace(f.Fix)
		if f.Title == "" {
			f.Title = firstSentence(f.Detail)
		}
		if f.Title == "" {
			dropped = append(dropped, Dropped{f, "empty title"})
			continue
		}
		if f.Confidence <= 0 {
			f.Confidence = 0.6
		}
		if f.Confidence > 1 {
			f.Confidence = 1
		}
		if f.Confidence < 0.6 {
			dropped = append(dropped, Dropped{f, "confidence below 0.6"})
			continue
		}

		line, ok := anchor(target, f.Line)
		if !ok {
			dropped = append(dropped, Dropped{f, fmt.Sprintf("line %d has no new-file line nearby", f.Line)})
			continue
		}
		f.Line = line

		if len(f.Detail) > 1500 {
			f.Detail = truncateUTF8(f.Detail, 1500)
		}
		if len(f.Fix) > 1000 {
			f.Fix = truncateUTF8(f.Fix, 1000)
		}

		if selfContradictoryClaim(f) {
			dropped = append(dropped, Dropped{f, "claim compares identical names"})
			continue
		}

		key := fmt.Sprintf("%s|%d|%s|%s", f.File, f.Line, f.Category, strings.ToLower(f.Title))
		if seen[key] {
			continue
		}
		if perFile[f.File] >= 5 {
			dropped = append(dropped, Dropped{f, "per-file finding cap"})
			continue
		}
		if max > 0 && len(kept) >= max {
			dropped = append(dropped, Dropped{f, "global finding cap"})
			continue
		}

		seen[key] = true
		perFile[f.File]++
		kept = append(kept, f)
	}

	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].File != kept[j].File {
			return kept[i].File < kept[j].File
		}
		if kept[i].Line != kept[j].Line {
			return kept[i].Line < kept[j].Line
		}
		return severityRank(kept[i].Severity) > severityRank(kept[j].Severity)
	})
	return kept, dropped
}

func anchor(f *diff.File, line int) (int, bool) {
	if line <= 0 {
		return 0, false
	}
	// AnchorLine always returns a new-file line: an added line when the hunk
	// adds anything, otherwise a surviving context line. A deletion-only hunk
	// with no context reports false so the finding stays in the summary.
	return f.AnchorLine(line)
}

var quotedToken = regexp.MustCompile(`['"` + "`" + `]([^'"` + "`" + `]{1,80})['"` + "`" + `]`)

// selfContradictoryClaim catches the common weak-model failure of proposing a
// correction whose "correct" name is identical to the "wrong" one, e.g.
// "fs.readFileSync does not exist — should be fs.readFileSync".
func selfContradictoryClaim(f Finding) bool {
	text := f.Title + " " + f.Detail
	lower := strings.ToLower(text)
	triggers := []string{"instead of", "should be", "typo", "misspell", "does not exist", "not a method", "not a function", "not standard"}
	triggered := false
	for _, t := range triggers {
		if strings.Contains(lower, t) {
			triggered = true
			break
		}
	}
	if !triggered {
		return false
	}
	m := quotedToken.FindAllStringSubmatch(text, -1)
	seen := map[string]bool{}
	for _, match := range m {
		name := strings.ToLower(strings.TrimSpace(match[1]))
		if name == "" {
			continue
		}
		if seen[name] {
			return true
		}
		seen[name] = true
	}
	return false
}

func normalizePath(p string, known map[string]*diff.File) string {
	p = strings.TrimSpace(strings.Trim(p, "`'\""))
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "a/")
	p = strings.TrimPrefix(p, "b/")
	p = strings.ReplaceAll(p, `\`, "/")
	if _, ok := known[p]; ok {
		return p
	}
	for path := range known {
		if strings.HasSuffix(path, "/"+p) || strings.HasSuffix(p, "/"+path) {
			return path
		}
	}
	return p
}

// Verdict is the review outcome, computed from validated findings only.
type Verdict struct {
	Decision string
	Counts   map[Severity]int
	Blocking int
	Reason   string
	// BlockOn is the effective severity policy the decision was made under.
	BlockOn string
	// Waived counts findings a maintainer accepted. They are excluded from the
	// decision: an accepted finding must not keep a pull request red or block an
	// auto-merge.
	Waived int
}

// Decide applies the repo's block_on policy. A model cannot approve code on
// vibes: the decision is a pure function of validated findings.
func Decide(findings []Finding, blockOn string) Verdict {
	rules := map[string]int{"none": 99, "critical": 4, "high": 3, "medium": 2, "low": 1}
	threshold, ok := rules[blockOn]
	if !ok {
		threshold = 3
		blockOn = "high"
	}

	v := Verdict{Counts: map[Severity]int{}, BlockOn: blockOn}
	considered := 0
	for _, f := range findings {
		if f.Waived {
			// A waiver is a maintainer decision, not a severity fact: count it
			// separately and keep it out of the decision entirely.
			v.Waived++
			continue
		}
		considered++
		v.Counts[f.Severity]++
		if severityRank(f.Severity) >= threshold {
			v.Blocking++
		}
	}

	switch {
	case v.Blocking > 0:
		v.Decision = "changes"
		v.Reason = fmt.Sprintf("%d blocking issue(s) at or above %s severity", v.Blocking, blockOn)
	case considered > 0:
		v.Decision = "suggestions"
		v.Reason = "no blocking issues; minor findings only"
	default:
		v.Decision = "approve"
		v.Reason = "no issues found"
	}
	return v
}

// Blocking reports whether one finding meets the effective block_on policy.
// A waived finding is never blocking, whatever its severity.
func Blocking(f Finding, blockOn string) bool {
	if f.Waived {
		return false
	}
	rules := map[string]int{"none": 99, "critical": 4, "high": 3, "medium": 2, "low": 1}
	threshold, ok := rules[blockOn]
	if !ok {
		threshold = 3
	}
	return severityRank(f.Severity) >= threshold
}

// ReviewEvent maps a verdict to the GitHub review event. Suggestions are
// non-blocking, so they APPROVE: an agent waiting for approval must not loop
// forever fixing optional notes while each fix attracts fresh nits.
func ReviewEvent(decision string, autoApprove bool) string {
	if !autoApprove {
		return "COMMENT"
	}
	switch decision {
	case "approve", "suggestions":
		return "APPROVE"
	case "changes":
		return "REQUEST_CHANGES"
	default:
		return "COMMENT"
	}
}

// Meta is the pull-request context sent to the model and rendered in comments.
type Meta struct {
	Number       int
	Repo         string
	URL          string
	Title        string
	Body         string
	Author       string
	Base         string
	Head         string
	Commits      int
	ChangedFiles int
	Additions    int
	Deletions    int
	Labels       []string
}

func normalizeRepoConfig(rc *config.RepoConfig) *config.RepoConfig {
	if rc == nil {
		return config.DefaultRepoConfig()
	}
	return rc
}

func stringValue(v any) string {
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func intValue(v any) int {
	f, ok := v.(float64)
	if !ok {
		return 0
	}
	return int(f)
}

func floatValue(v any) float64 {
	f, _ := v.(float64)
	return f
}

func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Split only on terminators (./!/?) that are followed by whitespace or
	// end-of-input AND sit at rune index >= 20. This skips abbreviations
	// like "e.g." (period followed by a letter) and version markers like
	// "v1.2.3" (period between digits).
	const minIdx = 20
	runes := []rune(s)
	for i, r := range runes {
		if r != '.' && r != '!' && r != '?' {
			continue
		}
		// Must be followed by whitespace or end-of-input.
		if i+1 < len(runes) {
			next := runes[i+1]
			if next != ' ' && next != '\t' && next != '\n' && next != '\r' {
				continue
			}
		}
		if i < minIdx {
			continue
		}
		return strings.TrimSpace(string(runes[:i+1]))
	}
	// No terminator found; fall back to a word-boundary truncation.
	return truncateUTF8(s, 120)
}

// truncateUTF8 cuts s at a rune boundary at or before n bytes, appending "…"
// only when characters were actually dropped.
func truncateUTF8(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	// Walk back from the byte limit to a valid UTF-8 rune start.
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	if n <= 0 {
		return ""
	}
	return s[:n] + "…"
}

// sanitizeModelText neutralizes anything in model-written text that could
// forge markdown structure when echoed into a comment: headings, blockquotes,
// callouts, HTML, and HTML-comment terminators.
func sanitizeModelText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "-->", "-- >")
	// Break callout markers even after the leading > was escaped to &gt;.
	s = strings.ReplaceAll(s, "[!", "&#91;!")
	// Escape raw < and > that are not part of an already-safe entity.
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		default:
			b.WriteRune(r)
		}
	}
	s = b.String()
	// Prefix line-leading markdown headings so models cannot forge top-level
	// structure inside quoted text. Callout markers and blockquotes are already
	// neutralised above ("[!" and ">" were rewritten), so they cannot start a
	// line by the time we get here.
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		trim := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trim, "#") {
			lines[i] = line[:len(line)-len(trim)] + "\\" + trim
		}
	}
	s = strings.Join(lines, "\n")
	// Collapse runs of three or more newlines into two.
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return s
}

// mdCell keeps model-written text inside one markdown table cell: it
// sanitizes the markdown and then escapes characters that would break the
// cell boundary.
func mdCell(s string) string {
	s = sanitizeModelText(s)
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString("\\\\")
		case '|':
			b.WriteString("\\|")
		case '`':
			b.WriteString("\\`")
		case '\n':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// safeURL parses raw as an absolute URL and returns it unchanged only when
// the scheme is http(s) and the host is non-empty. Any other value is
// rejected so it can be omitted from rendered output.
func safeURL(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return "", false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false
	}
	if u.Host == "" {
		return "", false
	}
	return raw, true
}

// prURL builds a clickable link to the pull request: prefers the API-provided
// Meta.URL after validating it, otherwise constructs one from the repo. When
// neither is available it returns the empty string so the renderer can omit
// the link rather than emit a broken one.
func prURL(metaURL, repo string, number int) string {
	if u, ok := safeURL(metaURL); ok {
		return u
	}
	if repo == "" || number <= 0 {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)
}

// locationURL returns the blob link for a finding. When repo is empty the
// link is omitted; when commit is empty "HEAD" is used as the ref so GitHub
// resolves to the default branch.
func locationURL(repo, commit, path string, line int) string {
	if repo == "" || path == "" || line <= 0 {
		return ""
	}
	ref := strings.TrimSpace(commit)
	if ref == "" {
		ref = "HEAD"
	}
	segs := strings.Split(path, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return fmt.Sprintf("https://github.com/%s/blob/%s/%s#L%d", repo, ref, strings.Join(segs, "/"), line)
}

// pluralize returns "1 thing" or "N things" using English rules.
func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}
