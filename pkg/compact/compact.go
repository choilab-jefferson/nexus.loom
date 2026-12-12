package compact

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// PrefixHeader holds the immutable run prefix (Invariant I2).
type PrefixHeader struct {
	SystemPrompt    string `json:"system_prompt"`
	ToolSchemasJSON string `json:"tool_schemas_json"`
	RepoSummary     string `json:"repo_summary"`
}

// RenderSystemBlock renders the canonical system string sent on the wire. Tool schemas are
// NOT embedded: providers send them once via their native tools field (see WireHash).
func (p PrefixHeader) RenderSystemBlock() string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(p.SystemPrompt))
	if strings.TrimSpace(p.RepoSummary) != "" {
		b.WriteString("\n\n--- REPO SUMMARY ---\n")
		b.WriteString(strings.TrimSpace(p.RepoSummary))
	}
	return b.String()
}

// WireHash is the SHA-256 hex digest of the exact bytes a provider puts on the wire for the
// frozen prefix: the rendered system block and the tools JSON, each sent once.
func WireHash(systemBlock, toolsJSON string) string {
	sum := sha256.Sum256([]byte("system:" + systemBlock + "\x00tools:" + strings.TrimSpace(toolsJSON)))
	return hex.EncodeToString(sum[:])
}

// PrefixHash computes the hash of the wire prefix (Invariant I2).
func (p PrefixHeader) PrefixHash() string {
	return WireHash(p.RenderSystemBlock(), p.ToolSchemasJSON)
}

// ToolCall represents a structured model tool invocation.
type ToolCall struct {
	ID               string         `json:"id"`
	Name             string         `json:"name"`
	Arguments        map[string]any `json:"arguments"`
	ThoughtSignature string         `json:"thought_signature,omitempty"`
}

// Message represents a single turn entry in the conversation history.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	Name       string     `json:"name,omitempty"`
	ToolName   string     `json:"tool_name,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`

	// Reasoning is the thinking text a local thinking model returned with this assistant
	// message (OpenAI-compatible reasoning_content). Providers that support it resend it on
	// later turns; compaction drops it before folding any tool result.
	Reasoning string `json:"reasoning,omitempty"`

	// Elided marks a tool message whose content was replaced by an elision or fold
	// placeholder. Tracked by flag, never by content prefix, so tool output that happens
	// to start with a placeholder prefix is still reduced.
	Elided bool `json:"elided,omitempty"`

	// Summary marks the engine-written rolling summary of folded tool results (--compaction
	// summarize). Tracked by flag, never by content prefix, so a seed, steer or tool output
	// that starts with the summary header is never taken for the summary.
	Summary bool `json:"summary,omitempty"`
}

// CompactionStats reports token usage before and after pre-send compaction (Invariant I3).
type CompactionStats struct {
	Compacted   bool `json:"compacted"`
	FoldedCount int  `json:"folded_count"`
	// ReasoningDropped counts assistant messages whose Reasoning was dropped (before folding).
	ReasoningDropped int    `json:"reasoning_dropped,omitempty"`
	TokensBefore     int    `json:"tokens_before"`
	TokensAfter      int    `json:"tokens_after"`
	PrefixHash       string `json:"prefix_hash"`
}

// EstimateTokens returns a deterministic token estimate: max(1, len(s)/4).
func EstimateTokens(s string) int {
	n := len(s) / 4
	if n < 1 {
		return 1
	}
	return n
}

// EstimateMessageTokens estimates tokens for a single Message including any tool calls.
func EstimateMessageTokens(m Message) int {
	total := EstimateTokens(m.Role) + EstimateTokens(m.Content)
	if m.Reasoning != "" {
		total += EstimateTokens(m.Reasoning)
	}
	if len(m.ToolCalls) > 0 {
		raw, _ := json.Marshal(m.ToolCalls)
		total += EstimateTokens(string(raw))
	}
	return total
}

// EstimateTotalTokens computes total estimated tokens for prefix + message history.
func EstimateTotalTokens(prefix PrefixHeader, msgs []Message) int {
	total := EstimateTokens(prefix.RenderSystemBlock()) + EstimateTokens(prefix.ToolSchemasJSON)
	for _, m := range msgs {
		total += EstimateMessageTokens(m)
	}
	return total
}

// DefaultTargetFraction is the low watermark, as a fraction of MaxContextTokens, that a
// compaction folds down to when CompactionOptions.TargetTokens is 0. Compaction still
// triggers at MaxContextTokens; folding past the trigger gives the following turns headroom
// so one compaction buys several turns instead of one (hysteresis).
const DefaultTargetFraction = 0.8

// TargetTokensFor returns the fold target for a max: DefaultTargetFraction of max, at
// least 1 for a positive max.
func TargetTokensFor(max int) int {
	if max <= 0 {
		return 0
	}
	t := int(float64(max) * DefaultTargetFraction)
	if t < 1 {
		t = 1
	}
	return t
}

// CompactionOptions configures CompactMessagesWithOptions.
type CompactionOptions struct {
	// MaxContextTokens is the trigger: compaction runs when the context exceeds it.
	MaxContextTokens int
	// TargetTokens is the low watermark folding stops at once triggered. 0 means
	// TargetTokensFor(MaxContextTokens); a value above MaxContextTokens is clamped to it.
	// Ignored by Force, which folds every eligible message.
	TargetTokens     int
	KeepRecentMsgs   int
	KeepRecentTokens int
	CurrentTokens    int
	Force            bool
}

// EffectiveTarget returns the fold target after defaulting and clamping.
func (o CompactionOptions) EffectiveTarget() int {
	if o.MaxContextTokens <= 0 {
		return 0
	}
	t := o.TargetTokens
	if t <= 0 {
		t = TargetTokensFor(o.MaxContextTokens)
	}
	if t > o.MaxContextTokens {
		t = o.MaxContextTokens
	}
	return t
}

// CompactMessages enforces Invariant I3 (Prefix-Preserving Pre-Send Compaction).
// When total estimated tokens exceed maxContextTokens, older `tool` messages outside the
// last keepRecent messages are deterministically folded into a compact summary stub while
// preserving PrefixHeader and the initial user task prompt untouched.
func CompactMessages(prefix PrefixHeader, msgs []Message, maxContextTokens int, keepRecent int) ([]Message, CompactionStats) {
	return CompactMessagesWithOptions(prefix, msgs, CompactionOptions{
		MaxContextTokens: maxContextTokens,
		KeepRecentMsgs:   keepRecent,
	})
}

// CompactMessagesWithOptions is CompactMessages with optional provider-reported token
// count (CurrentTokens), token-sized recent window (KeepRecentTokens), and Force (for
// overflow recovery).
func CompactMessagesWithOptions(prefix PrefixHeader, msgs []Message, opts CompactionOptions) ([]Message, CompactionStats) {
	keepRecent := opts.KeepRecentMsgs
	if keepRecent < 0 {
		keepRecent = 0
	}
	pHash := prefix.PrefixHash()
	estBefore := EstimateTotalTokens(prefix, msgs)
	effectiveBefore := estBefore
	if opts.CurrentTokens > effectiveBefore {
		effectiveBefore = opts.CurrentTokens
	}

	out := make([]Message, len(msgs))
	for i := range msgs {
		out[i] = msgs[i]
		if len(msgs[i].ToolCalls) > 0 {
			tc := make([]ToolCall, len(msgs[i].ToolCalls))
			copy(tc, msgs[i].ToolCalls)
			out[i].ToolCalls = tc
		}
	}

	stats := CompactionStats{
		Compacted:    false,
		FoldedCount:  0,
		TokensBefore: effectiveBefore,
		TokensAfter:  effectiveBefore,
		PrefixHash:   pHash,
	}

	if !opts.Force && (opts.MaxContextTokens <= 0 || effectiveBefore <= opts.MaxContextTokens) {
		return out, stats
	}

	cutoff := len(out) - keepRecent
	if opts.KeepRecentTokens > 0 {
		recentTok := 0
		cutoff = len(out)
		for i := len(out) - 1; i >= 1; i-- {
			recentTok += EstimateMessageTokens(out[i])
			cutoff = i
			if recentTok >= opts.KeepRecentTokens {
				break
			}
		}
	}
	if cutoff < 0 {
		cutoff = 0
	}

	scale := 1.0
	if estBefore > 0 && effectiveBefore > estBefore {
		scale = float64(effectiveBefore) / float64(estBefore)
	}
	scaledTotal := func(cur []Message) int {
		est := EstimateTotalTokens(prefix, cur)
		if scale <= 1.0 {
			return est
		}
		return int(float64(est)*scale + 0.5)
	}

	target := opts.EffectiveTarget()
	// Old reasoning goes first: it is the model's own scratch text, cheaper to lose than any
	// tool result. Oldest first, outside the recent window, stopping at the target like folding.
	dropReasoning := func(limit int) {
		for i := 0; i < limit; i++ {
			if !opts.Force && target > 0 && scaledTotal(out) <= target {
				break
			}
			if out[i].Role != "assistant" || out[i].Reasoning == "" {
				continue
			}
			out[i].Reasoning = ""
			stats.Compacted = true
			stats.ReasoningDropped++
		}
	}
	dropReasoning(cutoff)
	foldRange := func(limit int) {
		for i := 0; i < limit; i++ {
			if !opts.Force && target > 0 && scaledTotal(out) <= target {
				break
			}
			// Never mutate initial user prompt or non-tool messages.
			if out[i].Role != "tool" {
				continue
			}
			if out[i].Elided {
				continue
			}
			out[i].Content = foldToolContent(i+1, out[i].Content)
			out[i].Elided = true
			stats.Compacted = true
			stats.FoldedCount++
		}
	}

	foldRange(cutoff)
	if opts.Force && stats.FoldedCount == 0 && cutoff < len(out)-1 {
		dropReasoning(len(out) - 1)
		foldRange(len(out) - 1)
	}
	// Last resort before over-budget: reasoning inside the recent window, the latest turn
	// included. One thinking turn can fill most of the budget by itself (Qwen3.8-27B: 25k
	// reasoning tokens against a 28k budget), and losing scratch text beats ending the run.
	if target > 0 && scaledTotal(out) > target {
		dropReasoning(len(out))
	}

	stats.TokensAfter = scaledTotal(out)
	return out, stats
}

func foldToolContent(turn int, content string) string {
	sum := sha256.Sum256([]byte(content))
	shortHash := hex.EncodeToString(sum[:8])
	lines := strings.Count(content, "\n") + 1
	preview := extractSalientPreview(content, 160)
	return fmt.Sprintf("[loom:folded turn=%d sha256=%s bytes=%d lines=%d preview=%q]",
		turn, shortHash, len(content), lines, preview)
}

// extractSalientPreview preserves error/failure lines from test/linter outputs
// before falling back to the head of the content.
func extractSalientPreview(content string, maxLen int) string {
	var salient []string
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		upper := strings.ToUpper(trimmed)
		if strings.Contains(upper, "FAIL") ||
			strings.Contains(upper, "ERROR") ||
			strings.Contains(upper, "PANIC") ||
			strings.Contains(upper, "ASSERTIONERROR") {
			salient = append(salient, trimmed)
		}
	}
	var candidate string
	if len(salient) > 0 {
		candidate = strings.Join(salient, " | ")
	} else {
		candidate = strings.Join(strings.Fields(content), " ")
	}
	if len(candidate) > maxLen {
		return candidate[:maxLen] + "..."
	}
	return candidate
}

const (
	elidedPrefix     = "[loom:elided "
	elidedMaxLines   = 3
	elidedLineBytes  = 160
	elidedTotalBytes = 400
)

// ElideOldToolResults keeps the last keep tool messages verbatim and replaces the
// content of every older tool message with "[loom:elided bytes=N lines=M]" plus its
// first non-empty lines. Tool-call pairing is untouched: only Content changes. Messages already
// flagged Elided (elided or folded) and keep <= 0 are left alone. It returns a copy and the
// number of messages elided by this call.
func ElideOldToolResults(msgs []Message, keep int) ([]Message, int) {
	if keep <= 0 {
		return msgs, 0
	}
	var toolIdx []int
	for i, m := range msgs {
		if m.Role == "tool" {
			toolIdx = append(toolIdx, i)
		}
	}
	if len(toolIdx) <= keep {
		return msgs, 0
	}
	out := make([]Message, len(msgs))
	copy(out, msgs)
	n := 0
	for _, i := range toolIdx[:len(toolIdx)-keep] {
		if out[i].Elided {
			continue
		}
		out[i].Content = elideContent(out[i].Content)
		out[i].Elided = true
		n++
	}
	return out, n
}

func elideContent(content string) string {
	var lines []string
	total := 0
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(line) > elidedLineBytes {
			line = cutUTF8(line, elidedLineBytes) + "..."
		}
		if total+len(line) > elidedTotalBytes {
			break
		}
		lines = append(lines, line)
		total += len(line)
		if len(lines) == elidedMaxLines {
			break
		}
	}
	head := fmt.Sprintf("%sbytes=%d lines=%d]", elidedPrefix, len(content), strings.Count(content, "\n")+1)
	if len(lines) == 0 {
		return head
	}
	return head + "\n" + strings.Join(lines, "\n")
}

// cutUTF8 returns at most max bytes of s without splitting a rune.
func cutUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}
