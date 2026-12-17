package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// TestVerifiedModelsFeedMatchesSchema validates the committed
// catalog/dist/verified-models.json against schemas/verified-models-v1.schema.json
// (the subset of JSON Schema that file uses) and keeps the schema's serving
// enums in step with the generator's.
func TestVerifiedModelsFeedMatchesSchema(t *testing.T) {
	root, err := findRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	readJSON(t, filepath.Join(root, "schemas", "verified-models-v1.schema.json"), &schema)
	var feed any
	readJSON(t, filepath.Join(root, "catalog", "dist", "verified-models.json"), &feed)
	if errs := validateSubset(schema, schema, feed, "$"); len(errs) != 0 {
		t.Fatalf("verified-models.json does not match its schema:\n%s", strings.Join(errs, "\n"))
	}

	// A broken entry must fail, so the checker is not vacuous.
	bad := map[string]any{"schema_version": "malibu.verified-models.v1", "comment": "", "models": []any{
		map[string]any{"serving": map[string]any{"quantization": "fp6", "precision_source": "measured", "base_checkpoint": "x"}},
	}}
	if errs := validateSubset(schema, schema, bad, "$"); len(errs) < 3 {
		t.Fatalf("schema checker missed errors: %v", errs)
	}

	serving := schema["$defs"].(map[string]any)["serving"].(map[string]any)["properties"].(map[string]any)
	want := []string{"mixed", "unknown"}
	for q := range servingQuantizations {
		want = append(want, q)
	}
	sort.Strings(want)
	got := toStrings(serving["quantization"].(map[string]any)["enum"])
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("schema serving.quantization enum %v, generator accepts %v", got, want)
	}
}

func readJSON(t *testing.T, p string, v any) {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s: %v", p, err)
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

func jsonType(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case float64:
		if x == float64(int64(x)) {
			return "integer"
		}
		return "number"
	}
	return "unknown"
}

// validateSubset checks $ref, const, enum, type, required, properties,
// additionalProperties (false or a schema), items, minItems and uniqueItems.
func validateSubset(root, s map[string]any, v any, path string) []string {
	if ref, ok := s["$ref"].(string); ok {
		node := any(root)
		for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			node = node.(map[string]any)[part]
		}
		return validateSubset(root, node.(map[string]any), v, path)
	}
	var errs []string
	if c, ok := s["const"]; ok && !reflect.DeepEqual(c, v) {
		errs = append(errs, fmt.Sprintf("%s: want %v", path, c))
	}
	if e, ok := s["enum"].([]any); ok {
		found := false
		for _, x := range e {
			found = found || reflect.DeepEqual(x, v)
		}
		if !found {
			errs = append(errs, fmt.Sprintf("%s: %v not in enum", path, v))
		}
	}
	if ty, ok := s["type"]; ok {
		types := []string{}
		if str, ok := ty.(string); ok {
			types = append(types, str)
		} else {
			types = toStrings(ty)
		}
		jt, match := jsonType(v), false
		for _, x := range types {
			match = match || x == jt || (x == "number" && jt == "integer")
		}
		if !match {
			return append(errs, fmt.Sprintf("%s: type %s, want %v", path, jt, types))
		}
	}
	if obj, ok := v.(map[string]any); ok {
		props, _ := s["properties"].(map[string]any)
		if req, ok := s["required"].([]any); ok {
			for _, k := range req {
				if _, ok := obj[k.(string)]; !ok {
					errs = append(errs, fmt.Sprintf("%s: missing %s", path, k))
				}
			}
		}
		for k, val := range obj {
			if ps, ok := props[k].(map[string]any); ok {
				errs = append(errs, validateSubset(root, ps, val, path+"."+k)...)
			} else if ap, ok := s["additionalProperties"]; ok {
				if ap == false {
					errs = append(errs, fmt.Sprintf("%s: unexpected key %s", path, k))
				} else if aps, ok := ap.(map[string]any); ok {
					errs = append(errs, validateSubset(root, aps, val, path+"."+k)...)
				}
			}
		}
	}
	if arr, ok := v.([]any); ok {
		if n, ok := s["minItems"].(float64); ok && len(arr) < int(n) {
			errs = append(errs, fmt.Sprintf("%s: fewer than %v items", path, n))
		}
		if s["uniqueItems"] == true {
			seen := map[string]bool{}
			for _, x := range arr {
				key := fmt.Sprint(x)
				if seen[key] {
					errs = append(errs, fmt.Sprintf("%s: duplicate %v", path, x))
				}
				seen[key] = true
			}
		}
		if is, ok := s["items"].(map[string]any); ok {
			for i, x := range arr {
				errs = append(errs, validateSubset(root, is, x, fmt.Sprintf("%s[%d]", path, i))...)
			}
		}
	}
	return errs
}
