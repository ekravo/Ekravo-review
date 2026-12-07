package sarif

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ekravo/Ekravo-review/v2/internal/review"
)

func sampleFindings() []review.Finding {
	return []review.Finding{
		{
			File: "app/main.go", Line: 12, Severity: review.Critical, Category: "security",
			Confidence: 0.9, Title: "SQL injection", Detail: "Query built by concatenation.",
			Fix: "Parameterise the query.",
		},
		{
			File: "app/render.go", Line: 40, Severity: review.Medium, Category: "performance",
			Confidence: 0.8, Title: "Repeated scan", Fix: "Index by id.",
		},
		{
			File: "app/util.go", Line: 0, Severity: review.Low, Category: "docs",
			Confidence: 0.7, Title: "Undocumented flag",
		},
	}
}

// TestBuildProducesRequiredSARIF210Fields pins R-23/R-42: the document carries
// the 2.1.0 identity, a named driver, one rule per category, and every result
// has the fields a consumer requires.
func TestBuildProducesRequiredSARIF210Fields(t *testing.T) {
	opts := Options{
		Version: "1.2.3", InformationURI: "https://example.test/ekravo",
		Repo: "o/r", PR: 7, HeadSHA: "sha1",
		Now: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC),
	}
	raw, err := Marshal(Build(sampleFindings(), opts))
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc["$schema"] != SchemaURI {
		t.Fatalf("$schema = %v, want %s", doc["$schema"], SchemaURI)
	}
	if doc["version"] != "2.1.0" {
		t.Fatalf("version = %v, want 2.1.0", doc["version"])
	}

	runs, ok := doc["runs"].([]any)
	if !ok || len(runs) != 1 {
		t.Fatalf("runs = %v, want exactly one", doc["runs"])
	}
	run := runs[0].(map[string]any)

	tool := run["tool"].(map[string]any)
	driver := tool["driver"].(map[string]any)
	if driver["name"] != "ekravo-review" {
		t.Fatalf("driver.name = %v, want ekravo-review", driver["name"])
	}
	if driver["version"] != "1.2.3" {
		t.Fatalf("driver.version = %v", driver["version"])
	}

	rules, ok := driver["rules"].([]any)
	if !ok || len(rules) != 3 {
		t.Fatalf("rules = %v, want one per category", driver["rules"])
	}
	ruleIDs := map[string]bool{}
	for _, r := range rules {
		rule := r.(map[string]any)
		id, _ := rule["id"].(string)
		if !strings.HasPrefix(id, RuleIDPrefix) {
			t.Fatalf("rule id %q is not namespaced", id)
		}
		ruleIDs[id] = true
		if _, ok := rule["shortDescription"].(map[string]any); !ok {
			t.Fatalf("rule %q has no shortDescription", id)
		}
		cfg, ok := rule["defaultConfiguration"].(map[string]any)
		if !ok || cfg["level"] == "" {
			t.Fatalf("rule %q has no defaultConfiguration.level", id)
		}
	}

	results, ok := run["results"].([]any)
	if !ok || len(results) != 3 {
		t.Fatalf("results = %v, want one per finding", run["results"])
	}
	for _, r := range results {
		result := r.(map[string]any)
		ruleID, _ := result["ruleId"].(string)
		if !ruleIDs[ruleID] {
			t.Fatalf("result ruleId %q does not match any rule", ruleID)
		}
		if idx, ok := result["ruleIndex"].(float64); !ok || int(idx) < 0 || int(idx) >= len(rules) {
			t.Fatalf("result ruleIndex = %v, want an index into rules[]", result["ruleIndex"])
		}
		if result["level"] == "" {
			t.Fatalf("result has no level: %v", result)
		}
		msg, ok := result["message"].(map[string]any)
		if !ok || msg["text"] == "" {
			t.Fatalf("result has no message.text: %v", result)
		}
		locs, ok := result["locations"].([]any)
		if !ok || len(locs) == 0 {
			t.Fatalf("result has no locations: %v", result)
		}
		physical := locs[0].(map[string]any)["physicalLocation"].(map[string]any)
		artifact := physical["artifactLocation"].(map[string]any)
		if uri, _ := artifact["uri"].(string); uri == "" || strings.Contains(uri, "\\") {
			t.Fatalf("artifactLocation.uri = %v, want a forward-slash relative path", artifact["uri"])
		}
		fingerprints, ok := result["partialFingerprints"].(map[string]any)
		if !ok {
			t.Fatalf("result has no partialFingerprints: %v", result)
		}
		if fp, _ := fingerprints[FingerprintKey].(string); !strings.HasPrefix(fp, "fp-") {
			t.Fatalf("partialFingerprints[%s] = %v", FingerprintKey, fingerprints[FingerprintKey])
		}
	}

	// The medium result carries a region; the unanchored low one must omit it
	// rather than emit startLine 0, which the schema rejects.
	medium, ok := findResult(t, results, "app/render.go")
	if !ok {
		t.Fatal("no result for app/render.go")
	}
	if _, ok := medium["locations"].([]any)[0].(map[string]any)["physicalLocation"].(map[string]any)["region"]; !ok {
		t.Fatal("anchored result lost its region")
	}
	unanchored, ok := findResult(t, results, "app/util.go")
	if !ok {
		t.Fatal("no result for app/util.go")
	}
	if _, ok := unanchored["locations"].([]any)[0].(map[string]any)["physicalLocation"].(map[string]any)["region"]; ok {
		t.Fatal("unanchored result emitted a region")
	}

	invs, ok := run["invocations"].([]any)
	if !ok || len(invs) != 1 {
		t.Fatalf("invocations = %v, want one", run["invocations"])
	}
	inv := invs[0].(map[string]any)
	if inv["executionSuccessful"] != true {
		t.Fatalf("executionSuccessful = %v, want true", inv["executionSuccessful"])
	}
	props, _ := inv["properties"].(map[string]any)
	if props["repo"] != "o/r" || props["head_sha"] != "sha1" {
		t.Fatalf("invocation properties = %v", props)
	}
	if inv["startTimeUtc"] != "2024-05-01T12:00:00Z" {
		t.Fatalf("startTimeUtc = %v", inv["startTimeUtc"])
	}
}

// findResult locates a result by artifact URI.
func findResult(t *testing.T, results []any, uri string) (map[string]any, bool) {
	t.Helper()
	for _, r := range results {
		result := r.(map[string]any)
		physical := result["locations"].([]any)[0].(map[string]any)["physicalLocation"].(map[string]any)
		artifact := physical["artifactLocation"].(map[string]any)
		if artifact["uri"] == uri {
			return result, true
		}
	}
	return nil, false
}

// TestLevelMapping pins the severity translation: blocking severities are
// errors, medium is a warning, low is a note.
func TestLevelMapping(t *testing.T) {
	cases := map[review.Severity]string{
		review.Critical: "error",
		review.High:     "error",
		review.Medium:   "warning",
		review.Low:      "note",
	}
	for sev, want := range cases {
		if got := level(sev); got != want {
			t.Errorf("level(%s) = %q, want %q", sev, got, want)
		}
	}
}

// TestWaivedFindingIsSuppressed covers R-12 in the exporter: a waived finding is
// still reported, but with an accepted external suppression so a consumer does
// not open a new alert for accepted risk.
func TestWaivedFindingIsSuppressed(t *testing.T) {
	f := review.Finding{
		File: "app/main.go", Line: 12, Severity: review.High, Category: "bug",
		Confidence: 0.9, Title: "Nil dereference", Waived: true, WaivedBy: "maint",
	}
	raw, err := Marshal(Build([]review.Finding{f}, Options{}))
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var rep Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(rep.Runs) != 1 || len(rep.Runs[0].Results) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	result := rep.Runs[0].Results[0]
	if len(result.Suppressions) != 1 {
		t.Fatalf("suppressions = %+v, want one", result.Suppressions)
	}
	sup := result.Suppressions[0]
	if sup.Kind != "external" || sup.Status != "accepted" {
		t.Fatalf("suppression = %+v, want external/accepted", sup)
	}
	if !strings.Contains(sup.Justification, "maint") {
		t.Fatalf("justification = %q, want the waiving login", sup.Justification)
	}
	if result.Properties["blocking"] != false {
		t.Fatalf("properties.blocking = %v, want false", result.Properties["blocking"])
	}
	if result.Properties["waived"] != true {
		t.Fatalf("properties.waived = %v, want true", result.Properties["waived"])
	}
}

// TestBuildIsDeterministic keeps diffs of uploaded artifacts stable: the same
// findings produce byte-identical JSON.
func TestBuildIsDeterministic(t *testing.T) {
	opts := Options{Now: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)}
	first, err := Marshal(Build(sampleFindings(), opts))
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	second, err := Marshal(Build(sampleFindings(), opts))
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("two builds of the same findings differ")
	}
	if !bytes.HasSuffix(first, []byte("\n")) {
		t.Fatal("marshalled report must end with a newline")
	}
	if !bytes.Contains(first, []byte("\n  ")) {
		t.Fatal("marshalled report is not indented")
	}
}

// TestBuildWithNoFindingsStillEmitsValidLog keeps the empty case usable.
func TestBuildWithNoFindingsStillEmitsValidLog(t *testing.T) {
	rep := Build(nil, Options{})
	if rep.Version != Version || rep.Schema != SchemaURI {
		t.Fatalf("identity = %s/%s", rep.Version, rep.Schema)
	}
	if len(rep.Runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(rep.Runs))
	}
	if rep.Runs[0].Results == nil {
		t.Fatal("results must be an empty array, not null")
	}
	if len(rep.Runs[0].Results) != 0 {
		t.Fatalf("results = %+v, want none", rep.Runs[0].Results)
	}
	if rep.Runs[0].Tool.Driver.Name == "" {
		t.Fatal("driver.name must never be empty")
	}
}

// TestWriteEncodesToWriter covers the writer path the CLI uses.
func TestWriteEncodesToWriter(t *testing.T) {
	var buf bytes.Buffer
	if err := Write(&buf, Build(sampleFindings(), Options{})); err != nil {
		t.Fatalf("Write: %v", err)
	}
	var rep Report
	if err := json.Unmarshal(buf.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(rep.Runs[0].Results) != len(sampleFindings()) {
		t.Fatalf("results = %d, want %d", len(rep.Runs[0].Results), len(sampleFindings()))
	}
}
