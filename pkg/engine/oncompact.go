package engine

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/tools"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

// onCompactMaxBytes caps the stdout re-injected after a compaction.
const onCompactMaxBytes = 8 << 10

const onCompactHeader = "[loom: working memory after compaction]\n"

// reinjectAfterCompaction runs spec.OnCompactCmd through the run_command path (same
// allowlist and policy) and appends its capped stdout as one user message. Folding
// happens in place (there is no single summary message), so the end of msgs is
// "right after compaction". A refusal, timeout or non-zero exit injects nothing and
// never ends the run; it is only traced (exit_code -1 when the command did not run).
func reinjectAfterCompaction(ctx context.Context, spec TaskSpec, pol *policy.PolicyConfig, tw *trace.Writer, msgs []compact.Message, turn int) []compact.Message {
	argv := strings.Fields(spec.OnCompactCmd)
	if len(argv) == 0 {
		return msgs
	}
	res, err := tools.Execute(ctx, "run_command", map[string]any{"argv": argv}, pol)
	exit := -1
	if err == nil && !res.IsError && res.ExitCode != nil {
		exit = *res.ExitCode
	}
	out := ""
	if exit == 0 {
		out = capOnCompact(res.Output)
		msgs = appendPlain(msgs, compact.Message{Role: "user", Content: onCompactHeader + out})
	}
	_ = tw.Emit(map[string]any{
		"t":         "compaction_reinject",
		"turn":      turn,
		"bytes":     len(out),
		"exit_code": exit,
	})
	return msgs
}

// capOnCompact truncates s to onCompactMaxBytes on a rune boundary, with a marker.
func capOnCompact(s string) string {
	if len(s) <= onCompactMaxBytes {
		return s
	}
	n := onCompactMaxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + fmt.Sprintf("\n[loom:truncated %d bytes]", len(s)-n)
}
