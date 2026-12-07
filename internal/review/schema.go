package review

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// findingSchemaJSON is the embedded JSON Schema every parsed finding must
// satisfy. It is a real schema document so the contract is inspectable, while
// validateSchema implements the small subset of JSON Schema it uses. Keeping
// the validator in-tree avoids pulling a heavy schema dependency into the
// review path.
//
//go:embed schema.json
var findingSchemaJSON []byte

var (
	findingSchemaOnce sync.Once
	findingSchemaRoot map[string]any
	findingSchemaErr  error
)

// loadFindingSchema decodes the embedded schema once. A malformed embedded
// schema is a programming error, so ParseFindings surfaces it as an error
// rather than silently accepting unchecked model output.
func loadFindingSchema() (map[string]any, error) {
	findingSchemaOnce.Do(func() {
		findingSchemaErr = json.Unmarshal(findingSchemaJSON, &findingSchemaRoot)
	})
	return findingSchemaRoot, findingSchemaErr
}

// validateFindingObject checks one normalized finding map against the embedded
// schema. It returns the first violation with a field path, so a dropped
// finding always has a human-readable reason.
func validateFindingObject(m map[string]any) error {
	schema, err := loadFindingSchema()
	if err != nil {
		return fmt.Errorf("load finding schema: %w", err)
	}
	return validateSchemaValue(schema, m, "")
}

// validateSchemaValue implements the subset of JSON Schema the finding schema
// uses. Required fields are checked before properties and property keys are
// visited in sorted order, so the reported reason is deterministic.
func validateSchemaValue(schema map[string]any, value any, path string) error {
	if want, ok := schema["type"].(string); ok {
		if err := checkSchemaType(want, value, path); err != nil {
			return err
		}
	}
	if enum, ok := schema["enum"].([]any); ok {
		if err := checkSchemaEnum(enum, value, path); err != nil {
			return err
		}
	}

	switch v := value.(type) {
	case map[string]any:
		if required, ok := schema["required"].([]any); ok {
			for _, raw := range required {
				key, _ := raw.(string)
				if key == "" {
					continue
				}
				if _, present := v[key]; !present {
					return schemaFieldError(path, key, "is required")
				}
			}
		}
		properties, _ := schema["properties"].(map[string]any)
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
			if err := validateSchemaValue(sub, child, schemaJoin(path, key)); err != nil {
				return err
			}
		}
	case []any:
		if items, ok := schema["items"].(map[string]any); ok {
			for i, item := range v {
				if err := validateSchemaValue(items, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	}

	if s, ok := value.(string); ok {
		if min, ok := schema["minLength"].(float64); ok && float64(utf8.RuneCountInString(s)) < min {
			return schemaFieldError(path, "", "must not be empty")
		}
	}
	if n, ok := value.(float64); ok {
		if min, ok := schema["minimum"].(float64); ok && n < min {
			return schemaFieldError(path, "", fmt.Sprintf("must be >= %s", formatSchemaNumber(min)))
		}
		if max, ok := schema["maximum"].(float64); ok && n > max {
			return schemaFieldError(path, "", fmt.Sprintf("must be <= %s", formatSchemaNumber(max)))
		}
	}
	return nil
}

func checkSchemaType(want string, value any, path string) error {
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
		// An unknown type keyword is a schema bug; do not reject findings
		// because the validator does not understand its own document.
		return nil
	}
	if !ok {
		return schemaFieldError(path, "", fmt.Sprintf("must be %s, got %s", want, schemaTypeName(value)))
	}
	return nil
}

func checkSchemaEnum(enum []any, value any, path string) error {
	for _, candidate := range enum {
		if reflect.DeepEqual(candidate, value) {
			return nil
		}
	}
	allowed := make([]string, 0, len(enum))
	for _, candidate := range enum {
		allowed = append(allowed, fmt.Sprint(candidate))
	}
	return schemaFieldError(path, "", "must be one of "+strings.Join(allowed, ", "))
}

func schemaFieldError(path, key, message string) error {
	name := schemaJoin(path, key)
	if name == "" {
		return fmt.Errorf("finding %s", message)
	}
	return fmt.Errorf("field %q: %s", name, message)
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
