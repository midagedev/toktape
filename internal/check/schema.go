package check

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

// The JSON Schema a json_schema assertion checks. It is the subset a case
// set needs to say what shape an answer has: types, required and additional
// properties, const, enum and items. A keyword outside schemaKeywords is
// refused when the set loads, never ignored — a rule that silently checked
// less than it states is the failure this file exists to prevent.

// schemaKeywords is every keyword matchSchema checks, and the two
// annotations a schema may carry without saying anything to check.
var schemaKeywords = map[string]bool{
	"type":                 true,
	"const":                true,
	"enum":                 true,
	"properties":           true,
	"required":             true,
	"additionalProperties": true,
	"items":                true,
	"title":                true,
	"description":          true,
}

// checkedKeywords are the ones that make a schema check something.
var checkedKeywords = []string{"type", "const", "enum", "properties", "required", "additionalProperties", "items"}

// schemaTypes are the type names matchSchema knows.
var schemaTypes = []string{"object", "array", "string", "number", "integer", "boolean", "null"}

// checkSchema walks a schema and refuses what matchSchema would not check,
// and a schema that would check nothing. path names the place, for the error.
func checkSchema(schema any, path string) error {
	where := "the schema"
	if path != "" {
		where = path
	}
	obj, ok := schema.(map[string]any)
	if !ok {
		return fmt.Errorf("%s: a schema is a JSON object", where)
	}
	for k := range obj {
		if !schemaKeywords[k] {
			return fmt.Errorf("%s: keyword %q is not one toktape checks (%s); drop it, or teach internal/check to check it",
				where, k, strings.Join(slices.Sorted(maps.Keys(schemaKeywords)), ", "))
		}
	}
	if !slices.ContainsFunc(checkedKeywords, func(k string) bool { _, has := obj[k]; return has }) {
		return fmt.Errorf("%s: none of %s, so nothing is checked", where, strings.Join(checkedKeywords, ", "))
	}
	if types, ok := obj["type"]; ok {
		names := typeList(types)
		if len(names) == 0 {
			return fmt.Errorf("%s: type is a name or an array of names", where)
		}
		for _, t := range names {
			if !slices.Contains(schemaTypes, t) {
				return fmt.Errorf("%s: type %q: use %s", where, t, strings.Join(schemaTypes, ", "))
			}
		}
	}
	if props, ok := obj["properties"].(map[string]any); ok {
		for _, name := range slices.Sorted(maps.Keys(props)) {
			if err := checkSchema(props[name], where+"."+name); err != nil {
				return err
			}
		}
	} else if _, has := obj["properties"]; has {
		return fmt.Errorf("%s: properties is an object of schemas", where)
	}
	if items, ok := obj["items"]; ok && !isBool(items) {
		if err := checkSchema(items, where+"[]"); err != nil {
			return err
		}
	}
	if extra, ok := obj["additionalProperties"]; ok && !isBool(extra) {
		if err := checkSchema(extra, where+".<other>"); err != nil {
			return err
		}
	}
	if req, ok := obj["required"].([]any); ok {
		for _, r := range req {
			if s, ok := r.(string); !ok || s == "" {
				return fmt.Errorf("%s: required holds the names of properties", where)
			}
		}
	} else if _, has := obj["required"]; has {
		return fmt.Errorf("%s: required is an array of property names", where)
	}
	if e, ok := obj["enum"].([]any); ok {
		if len(e) == 0 {
			return fmt.Errorf("%s: enum is empty", where)
		}
	} else if _, has := obj["enum"]; has {
		return fmt.Errorf("%s: enum is an array", where)
	}
	return nil
}

// matchSchema reports the first place v does not satisfy schema, or nil.
// The error names the place in the reply: "the reply.population_millions:
// want a number, got a string".
func matchSchema(schema any, v any, path string) error {
	s, ok := schema.(map[string]any)
	if !ok {
		return nil
	}
	if types, ok := s["type"]; ok {
		names := typeList(types)
		if !hasType(names, v) {
			return fmt.Errorf("%s: want %s, got %s", at(path), wantTypes(names), kindOf(v))
		}
	}
	if c, ok := s["const"]; ok && !jsonEqual(c, v) {
		return fmt.Errorf("%s: want %s, got %s", at(path), marshal(c), marshal(v))
	}
	if e, ok := s["enum"].([]any); ok && !oneOf(e, v) {
		return fmt.Errorf("%s: want one of %s, got %s", at(path), marshal(e), marshal(v))
	}
	if obj, isObj := v.(map[string]any); isObj {
		if req, ok := s["required"].([]any); ok {
			for _, r := range req {
				name, _ := r.(string)
				if _, has := obj[name]; !has {
					return fmt.Errorf("%s: no %q, which is required", at(path), name)
				}
			}
		}
		props, _ := s["properties"].(map[string]any)
		for name, val := range obj {
			if p, ok := props[name].(map[string]any); ok {
				if err := matchSchema(p, val, path+"."+name); err != nil {
					return err
				}
				continue
			}
			switch extra := s["additionalProperties"].(type) {
			case bool:
				if !extra {
					return fmt.Errorf("%s: %q is not in the schema", at(path), name)
				}
			case map[string]any:
				if err := matchSchema(extra, val, path+"."+name); err != nil {
					return err
				}
			}
		}
	}
	if arr, ok := v.([]any); ok {
		if items, ok := s["items"].(map[string]any); ok {
			for i, e := range arr {
				if err := matchSchema(items, e, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// hasType reports whether v is one of the named types.
func hasType(types []string, v any) bool {
	for _, t := range types {
		switch t {
		case "object":
			if _, ok := v.(map[string]any); ok {
				return true
			}
		case "array":
			if _, ok := v.([]any); ok {
				return true
			}
		case "string":
			if _, ok := v.(string); ok {
				return true
			}
		case "boolean":
			if _, ok := v.(bool); ok {
				return true
			}
		case "null":
			if v == nil {
				return true
			}
		case "number", "integer":
			n, ok := v.(json.Number)
			if !ok {
				continue
			}
			if t == "number" {
				return true
			}
			f, err := n.Float64()
			return err == nil && f == math.Trunc(f)
		}
	}
	return false
}

func oneOf(list []any, v any) bool {
	for _, e := range list {
		if jsonEqual(e, v) {
			return true
		}
	}
	return false
}

// typeList reads a schema's type: one name or an array of them.
func typeList(types any) []string {
	switch t := types.(type) {
	case string:
		return []string{t}
	case []any:
		var out []string
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func wantTypes(types []string) string {
	if len(types) == 1 {
		return article(types[0])
	}
	return "one of " + strings.Join(types, ", ")
}

func article(word string) string {
	if strings.ContainsRune("aeiou", rune(word[0])) {
		return "an " + word
	}
	return "a " + word
}

// kindOf is what a value is, in the words a schema's types use.
func kindOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "a boolean"
	case string:
		return "a string"
	case json.Number:
		return "a number"
	case []any:
		return "an array"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("%T", v)
}

// at names a place in the reply: the whole of it, or one member of it.
func at(path string) string {
	if path == "" {
		return "the reply"
	}
	return "the reply" + path
}

func isBool(v any) bool {
	_, ok := v.(bool)
	return ok
}
