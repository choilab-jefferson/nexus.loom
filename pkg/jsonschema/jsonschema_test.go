package jsonschema

import (
	"strings"
	"testing"
)

func mustCompile(t *testing.T, schema string) *Schema {
	t.Helper()
	s, err := Compile([]byte(schema))
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return s
}

func TestCompileRejectsUnsupported(t *testing.T) {
	for _, tc := range []struct{ schema, want string }{
		{`{"$ref":"#/x"}`, `unsupported JSON Schema keyword "$ref"`},
		{`{"oneOf":[{}]}`, `"oneOf"`},
		{`{"type":"string","pattern":"^a"}`, `"pattern"`},
		{`{"properties":{"a":{"format":"date"}}}`, `#/properties/a/format`},
		{`{"type":"strng"}`, `unknown type`},
		{`{"additionalProperties":{"type":"string"}}`, `boolean`},
		{`{"items":[{"type":"string"}]}`, `single schema`},
		{`{"minLength":-1}`, `non-negative`},
		{`{"required":"a"}`, `array of strings`},
		{`[]`, `must be an object`},
		{`{`, `not valid JSON`},
	} {
		_, err := Compile([]byte(tc.schema))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Compile(%s) err = %v, want containing %q", tc.schema, err, tc.want)
		}
	}
}

func TestCompileAcceptsAnnotations(t *testing.T) {
	mustCompile(t, `{"$schema":"https://json-schema.org/draft/2020-12/schema","title":"t","description":"d","default":1,"examples":[1],"type":"object"}`)
}

func TestValidate(t *testing.T) {
	schema := `{
	  "type":"object",
	  "required":["name","score"],
	  "additionalProperties":false,
	  "properties":{
	    "name":{"type":"string","minLength":1,"maxLength":5},
	    "score":{"type":"number","minimum":0,"maximum":10},
	    "n":{"type":"integer"},
	    "kind":{"enum":["a","b",3]},
	    "tags":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":2},
	    "flag":{"type":["boolean","null"]},
	    "c":{"const":{"x":[1,2]}}
	  }}`
	s := mustCompile(t, schema)
	for _, tc := range []struct {
		name, doc, want string // want "" = valid
	}{
		{"ok", `{"name":"abc","score":7.5}`, ""},
		{"ok-full", `{"name":"abc","score":10,"n":3,"kind":3,"tags":["x"],"flag":null,"c":{"x":[1,2.0]}}`, ""},
		{"integer-float", `{"name":"a","score":1,"n":2.0}`, ""},
		{"not-json", `nope`, "not valid JSON"},
		{"trailing", `{"name":"a","score":1} {}`, "not valid JSON"},
		{"wrong-root", `[1]`, "$: expected type object, got array"},
		{"missing", `{"name":"a"}`, `missing required property "score"`},
		{"extra", `{"name":"a","score":1,"zzz":1}`, `unexpected property "zzz"`},
		{"type", `{"name":1,"score":1}`, "$.name: expected type string, got integer"},
		{"minlen", `{"name":"","score":1}`, "minLength"},
		{"maxlen", `{"name":"abcdef","score":1}`, "maxLength"},
		{"max", `{"name":"a","score":11}`, "above maximum"},
		{"min", `{"name":"a","score":-1}`, "below minimum"},
		{"int", `{"name":"a","score":1,"n":1.5}`, "expected type integer, got number"},
		{"enum", `{"name":"a","score":1,"kind":"z"}`, "enum"},
		{"items", `{"name":"a","score":1,"tags":["x",2]}`, "$.tags[1]: expected type string"},
		{"minitems", `{"name":"a","score":1,"tags":[]}`, "minItems"},
		{"maxitems", `{"name":"a","score":1,"tags":["a","b","c"]}`, "maxItems"},
		{"union", `{"name":"a","score":1,"flag":"x"}`, "boolean or null"},
		{"const", `{"name":"a","score":1,"c":{"x":[1]}}`, "const"},
	} {
		err := s.Validate([]byte(tc.doc))
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v, want containing %q", tc.name, err, tc.want)
		}
	}
}

func TestValidateCapsReported(t *testing.T) {
	s := mustCompile(t, `{"type":"array","items":{"type":"string"}}`)
	err := s.Validate([]byte(`[1,2,3,4,5,6,7,8]`))
	if err == nil || !strings.Contains(err.Error(), "(+3 more)") {
		t.Fatalf("err = %v", err)
	}
}

func TestEmptySchemaAcceptsAnything(t *testing.T) {
	s := mustCompile(t, `{}`)
	if err := s.Validate([]byte(`{"a":[1,"x",null]}`)); err != nil {
		t.Fatal(err)
	}
}
