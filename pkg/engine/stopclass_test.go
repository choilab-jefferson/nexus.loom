package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

// TestStopClassTable pins the status -> (stop_class, retryable) table of docs/contract.md section 3.
func TestStopClassTable(t *testing.T) {
	cases := []struct {
		status, reason, class string
		retryable             bool
	}{
		{"success", "", "success", false},
		{"max_turns_exhausted", "", "max_turns", true},
		{"max_tokens", "", "max_tokens", true},
		{"budget_exhausted", "max_total_tokens", "budget", true},
		{"budget_exhausted", "max_tool_calls_per_turn", "budget", true},
		{"budget_exhausted", "deadline", "timeout", true},
		{"interrupted", "signal", "interrupted", true},
		{"empty_response", "", "empty_response", true},
		{"provider_error", "", "provider_error", true},
		{"model_stop_error", "", "provider_error", true},
		{"unknown_stop_reason", "", "provider_error", true},
		{"paused", "", "paused", true},
		{"repeated_call", "repeated_call", "loop", true},
		{"tool_error_strikes", "", "tool_errors", true},
		{"output_schema_invalid", "", "output_schema", true},
		{"constraint_failure", "constraint_failure", "constraint", false},
		{"policy_violation", "", "policy_violation", false},
		{"escalation_required", "", "escalation", false},
		{"auth_error", "", "config_error", false},
		{"model_not_found", "model_not_found", "config_error", false},
		{"harness_error", "", "harness_error", false},
		{"prefix_violation", "", "harness_error", false},
		{"never_heard_of_it", "", "unknown", false},
	}
	seen := map[string]bool{}
	for _, c := range cases {
		class, retry := Classify(c.status, c.reason)
		if class != c.class || retry != c.retryable {
			t.Errorf("Classify(%q,%q) = (%q,%v), want (%q,%v)", c.status, c.reason, class, retry, c.class, c.retryable)
		}
		seen[c.status] = true
	}
	var missing []string
	for _, s := range StopStatuses() {
		if !seen[s] {
			missing = append(missing, s)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("statuses in table but not covered by the test: %v", missing)
	}
}

// TestStopClassOnResultAndTrace: RunTask stamps both fields on the result JSON and the trace done event.
func TestStopClassOnResultAndTrace(t *testing.T) {
	spec := noTruncRecovery()
	spec.Instruction = "x"
	var buf bytes.Buffer
	res := RunTask(context.Background(), spec, policy.DefaultPolicyConfig(t.TempDir()),
		providers.NewScriptedMockProvider(providers.Response{Content: "cut off", RawStopReason: "max_tokens"}), trace.NewWriter(&buf))
	if res.Status != "max_tokens" || res.StopClass != "max_tokens" || !res.Retryable {
		t.Fatalf("result = %s/%s/%v", res.Status, res.StopClass, res.Retryable)
	}
	raw, _ := json.Marshal(res)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["stop_class"] != "max_tokens" || m["retryable"] != true {
		t.Fatalf("result JSON lacks fields: %s", raw)
	}
	var done map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var ev map[string]any
		if json.Unmarshal([]byte(l), &ev) == nil && ev["t"] == "done" {
			done = ev
		}
	}
	if done == nil || done["stop_class"] != "max_tokens" || done["retryable"] != true {
		t.Fatalf("done event lacks fields: %v", done)
	}
}

// TestStopClassSuccessAndEscalation: success and escalation are not retryable, on result and payload.
func TestStopClassSuccessAndEscalation(t *testing.T) {
	ok := runOnce(t, TaskSpec{}, providers.Response{Content: "done", RawStopReason: "stop"})
	if ok.StopClass != "success" || ok.Retryable {
		t.Fatalf("success = %s/%v", ok.StopClass, ok.Retryable)
	}
	esc := runOnce(t, TaskSpec{}, providers.Response{RawStopReason: "stop", ToolCalls: []compact.ToolCall{
		{ID: "e", Name: "escalate", Arguments: map[string]any{"reason": "r", "minimal_context": "c"}}}})
	if esc.StopClass != "escalation" || esc.Retryable || esc.Escalation == nil ||
		esc.Escalation.StopClass != "escalation" || esc.Escalation.Retryable {
		t.Fatalf("escalation = %+v", esc)
	}
}
