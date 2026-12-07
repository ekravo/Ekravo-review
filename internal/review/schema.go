package review

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// payloadSchemaJSON is the embedded JSON Schema every model reply must satisfy.
// It is a real schema document so the contract is inspectable, while
// validateSchemaValue implements the small subset of JSON Schema it uses:
// type, required, properties, additionalProperties, enum, minimum, maximum,
// minLength, maxLength, maxItems, items, and local $ref into $defs. Keeping the
// validator in-tree avoids pulling a schema dependency into the review path.
//
// The document describes the whole review payload, and the finding object lives
// in $defs.finding so the lenient envelope parser (ParseFindings) and the strict
// payload validator (ValidatePayload) share one definition.
//
//go:embed schema.json
var payloadSchemaJSON []byte

var (
	payloadSchemaOnce sync.Once
	payloadSchemaRoot map[string]any
	payloadSchemaErr  error
)

// findingDef is the $defs key holding the finding object schema.
const findingDef = "finding"

// loadFindingSchema decodes the embedded schema once. A malformed embedded
// schema is a programming error, so callers surface it as an error rather than
// silently accepting unchecked model output.
func loadFindingSchema() (map[string]any, error) {
	payloadSchemaOnce.Do(func() {
		payloadSchemaErr = json.Unmarshal(payloadSchemaJSON, &payloadSchemaRoot)
	})
	return payloadSchemaRoot, payloadSchemaErr
}

// schemaSection resolves a named $defs entry from the root document. A missing
// definition is a schema bug, not a model failure, so it is reported as an
// error instead of rejecting the payload.
func schemaSection(root map[string]any, name string) (map[string]any, error) {
	defs, _ := root["$defs"].(map[string]any)
	section, ok := defs[name].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("embedded schema has no $defs.%s object", name)
	}
	return section, nil
}

// validateFindingObject checks one normalized finding map against the embedded
// schema. It returns the first violation with a field path, so a dropped
// finding always has a human-readable reason.
func validateFindingObject(m map[string]any) error {
	root, err := loadFindingSchema()
	if err != nil {
		return fmt.Errorf("load finding schema: %w", err)
	}
	section, err := schemaSection(root, findingDef)
	if err != nil {
		return err
	}
	violations := validateSchemaValue(section, root, m, "")
	if len(violations) == 0 {
		return nil
	}
	return errors.New(violations[0])
}

// validateSchemaValue implements the subset of JSON Schema the payload schema
// uses and returns every violation it finds, each carrying a JSON path. Required
// fields and unknown keys are checked before properties, and property keys are
// visited in sorted order, so the violation list is deterministic.
func validateSchemaValue(schema, root map[string]any, value any, path string) []string {
	if ref, ok := schema["$ref"].(string); ok {
		target, err := resolveSchemaRef(root, ref)
		if err != nil {
			// A broken $ref is a schema bug. Do not reject model output because
			// the validator cannot read its own document.
			return nil
		}
		return validateSchemaValue(target, root, value, path)
	}

	var out []string
	if want, ok := schema["type"].(string); ok {
		if msg := checkSchemaType(want, value, path); msg != "" {
			// A type mismatch makes every other keyword meaningless.
			return append(out, msg)
		}
	}
	if enum, ok := schema["enum"].([]any); ok {
		if msg := checkSchemaEnum(enum, value, path); msg != "" {
			out = append(out, msg)
		}
	}

	switch v := value.(type) {
	case map[string]any:
		out = append(out, validateSchemaObject(schema, root, v, path)...)
	case []any:
		if max, ok := schema["maxItems"].(float64); ok && float64(len(v)) > max {
			out = append(out, schemaFieldError(path, "", fmt.Sprintf("must have at most %s items", formatSchemaNumber(max))))
		}
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range v {
				out = append(out, validateSchemaValue(items, root, item, fmt.Sprintf("%s[%d]", path, i))...)
			}
		}
	}

	if s, ok := value.(string); ok {
		runes := utf8.RuneCountInString(s)
		if min, ok := schema["minLength"].(float64); ok && float64(runes) < min {
			out = append(out, schemaFieldError(path, "", "must not be empty"))
		}
		if max, ok := schema["maxLength"].(float64); ok && float64(runes) > max {
			out = append(out, schemaFieldError(path, "", fmt.Sprintf("must be at most %s characters", formatSchemaNumber(max))))
		}
	}
	if n, ok := value.(float64); ok {
		if min, ok := schema["minimum"].(float64); ok && n < min {
			out = append(out, schemaFieldError(path, "", fmt.Sprintf("must be >= %s", formatSchemaNumber(min))))
		}
		if max, ok := schema["maximum"].(float64); ok && n > max {
			out = append(out, schemaFieldError(path, "", fmt.Sprintf("must be <= %s", formatSchemaNumber(max))))
		}
	}
	return out
}

// validateSchemaObject checks the object keywords of one schema node: required
// fields, unknown keys when additionalProperties is false, then the declared
// properties in sorted order.
func validateSchemaObject(schema, root map[string]any, v map[string]any, path string) []string {
	var out []string

	if required, ok := schema["required"].([]any); ok {
		names := make([]string, 0, len(required))
		for _, raw := range required {
			if key, ok := raw.(string); ok && key != "" {
				names = append(names, key)
			}
		}
		sort.Strings(names)
		for _, key := range names {
			if _, present := v[key]; !present {
				out = append(out, schemaFieldError(path, key, "is required"))
			}
		}
	}

	properties, _ := schema["properties"].(map[string]any)
	if additional, declared := schema["additionalProperties"].(bool); declared && !additional {
		unknown := make([]string, 0, len(v))
		for key := range v {
			if _, known := properties[key]; !known {
				unknown = append(unknown, key)
			}
		}
		sort.Strings(unknown)
		for _, key := range unknown {
			out = append(out, schemaFieldError(path, key, "is not an allowed field"))
		}
	}

	keys := make([]string, 0, len(properties))
	for key := range properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		sub, ok := properties[key].(map[string]any)
		if !ok {
			continue
		}
		child, present := v[key]
		if !present {
			continue
		}
		out = append(out, validateSchemaValue(sub, root, child, schemaJoin(path, key))...)
	}
	return out
}

// resolveSchemaRef resolves a local reference of the form #/$defs/<name> or
// #/definitions/<name>. Remote references are rejected: the embedded document
// must be self-contained, since validation never touches the network.
func resolveSchemaRef(root map[string]any, ref string) (map[string]any, error) {
	const defsPrefix = "#/$defs/"
	const legacyPrefix = "#/definitions/"
	var name string
	switch {
	case strings.HasPrefix(ref, defsPrefix):
		name = strings.TrimPrefix(ref, defsPrefix)
	case strings.HasPrefix(ref, legacyPrefix):
		name = strings.TrimPrefix(ref, legacyPrefix)
	default:
		return nil, fmt.Errorf("unsupported schema reference %q", ref)
	}
	if name == "" || strings.Contains(name, "/") {
		return nil, fmt.Errorf("unsupported schema reference %q", ref)
	}
	return schemaSection(root, name)
}

func checkSchemaType(want string, value any, path string) string {
	ok := false
	switch want {
	case "object":
		_, ok = value.(map[string]any)
	case "array":
		_, ok = value.([]any)
	case "string":
		_, ok = value.(string)
	case "boolean":
		_, ok = value.(bool)
	case "integer":
		n, isNumber := value.(float64)
		ok = isNumber && !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n
	case "number":
		_, ok = value.(float64)
	default:
		// An unknown type keyword is a schema bug; do not reject model output
		// because the validator does not understand its own document.
		return ""
	}
	if !ok {
		return schemaFieldError(path, "", fmt.Sprintf("must be %s, got %s", want, schemaTypeName(value)))
	}
	return ""
}

func checkSchemaEnum(enum []any, value any, path string) string {
	for _, candidate := range enum {
		if reflect.DeepEqual(candidate, value) {
			return ""
		}
	}
	allowed := make([]string, 0, len(enum))
	for _, candidate := range enum {
		allowed = append(allowed, fmt.Sprint(candidate))
	}
	return schemaFieldError(path, "", "must be one of "+strings.Join(allowed, ", "))
}

func schemaFieldError(path, key, message string) string {
	name := schemaJoin(path, key)
	if name == "" {
		return fmt.Sprintf("finding %s", message)
	}
	return fmt.Sprintf("field %q: %s", name, message)
}

func schemaJoin(path, key string) string {
	switch {
	case path == "":
		return key
	case key == "":
		return path
	default:
		return path + "." + key
	}
}

func schemaTypeName(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64:
		return "number"
	default:
		return fmt.Sprintf("%T", value)
	}
}

func formatSchemaNumber(n float64) string {
	if math.Trunc(n) == n {
		return fmt.Sprintf("%.0f", n)
	}
	return fmt.Sprintf("%g", n)
}
