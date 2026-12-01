// Package jsonschema is a minimal, stdlib-only JSON Schema validator for loom's
// --output-schema feature.
//
// Supported keywords (anything else is rejected by Compile, never ignored):
//
//	type                  "object" "array" "string" "number" "integer" "boolean" "null", or an array of them
//	properties            map of sub-schemas
//	required              array of property names
//	additionalProperties  boolean only (false rejects unlisted properties)
//	items                 a single sub-schema applied to every array element
//	enum, const          deep-equal match
//	minLength, maxLength  string length in Unicode code points
//	minimum, maximum      numbers
//	minItems, maxItems    array length
//
// Annotation keywords are accepted and ignored: $schema, $id, $comment, title,
// description, default, examples. There are no $ref, combinators (allOf/anyOf/oneOf/not),
// pattern or format.
package jsonschema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MaxReported caps how many violations an error message lists.
const MaxReported = 5

var annotations = map[string]bool{
	"$schema": true, "$id": true, "$comment": true, "title": true,
	"description": true, "default": true, "examples": true,
}

var typeNames = map[string]bool{
	"object": true, "array": true, "string": true, "number": true,
	"integer": true, "boolean": true, "null": true,
}

// Schema is a compiled schema.
type Schema struct {
	types    []string
	props    map[string]*Schema
	required []string
	noExtra  bool
	items    *Schema
	enum     []any
	hasEnum  bool
	konst    any
	hasConst bool

	minLen, maxLen     *int
	minItems, maxItems *int
	min, max           *float64
}

// Compile parses and checks a schema document. Unsupported keywords are an error.
func Compile(raw []byte) (*Schema, error) {
	v, err := decode(raw)
	if err != nil {
		return nil, fmt.Errorf("schema is not valid JSON: %w", err)
	}
	return compile(v, "#")
}

func decode(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("unexpected data after the JSON value")
	}
	return v, nil
}

func compile(node any, path string) (*Schema, error) {
	obj, ok := node.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: schema must be an object", path)
	}
	s := &Schema{}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := obj[k]
		at := path + "/" + k
		switch k {
		case "type":
			switch t := v.(type) {
			case string:
				s.types = []string{t}
			case []any:
				for _, e := range t {
					name, ok := e.(string)
					if !ok {
						return nil, fmt.Errorf("%s: type entries must be strings", at)
					}
					s.types = append(s.types, name)
				}
				if len(s.types) == 0 {
					return nil, fmt.Errorf("%s: type array must not be empty", at)
				}
			default:
				return nil, fmt.Errorf("%s: type must be a string or an array of strings", at)
			}
			for _, name := range s.types {
				if !typeNames[name] {
					return nil, fmt.Errorf("%s: unknown type %q", at, name)
				}
			}
		case "properties":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s: properties must be an object", at)
			}
			s.props = make(map[string]*Schema, len(m))
			for name, sub := range m {
				c, err := compile(sub, at+"/"+name)
				if err != nil {
					return nil, err
				}
				s.props[name] = c
			}
		case "required":
			arr, ok := v.([]any)
			if !ok {
				return nil, fmt.Errorf("%s: required must be an array of strings", at)
			}
			for _, e := range arr {
				name, ok := e.(string)
				if !ok {
					return nil, fmt.Errorf("%s: required entries must be strings", at)
				}
				s.required = append(s.required, name)
			}
		case "additionalProperties":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%s: only a boolean additionalProperties is supported", at)
			}
			s.noExtra = !b
		case "items":
			if _, ok := v.(map[string]any); !ok {
				return nil, fmt.Errorf("%s: items must be a single schema object (tuple form is unsupported)", at)
			}
			c, err := compile(v, at)
			if err != nil {
				return nil, err
			}
			s.items = c
		case "enum":
			arr, ok := v.([]any)
			if !ok || len(arr) == 0 {
				return nil, fmt.Errorf("%s: enum must be a non-empty array", at)
			}
			s.enum, s.hasEnum = arr, true
		case "const":
			s.konst, s.hasConst = v, true
		case "minLength", "maxLength", "minItems", "maxItems":
			n, err := nonNegInt(v)
			if err != nil {
				return nil, fmt.Errorf("%s: %v", at, err)
			}
			switch k {
			case "minLength":
				s.minLen = &n
			case "maxLength":
				s.maxLen = &n
			case "minItems":
				s.minItems = &n
			case "maxItems":
				s.maxItems = &n
			}
		case "minimum", "maximum":
			n, ok := v.(json.Number)
			if !ok {
				return nil, fmt.Errorf("%s: must be a number", at)
			}
			f, err := n.Float64()
			if err != nil {
				return nil, fmt.Errorf("%s: must be a number", at)
			}
			if k == "minimum" {
				s.min = &f
			} else {
				s.max = &f
			}
		default:
			if annotations[k] {
				continue
			}
			return nil, fmt.Errorf("%s: unsupported JSON Schema keyword %q (supported: type, properties, required, additionalProperties:false, items, enum, const, minLength, maxLength, minimum, maximum, minItems, maxItems)", at, k)
		}
	}
	return s, nil
}

func nonNegInt(v any) (int, error) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, fmt.Errorf("must be a non-negative integer")
	}
	i, err := strconv.Atoi(n.String())
	if err != nil || i < 0 {
		return 0, fmt.Errorf("must be a non-negative integer")
	}
	return i, nil
}

// Validate parses doc as exactly one JSON value and checks it against the schema.
// The error lists up to MaxReported violations as "$.path: message".
func (s *Schema) Validate(doc []byte) error {
	v, err := decode(doc)
	if err != nil {
		return fmt.Errorf("not valid JSON: %v", err)
	}
	var errs []string
	s.check(v, "$", &errs)
	if len(errs) == 0 {
		return nil
	}
	more := ""
	if len(errs) > MaxReported {
		more = fmt.Sprintf(" (+%d more)", len(errs)-MaxReported)
		errs = errs[:MaxReported]
	}
	return fmt.Errorf("%s%s", strings.Join(errs, "; "), more)
}

func (s *Schema) check(v any, path string, errs *[]string) {
	add := func(format string, a ...any) {
		*errs = append(*errs, path+": "+fmt.Sprintf(format, a...))
	}
	if len(s.types) > 0 {
		ok := false
		for _, t := range s.types {
			if isType(v, t) {
				ok = true
				break
			}
		}
		if !ok {
			add("expected type %s, got %s", strings.Join(s.types, " or "), typeOf(v))
			return
		}
	}
	if s.hasEnum {
		found := false
		for _, e := range s.enum {
			if equal(e, v) {
				found = true
				break
			}
		}
		if !found {
			add("value is not one of the allowed enum values")
		}
	}
	if s.hasConst && !equal(s.konst, v) {
		add("value does not equal the required const")
	}
	switch x := v.(type) {
	case string:
		n := utf8.RuneCountInString(x)
		if s.minLen != nil && n < *s.minLen {
			add("string length %d is below minLength %d", n, *s.minLen)
		}
		if s.maxLen != nil && n > *s.maxLen {
			add("string length %d is above maxLength %d", n, *s.maxLen)
		}
	case json.Number:
		f, _ := x.Float64()
		if s.min != nil && f < *s.min {
			add("%s is below minimum %v", x, *s.min)
		}
		if s.max != nil && f > *s.max {
			add("%s is above maximum %v", x, *s.max)
		}
	case []any:
		if s.minItems != nil && len(x) < *s.minItems {
			add("array has %d items, minItems is %d", len(x), *s.minItems)
		}
		if s.maxItems != nil && len(x) > *s.maxItems {
			add("array has %d items, maxItems is %d", len(x), *s.maxItems)
		}
		if s.items != nil {
			for i, e := range x {
				s.items.check(e, fmt.Sprintf("%s[%d]", path, i), errs)
			}
		}
	case map[string]any:
		for _, r := range s.required {
			if _, ok := x[r]; !ok {
				add("missing required property %q", r)
			}
		}
		names := make([]string, 0, len(x))
		for k := range x {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			sub, known := s.props[k]
			if !known {
				if s.noExtra {
					add("unexpected property %q", k)
				}
				continue
			}
			sub.check(x[k], path+"."+k, errs)
		}
	}
}

func typeOf(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case json.Number:
		if isInt(x) {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	default:
		return "object"
	}
}

func isType(v any, t string) bool {
	switch t {
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		return ok && isInt(n)
	}
	return typeOf(v) == t
}

func isInt(n json.Number) bool {
	if _, err := strconv.ParseInt(n.String(), 10, 64); err == nil {
		return true
	}
	f, err := n.Float64()
	return err == nil && !math.IsInf(f, 0) && f == math.Trunc(f)
}

func equal(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		fx, e1 := x.Float64()
		fy, e2 := y.Float64()
		return e1 == nil && e2 == nil && fx == fy
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !equal(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, xv := range x {
			yv, ok := y[k]
			if !ok || !equal(xv, yv) {
				return false
			}
		}
		return true
	default:
		return a == b
	}
}
