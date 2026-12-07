package review

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// validPayload is the shape the prompt asks the model to return.
const validPayload = `{"findings":[{"file":"app/main.go","line":2,"severity":"high",` +
	`"category":"bug","confidence":0.9,"title":"Target is nil",` +
	`"detail":"Target is dereferenced without a nil check.","fix":"Guard the call."}]}`

func TestValidatePayloadAcceptsValidReply(t *testing.T) {
	payload, violations := ValidatePayload([]byte(validPayload))
	if len(violations) != 0 {
		t.Fatalf("violations = %v, want none", violations)
	}
	if len(payload.Findings) != 1 {
		t.Fatalf("findings = %d, want 1", len(payload.Findings))
	}
	f := payload.ToFindings()[0]
	if f.File != "app/main.go" || f.Line != 2 || f.Severity != High || f.Category != "bug" {
		t.Fatalf("converted finding = %+v", f)
	}
	if f.Title != "Target is nil" || f.Confidence != 0.9 || f.Fix != "Guard the call." {
		t.Fatalf("converted finding lost fields: %+v", f)
	}
}

func TestValidatePayloadAcceptsEmptyFindings(t *testing.T) {
	payload, violations := ValidatePayload([]byte(`{"findings":[]}`))
	if len(violations) != 0 {
		t.Fatalf("violations = %v, want none", violations)
	}
	if len(payload.Findings) != 0 {
		t.Fatalf("findings = %d, want 0", len(payload.Findings))
	}
}

// TestValidatePayloadReportsViolationClasses pins R-14: every class of contract
// violation is rejected with a path, never coerced into a plausible finding.
func TestValidatePayloadReportsViolationClasses(t *testing.T) {
	oversized := func(n int) string { return strings.Repeat("x", n) }
	cases := map[string]struct {
		raw  string
		want string
	}{
		"missing required field": {
			`{"findings":[{"file":"a.go","line":2,"severity":"high","category":"bug"}]}`,
			`field "findings[0].title": is required`,
		},
		"wrong type": {
			`{"findings":[{"file":"a.go","line":"2","severity":"high","category":"bug","title":"t"}]}`,
			`field "findings[0].line": must be integer, got string`,
		},
		"bad severity enum": {
			`{"findings":[{"file":"a.go","line":2,"severity":"blocker","category":"bug","title":"t"}]}`,
			`field "findings[0].severity": must be one of critical, high, medium, low`,
		},
		"bad category enum": {
			`{"findings":[{"file":"a.go","line":2,"severity":"high","category":"style","title":"t"}]}`,
			`field "findings[0].category": must be one of bug, security, performance, quality, test, docs`,
		},
		"negative line": {
			`{"findings":[{"file":"a.go","line":-3,"severity":"high","category":"bug","title":"t"}]}`,
			`field "findings[0].line": must be >= 1`,
		},
		"zero line": {
			`{"findings":[{"file":"a.go","line":0,"severity":"high","category":"bug","title":"t"}]}`,
			`field "findings[0].line": must be >= 1`,
		},
		"oversized title": {
			`{"findings":[{"file":"a.go","line":2,"severity":"high","category":"bug","title":"` + oversized(MaxTitleRunes+1) + `"}]}`,
			`field "findings[0].title": must be at most 120 characters`,
		},
		"oversized detail": {
			`{"findings":[{"file":"a.go","line":2,"severity":"high","category":"bug","title":"t","detail":"` + oversized(MaxDetailRunes+1) + `"}]}`,
			`field "findings[0].detail": must be at most 1500 characters`,
		},
		"unknown finding field": {
			`{"findings":[{"file":"a.go","line":2,"severity":"high","category":"bug","title":"t","impact":"crash"}]}`,
			`field "findings[0].impact": is not an allowed field`,
		},
		"unknown root field": {
			`{"verdict":"pass","findings":[]}`,
			`field "verdict": is not an allowed field`,
		},
		"missing findings": {
			`{}`,
			`field "findings": is required`,
		},
		"non-object root array": {
			`[{"file":"a.go"}]`,
			`payload: must be a JSON object, got array`,
		},
		"non-object root string": {
			`"no findings"`,
			`payload: must be a JSON object, got string`,
		},
		"null root": {
			`null`,
			`payload: must be a JSON object, got null`,
		},
		"empty payload": {
			"   \n\t ",
			`payload: is empty`,
		},
		"invalid JSON": {
			`{"findings":[`,
			`payload: is not valid JSON`,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			payload, violations := ValidatePayload([]byte(tc.raw))
			if len(violations) == 0 {
				t.Fatalf("accepted an invalid payload: %s", tc.raw)
			}
			joined := strings.Join(errorStrings(violations), "\n")
			if !strings.Contains(joined, tc.want) {
				t.Fatalf("violations = %q, want it to contain %q", joined, tc.want)
			}
			if len(payload.Findings) != 0 {
				t.Fatalf("rejected payload still returned %d findings", len(payload.Findings))
			}
		})
	}
}

func TestValidatePayloadReturnsEveryViolation(t *testing.T) {
	raw := `{"verdict":"pass","findings":[
		{"file":"a.go","line":0,"severity":"blocker","category":"bug","title":"t"},
		{"file":"b.go","line":"2","severity":"high","category":"style","title":""}
	]}`
	_, violations := ValidatePayload([]byte(raw))
	want := []string{
		`field "verdict": is not an allowed field`,
		`field "findings[0].line": must be >= 1`,
		`field "findings[0].severity": must be one of`,
		`field "findings[1].line": must be integer, got string`,
		`field "findings[1].category": must be one of`,
		`field "findings[1].title": must not be empty`,
	}
	joined := strings.Join(errorStrings(violations), "\n")
	for _, w := range want {
		if !strings.Contains(joined, w) {
			t.Errorf("violations missing %q; got:\n%s", w, joined)
		}
	}
	if len(violations) < len(want) {
		t.Errorf("violations = %d, want at least %d", len(violations), len(want))
	}
}

func TestValidatePayloadRejectsTooManyFindings(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"findings":[`)
	for i := 0; i < MaxPayloadFindings+1; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"file":"a.go","line":2,"severity":"low","category":"bug","title":"t"}`)
	}
	b.WriteString(`]}`)
	_, violations := ValidatePayload([]byte(b.String()))
	if len(violations) == 0 {
		t.Fatal("accepted more findings than the contract allows")
	}
	if !strings.Contains(violations[0].Error(), "at most 8 items") {
		t.Fatalf("violations = %v", violations)
	}
}

func TestRepairPromptQuotesViolationsAndReply(t *testing.T) {
	raw := []byte(`{"findings":[{"file":"a.go","line":0,"severity":"high","category":"bug","title":"t"}]}`)
	_, violations := ValidatePayload(raw)
	system, user := RepairPrompt(raw, violations)
	if !strings.Contains(system, "Return ONLY a corrected JSON object") {
		t.Fatalf("system prompt = %q", system)
	}
	for _, want := range []string{
		`field "findings[0].line": must be >= 1`,
		"ekravo-data-",
		`"line":0`,
		"Return the corrected JSON object now.",
	} {
		if !strings.Contains(user, want) {
			t.Errorf("repair prompt missing %q:\n%s", want, user)
		}
	}
}

func TestRepairPromptBoundsTheViolationList(t *testing.T) {
	violations := make([]error, 0, 20)
	for i := 0; i < 20; i++ {
		violations = append(violations, fmt.Errorf("violation %d", i))
	}
	_, user := RepairPrompt([]byte(`{"findings":[]}`), violations)
	if !strings.Contains(user, "and 10 more") {
		t.Fatalf("violation list not bounded:\n%s", user)
	}
}

func TestSchemaErrorSummarisesViolations(t *testing.T) {
	raw := []byte(`{"findings":[{"file":"a.go","line":0,"severity":"high","category":"bug","title":"t"}]}`)
	_, violations := ValidatePayload(raw)
	err := &SchemaError{Attempts: 2, Violations: violations, Raw: raw}
	if !strings.Contains(err.Error(), "after 2 attempt(s)") {
		t.Fatalf("error = %q", err.Error())
	}
	if !strings.Contains(err.Error(), "findings[0].line") {
		t.Fatalf("error lost the path: %q", err.Error())
	}
	if got := err.ViolationStrings(); len(got) != len(violations) {
		t.Fatalf("ViolationStrings = %d, want %d", len(got), len(violations))
	}
}

// TestSchemaMatchesPayloadStruct is the drift guard: schema.json and the Go
// structs must describe the same object. A field, enum, or bound added to one
// and not the other fails here instead of silently rejecting real model output.
func TestSchemaMatchesPayloadStruct(t *testing.T) {
	root, err := loadFindingSchema()
	if err != nil {
		t.Fatalf("embedded schema: %v", err)
	}
	if root["type"] != "object" {
		t.Fatalf("root type = %v, want object", root["type"])
	}
	if additional, ok := root["additionalProperties"].(bool); !ok || additional {
		t.Fatalf("root additionalProperties = %v, want false", root["additionalProperties"])
	}
	if got := stringSet(root["required"]); !equalSets(got, []string{"findings"}) {
		t.Fatalf("root required = %v, want [findings]", got)
	}
	rootProps, _ := root["properties"].(map[string]any)
	if got := keySet(rootProps); !equalSets(got, []string{"findings"}) {
		t.Fatalf("root properties = %v, want [findings]", got)
	}

	findingsProp, _ := rootProps["findings"].(map[string]any)
	if findingsProp["type"] != "array" {
		t.Fatalf("findings type = %v, want array", findingsProp["type"])
	}
	if got := intValue(findingsProp["maxItems"]); got != MaxPayloadFindings {
		t.Fatalf("findings maxItems = %d, want %d", got, MaxPayloadFindings)
	}
	items, _ := findingsProp["items"].(map[string]any)
	if items["$ref"] != "#/$defs/finding" {
		t.Fatalf("findings items $ref = %v, want #/$defs/finding", items["$ref"])
	}

	finding, err := schemaSection(root, findingDef)
	if err != nil {
		t.Fatalf("schemaSection: %v", err)
	}
	if additional, ok := finding["additionalProperties"].(bool); !ok || additional {
		t.Fatalf("finding additionalProperties = %v, want false", finding["additionalProperties"])
	}

	// Property names must match the struct's JSON tags exactly.
	wantFields := jsonFields(reflect.TypeOf(FindingPayload{}))
	props, _ := finding["properties"].(map[string]any)
	if got := keySet(props); !equalSets(got, wantFields) {
		t.Fatalf("finding properties = %v, want the FindingPayload JSON tags %v", got, wantFields)
	}

	// Required fields must be a subset of the properties and match the fields
	// the pipeline cannot work without.
	required := stringSet(finding["required"])
	if !equalSets(required, []string{"category", "file", "line", "severity", "title"}) {
		t.Fatalf("finding required = %v", required)
	}
	for _, field := range required {
		if _, ok := props[field]; !ok {
			t.Errorf("required field %q is not a declared property", field)
		}
	}

	// Enums must match the Go constants, so a new severity or category cannot be
	// accepted by the schema while the pipeline rejects it (or vice versa).
	severity, _ := props["severity"].(map[string]any)
	wantSeverity := []string{string(Critical), string(High), string(Medium), string(Low)}
	if got := stringSet(severity["enum"]); !equalSets(got, wantSeverity) {
		t.Fatalf("severity enum = %v, want %v", got, wantSeverity)
	}
	category, _ := props["category"].(map[string]any)
	if got := stringSet(category["enum"]); !equalSets(got, Categories) {
		t.Fatalf("category enum = %v, want %v", got, Categories)
	}

	// Bounds must match the exported constants the docs and prompt quote.
	bounds := map[string]struct {
		key  string
		want int
	}{
		"file":   {"maxLength", MaxFileRunes},
		"title":  {"maxLength", MaxTitleRunes},
		"detail": {"maxLength", MaxDetailRunes},
		"fix":    {"maxLength", MaxFixRunes},
	}
	for field, bound := range bounds {
		node, _ := props[field].(map[string]any)
		if got := intValue(node[bound.key]); got != bound.want {
			t.Errorf("%s %s = %d, want %d", field, bound.key, got, bound.want)
		}
	}
	line, _ := props["line"].(map[string]any)
	if got := intValue(line["minimum"]); got != 1 {
		t.Errorf("line minimum = %d, want 1", got)
	}
	confidence, _ := props["confidence"].(map[string]any)
	if got := intValue(confidence["minimum"]); got != 0 {
		t.Errorf("confidence minimum = %d, want 0", got)
	}
	if got := intValue(confidence["maximum"]); got != 1 {
		t.Errorf("confidence maximum = %d, want 1", got)
	}

	// The compact contract echoed on a repair call must quote the same enum sets.
	for _, s := range append(wantSeverity, Categories...) {
		if !strings.Contains(payloadSchemaContract, s) {
			t.Errorf("repair contract does not mention %q", s)
		}
	}
}

// jsonFields lists the JSON names a struct type declares.
func jsonFields(t reflect.Type) []string {
	out := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("json")
		name := strings.Split(tag, ",")[0]
		if name == "" || name == "-" {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// keySet lists the keys of a decoded JSON object.
func keySet(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// stringSet lists the strings of a decoded JSON array.
func stringSet(v any) []string {
	items, _ := v.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// equalSets reports whether two sorted string slices hold the same values.
func equalSets(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	x := append([]string(nil), a...)
	y := append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// TestPayloadSchemaDocumentIsDraft202012 keeps the embedded document honest
// about being a real JSON Schema, not a private convention.
func TestPayloadSchemaDocumentIsDraft202012(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(payloadSchemaJSON, &doc); err != nil {
		t.Fatalf("embedded schema is not JSON: %v", err)
	}
	if doc["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("$schema = %v", doc["$schema"])
	}
	if _, ok := doc["$defs"].(map[string]any); !ok {
		t.Fatalf("$defs missing: %v", doc["$defs"])
	}
}
