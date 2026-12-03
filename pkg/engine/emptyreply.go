package engine

// DefaultEmptyReplyNudges is how many times a response with no native tool calls and empty
// content is bounced back to the model before the run ends with status empty_response
// (constraints.max_empty_reply_nudges overrides; 0 = end on the first empty reply).
const DefaultEmptyReplyNudges = 2

// emptyReplyPlaceholder stands in for the empty assistant turn so providers do not reject it.
const emptyReplyPlaceholder = "[empty reply]"

const emptyReplyNotice = "[loom: your last reply was empty: it had no text and no tool call, so nothing was done. " +
	"Call a tool through the tool-calling interface to continue, or reply with your final answer as text.]"

const emptyReplyEndMessage = "[loom: the model returned an empty reply (no text, no tool call) and did not recover; " +
	"for a thinking model raise --max-output-tokens or LOOM_MAX_OUTPUT_TOKENS, or turn thinking off]"

// emptyReplyEvent builds the trace event for one nudge.
func emptyReplyEvent(turn, nudge, limit int) map[string]any {
	return map[string]any{"t": "empty_reply", "turn": turn, "nudge": nudge, "limit": limit}
}
