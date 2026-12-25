package evaluator

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
)

// SchemaFromResponseFormat builds a SchemaSpec from an OpenAI response_format object.
func SchemaFromResponseFormat(rf *domain.ResponseFormat) *domain.SchemaSpec {
	if rf == nil {
		return nil
	}
	switch rf.Type {
	case "json_object":
		return &domain.SchemaSpec{EnforceJSON: true}
	case "json_schema":
		spec := &domain.SchemaSpec{
			EnforceJSON: true,
			Fields:      make(map[string]domain.SchemaFieldSpec),
		}
		if rf.JSONSchema == nil || rf.JSONSchema.Schema == nil {
			return spec
		}
		requiredSet := make(map[string]bool)
		if reqRaw, ok := rf.JSONSchema.Schema["required"].([]any); ok {
			for _, item := range reqRaw {
				if name, ok := item.(string); ok {
					requiredSet[name] = true
				}
			}
		}
		if props, ok := rf.JSONSchema.Schema["properties"].(map[string]any); ok {
			for fieldName, propRaw := range props {
				propMap, ok := propRaw.(map[string]any)
				if !ok {
					continue
				}
				fieldType, _ := propMap["type"].(string)
				var enumVals []string
				if enumRaw, ok := propMap["enum"].([]any); ok {
					for _, e := range enumRaw {
						if s, ok := e.(string); ok {
							enumVals = append(enumVals, s)
						}
					}
				}
				spec.Fields[fieldName] = domain.SchemaFieldSpec{
					Type:     fieldType,
					Required: requiredSet[fieldName],
					Enum:     enumVals,
				}
			}
		}
		return spec
	default:
		return nil
	}
}

// EffectiveSchema merges route-level schema rules with request-level response_format rules.
func EffectiveSchema(routeSchema *domain.SchemaSpec, rf *domain.ResponseFormat) *domain.SchemaSpec {
	reqSchema := SchemaFromResponseFormat(rf)
	if routeSchema == nil {
		return reqSchema
	}
	if reqSchema == nil {
		return routeSchema
	}
	merged := &domain.SchemaSpec{
		EnforceJSON: routeSchema.EnforceJSON || reqSchema.EnforceJSON,
		Fields:      make(map[string]domain.SchemaFieldSpec),
	}
	maps.Copy(merged.Fields, reqSchema.Fields)
	maps.Copy(merged.Fields, routeSchema.Fields)
	return merged
}

// ValidateSchema checks whether content conforms to the JSON object structure and field constraints.
func ValidateSchema(content string, spec *domain.SchemaSpec) domain.SchemaValidationResult {
	if spec == nil || (!spec.EnforceJSON && len(spec.Fields) == 0) {
		return domain.SchemaValidationResult{Checked: false, Valid: true}
	}

	obj, ok := parseJSONObject(content)
	if !ok {
		return domain.SchemaValidationResult{
			Checked:       true,
			Valid:         false,
			MalformedJSON: true,
		}
	}

	res := domain.SchemaValidationResult{
		Checked: true,
	}

	for fieldName, fieldSpec := range spec.Fields {
		val, exists := obj[fieldName]
		if !exists || val == nil {
			if fieldSpec.Required {
				res.MissingKeys = append(res.MissingKeys, fieldName)
			}
			continue
		}

		if fieldSpec.Type != "" && !matchesJSONType(val, fieldSpec.Type) {
			res.TypeMismatches = append(
				res.TypeMismatches,
				fmt.Sprintf("%s: expected %s, got %s", fieldName, fieldSpec.Type, describeJSONType(val)),
			)
			continue
		}

		if len(fieldSpec.Enum) > 0 {
			strVal, isStr := val.(string)
			if !isStr || !slices.Contains(fieldSpec.Enum, strVal) {
				res.EnumViolations = append(
					res.EnumViolations,
					fmt.Sprintf("%s: value %v not in allowed enum", fieldName, val),
				)
			}
		}
	}

	sort.Strings(res.MissingKeys)
	sort.Strings(res.TypeMismatches)
	sort.Strings(res.EnumViolations)

	res.Valid = !res.MalformedJSON &&
		len(res.MissingKeys) == 0 &&
		len(res.TypeMismatches) == 0 &&
		len(res.EnumViolations) == 0

	return res
}

// ComputeKeyParity computes the Jaccard similarity over flattened JSON object keys
// between primary and shadow outputs. Returns -1 if neither output is a JSON object.
func ComputeKeyParity(primaryContent, shadowContent string) float64 {
	pObj, pOK := parseJSONObject(primaryContent)
	sObj, sOK := parseJSONObject(shadowContent)
	if !pOK && !sOK {
		return -1
	}
	if pOK != sOK {
		return 0
	}

	pKeys := make(map[string]struct{})
	sKeys := make(map[string]struct{})
	collectJSONKeyPaths("", pObj, pKeys)
	collectJSONKeyPaths("", sObj, sKeys)

	if len(pKeys) == 0 && len(sKeys) == 0 {
		return 1.0
	}

	intersection := 0
	union := len(pKeys)
	for k := range sKeys {
		if _, exists := pKeys[k]; exists {
			intersection++
		} else {
			union++
		}
	}
	if union == 0 {
		return 1.0
	}
	return float64(intersection) / float64(union)
}

func collectJSONKeyPaths(prefix string, obj map[string]any, out map[string]struct{}) {
	for k, v := range obj {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		out[path] = struct{}{}
		if nested, ok := v.(map[string]any); ok {
			collectJSONKeyPaths(path, nested, out)
		}
	}
}

func parseJSONObject(raw string) (map[string]any, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed[0] != '{' {
		return nil, false
	}

	dec := json.NewDecoder(bytes.NewReader([]byte(trimmed)))
	dec.UseNumber()

	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, false
	}
	// Ensure there is no trailing garbage after the JSON object.
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		return nil, false
	}
	if obj == nil {
		return nil, false
	}
	return obj, true
}

func matchesJSONType(val any, expected string) bool {
	switch strings.ToLower(expected) {
	case "string":
		_, ok := val.(string)
		return ok
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "number":
		num, ok := val.(json.Number)
		if !ok {
			return false
		}
		_, err := num.Float64()
		return err == nil
	case "integer":
		num, ok := val.(json.Number)
		if !ok {
			return false
		}
		_, err := num.Int64()
		return err == nil
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	default:
		return true
	}
}

func describeJSONType(val any) string {
	switch v := val.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case json.Number:
		if _, err := v.Int64(); err == nil {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case nil:
		return "null"
	default:
		return fmt.Sprintf("%T", val)
	}
}
