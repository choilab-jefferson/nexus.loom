package engine

import "fmt"

// DefaultOutputTruncations is how many truncated responses (stop reason max_tokens) a run
// recovers from before it ends with status max_tokens (constraints.max_output_truncations
// overrides; 0 = end on the first truncation).
const DefaultOutputTruncations = 2

// truncatedPlaceholder stands in for an empty truncated reply so providers do not reject an
// empty assistant turn.
const truncatedPlaceholder = "[response truncated]"

// truncationNotice tells the model its reply was cut off and that nothing in it was executed.
func truncationNotice(maxOutput int) string {
	return fmt.Sprintf("[loom: your last response was cut off at %d output tokens (max_output_tokens), "+
		"so any tool call in it was NOT executed. Write large files in parts: write_file a short skeleton, "+
		"then add the rest with edit_file; or make smaller edits.]", maxOutput)
}

// outputTruncatedEvent builds the trace event for one recovery.
func outputTruncatedEvent(turn, count, limit, maxOutput int) map[string]any {
	return map[string]any{"t": "output_truncated", "turn": turn, "count": count, "limit": limit, "max_output_tokens": maxOutput}
}
