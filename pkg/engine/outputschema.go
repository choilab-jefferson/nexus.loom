package engine

import (
	"fmt"
	"strings"

	"github.com/choilab-jefferson/nexus.loom/pkg/jsonschema"
)

// DefaultOutputSchemaRetries is how many corrective retries a failing final answer gets
// (constraints.output_schema_retries overrides; 0 = fail on the first invalid answer).
const DefaultOutputSchemaRetries = 2

// outputChecker validates the final answer against constraints.output_schema.
type outputChecker struct {
	schema  *jsonschema.Schema
	raw     string
	retries int
	failed  int // invalid answers so far
}

// newOutputChecker returns nil (no error) when no schema is configured.
func newOutputChecker(c TaskConstraints) (*outputChecker, error) {
	raw := strings.TrimSpace(string(c.OutputSchema))
	if raw == "" || raw == "null" {
		return nil, nil
	}
	s, err := jsonschema.Compile([]byte(raw))
	if err != nil {
		return nil, fmt.Errorf("constraints.output_schema: %w", err)
	}
	retries := DefaultOutputSchemaRetries
	if c.OutputSchemaRetries != nil {
		retries = *c.OutputSchemaRetries
	}
	if retries < 0 {
		retries = 0
	}
	return &outputChecker{schema: s, raw: raw, retries: retries}, nil
}

// promptNote is appended to the first user message so the model knows the required shape.
func (oc *outputChecker) promptNote() string {
	return "\n\nYour final answer must be a single JSON document valid against this JSON Schema, with no prose and no code fence:\n" + oc.raw
}

// check validates content. It returns the JSON text to publish and an empty error on success.
func (oc *outputChecker) check(content string) (string, error) {
	doc := extractJSON(content)
	if err := oc.schema.Validate([]byte(doc)); err != nil {
		oc.failed++
		return "", err
	}
	return doc, nil
}

// exhausted reports whether the retry budget is spent after the latest failure.
func (oc *outputChecker) exhausted() bool { return oc.failed > oc.retries }

func (oc *outputChecker) attempt() int { return oc.failed + 1 }

func retryNotice(err error) string {
	return fmt.Sprintf("[loom: your final answer failed validation against the required JSON Schema: %v. Reply again with only the corrected JSON document.]", err)
}

// extractJSON trims the answer and unwraps one surrounding ``` code fence.
func extractJSON(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") && strings.HasSuffix(s, "```") && len(s) >= 6 {
		inner := s[3 : len(s)-3]
		if i := strings.IndexByte(inner, '\n'); i >= 0 {
			inner = inner[i+1:] // drop the info string line (``` or ```json)
		}
		return strings.TrimSpace(inner)
	}
	return s
}
