package engine

// Stop classification: every terminal status maps to a stable stop_class and a retryable flag, so a
// host does not have to re-derive them. This table is the single source; docs/contract.md section 3
// mirrors it and TestStopClassTable pins every status.
//
// retryable means "the same task, unchanged, may succeed on another attempt" (limits, provider or
// model hiccups, interruption). It is false for success, deterministic failures (policy, config,
// auth, capability refusal) and a model escalation that needs a human decision.

// Stop classes (stable enum; additions are additive, renames are breaking).
const (
	StopClassSuccess         = "success"
	StopClassMaxTurns        = "max_turns"
	StopClassMaxTokens       = "max_tokens"
	StopClassBudget          = "budget"
	StopClassTimeout         = "timeout"
	StopClassInterrupted     = "interrupted"
	StopClassEmptyResponse   = "empty_response"
	StopClassProviderError   = "provider_error"
	StopClassPaused          = "paused"
	StopClassLoop            = "loop"
	StopClassToolErrors      = "tool_errors"
	StopClassOutputSchema    = "output_schema"
	StopClassConstraint      = "constraint"
	StopClassPolicyViolation = "policy_violation"
	StopClassEscalation      = "escalation"
	StopClassConfigError     = "config_error"
	StopClassHarnessError    = "harness_error"
	StopClassUnknown         = "unknown"
)

const (
	deadlineReason            = "deadline"
	budgetExhaustedStatusName = "budget_exhausted"
)

type stopInfo struct {
	class     string
	retryable bool
}

var stopTable = map[string]stopInfo{
	"success":               {StopClassSuccess, false},
	"max_turns_exhausted":   {StopClassMaxTurns, true},
	"max_tokens":            {StopClassMaxTokens, true},
	"budget_exhausted":      {StopClassBudget, true}, // token budget, tool-call cap; wall deadline refines to timeout
	"interrupted":           {StopClassInterrupted, true},
	"empty_response":        {StopClassEmptyResponse, true},
	"provider_error":        {StopClassProviderError, true},
	"model_stop_error":      {StopClassProviderError, true},
	"unknown_stop_reason":   {StopClassProviderError, true},
	"paused":                {StopClassPaused, true},
	"repeated_call":         {StopClassLoop, true},
	"tool_error_strikes":    {StopClassToolErrors, true},
	"output_schema_invalid": {StopClassOutputSchema, true},
	"constraint_failure":    {StopClassConstraint, false}, // the task needs a refused capability: deterministic
	"policy_violation":      {StopClassPolicyViolation, false},
	"escalation_required":   {StopClassEscalation, false}, // needs a human decision
	"auth_error":            {StopClassConfigError, false},
	"model_not_found":       {StopClassConfigError, false},
	"harness_error":         {StopClassHarnessError, false}, // usage/config/spec error
	"prefix_violation":      {StopClassHarnessError, false},
}

// StopStatuses lists every status in the table (used by docs and tests).
func StopStatuses() []string {
	out := make([]string, 0, len(stopTable))
	for s := range stopTable {
		out = append(out, s)
	}
	return out
}

// Classify returns the stop_class and retryable flag for a terminal status. reason is the optional
// run reason (the trace `done.reason`): a budget_exhausted run that hit the wall-clock deadline
// reports stop_class "timeout". Unknown statuses map to ("unknown", false).
func Classify(status, reason string) (stopClass string, retryable bool) {
	info, ok := stopTable[status]
	if !ok {
		return StopClassUnknown, false
	}
	if status == budgetExhaustedStatusName && reason == deadlineReason {
		return StopClassTimeout, true
	}
	return info.class, info.retryable
}
