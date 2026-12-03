package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/choilab-jefferson/nexus.loom/pkg/engine"
	"github.com/choilab-jefferson/nexus.loom/pkg/filebus"
	"github.com/choilab-jefferson/nexus.loom/pkg/jsonschema"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/tools"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

type multiStringFlag []string

func (m *multiStringFlag) String() string {
	return strings.Join(*m, ",")
}

func (m *multiStringFlag) Set(val string) error {
	*m = append(*m, val)
	return nil
}

func main() {
	os.Exit(runMain(os.Args[1:]))
}

const usageText = `loom - bounded single-agent coding harness

Usage:
  loom -p "<instruction>" [flags]     one-shot task
  loom run --task-file task.json      task from a JSON file
  loom resume <trace.jsonl>           resume an interrupted run
  loom -p "<next>" --context-in ctx.json --context-out ctx.json   continue a conversation (one call = one user turn; "-" = stdin/stdout)
  loom serve --bus-dir DIR --name ID [run flags]   loop mode: long-lived loom controlled over the nexus file bus (see README "Loop mode")
  loom capabilities --json            print tools/providers as JSON
  loom models --provider P [--json]   list model ids served to your key (network; opt-in)
  loom version

Core flags:
  -p string            task instruction
  --provider string    auto|ollama|openai|anthropic|gemini|google-agent-platform|typesafe|mock
                       (default auto: first of ANTHROPIC/GEMINI/OPENAI key found, else a running Ollama)
  --model string       model identifier
  --workspace dir      workspace root (default ".")
  --max-turns N        maximum agent turns (default 8)
  --output-schema PATH JSON Schema file; the final answer must validate (2 retries, then exit 1)
  --turn-warning W     warn W turns before --max-turns (default 5; 0 disables warn notice)
  --no-turn-notices    disable both warn and final-turn notices
  --allow-cmd "cmd.."  allowlisted command prefix (repeatable)
  --open-wrapper NAME  open one wrapper by exact name: make|npm|npx|uvx (repeatable; still needs
                       a matching --allow-cmd prefix; sh/bash/eval/sudo etc. never open; bad name exits 2)
  --allow-fetch HOST[,HOST]  enable the fetch_url tool for these exact hosts (host or host:port; https
                       GET only; refused under --phi; default off; bad entry exits 2)
  --tools a,b          expose only these built-in tools (repeatable; default all;
                       run_command is never exposed without an --allow-cmd)
  --read-glob G, --write-glob G  confine file tools to these workspace globs (repeatable;
                       default "**"); a miss is a path_not_allowed observation.
                       run_command children are NOT confined by these globs
  --max-disallowed-tool-requests N  end with status constraint_failure (exit 1) when one tool
                       is refused more than N times (not exposed / not allowlisted /
                       path_not_allowed); unset = no limit
  --max-consecutive-tool-errors N   end with tool_error_strikes (exit 1) after N consecutive
                       tool errors (0 = unlimited, default 0)
  --max-repeat-calls N end with repeated_call (exit 1) after N consecutive identical tool calls
                       (same tool and arguments, success or failure; warns at N-1; 0 = off, default 0; min 2)
  --max-total-tokens N, --deadline 90s, --max-tool-calls N   budgets (0 = unlimited)
  --max-output-tokens N per-response output cap (flag > spec > model-config > LOOM_MAX_OUTPUT_TOKENS > 8192; ollama: 32768)
  --compaction MODE    fold (default) or summarize: after folding, one extra model call summarizes the
                       folded span into one user message (counted in usage; failure falls back to fold)
  --max-context-tokens N  compaction threshold (flag > spec > context_window-reserve_tokens > LOOM_MAX_CONTEXT_TOKENS > 28000)
  --reserve-tokens N    headroom reserved for output + turn growth (flag > spec > model-config)
  --model-config F      JSON file of per-model budgets (or LOOM_MODEL_CONFIG)
  --max-cmd-timeout S   run_command timeout_s clamp: seconds or 10m (flag > spec > LOOM_MAX_CMD_TIMEOUT > 300)
  --pass-env NAME[,NAME|PREFIX*]  extra env for run_command children (repeatable; secret names only by exact match)
  --jobs-root DIR      store job_* state as nexus-lite job records under DIR (flag > NEXUS_LITE_JOBS_ROOT)
  --context-in F, --context-out F  continue from / write a loom.context.v1 file ("-" = stdin/stdout)
  --context-pack F     inject an IKB context-pack text file ("-" = stdin) into the cached prefix
  --on-compact-cmd "cmd.."  after each compaction, run this allowlisted command (like run_command) and
                       re-inject its stdout (capped at 8 KiB) as one user message
  --trace file         JSONL trace path
  --json               emit result as JSON
  --no-agents-md       do not load AGENTS.md into the prompt (or LOOM_NO_AGENTS_MD=1)

Keys: ANTHROPIC_API_KEY, OPENAI_API_KEY, GEMINI_API_KEY/GOOGLE_API_KEY, TYPESAFE_API_KEY.

Nexus integration (optional; not needed standalone):
  --phi                local-only (PHI) model confinement
  --token-file PATH    read provider keys from this KEY=VALUE file, behind the environment
                       (nothing else is read from disk; tools get tokens only via --pass-env)

Exit codes: 0 ok, 1 task failed, 2 harness/config error, 3 escalate, 4 budget, 130 interrupted.
`

func printUsage() { fmt.Fprint(os.Stderr, usageText) }

func runMain(args []string) int {
	if len(args) == 0 {
		printUsage()
		return policy.ExitHarnessErr
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "-help" || args[0] == "help" {
		printUsage()
		return policy.ExitOK
	}
	if len(args) > 0 {
		switch args[0] {
		case "capabilities":
			return runCapabilities(args[1:])
		case "models":
			return runModels(args[1:])
		case "run":
			return runSubcommand(args[1:])
		case "resume":
			return runResume(args[1:])
		case "serve":
			return runServe(args[1:])
		case "version", "--version":
			return runVersionCmd()
		}
	}
	return runPromptMode(args)
}

// budgetFlags registers the budget flags shared by run, prompt mode and resume.
type budgetFlags struct {
	maxTotalTokens    *int
	deadline          *time.Duration
	maxToolCalls      *int
	maxOutput         *optionalIntFlag
	maxContextTokens  *optionalIntFlag
	reserveTokens     *optionalIntFlag
	modelConfig       *string
	maxCmdTimeout     *int
	passEnv           *multiStringFlag
	jobsRoot          *string
	maxToolResult     *int
	keepToolResult    *int
	compaction        *string
	turnWarning       *optionalIntFlag
	noTurnNotices     *bool
	maxConsecToolErrs *optionalIntFlag
	maxRepeatCalls    *optionalIntFlag
	outputSchema      *string
	tokenFile         *string
}

func addBudgetFlags(fs *flag.FlagSet) budgetFlags {
	var passEnv multiStringFlag
	fs.Var(&passEnv, "pass-env", "extra env var(s) for run_command children: NAME[,NAME|PREFIX*] (repeatable; secrets only by exact name)")
	maxCmdTimeout := new(int)
	fs.Var((*secondsFlag)(maxCmdTimeout), "max-cmd-timeout", "upper clamp for run_command timeout_s: seconds (600) or duration (10m) (0 = spec, then LOOM_MAX_CMD_TIMEOUT, then 300)")
	maxOutput := &optionalIntFlag{}
	fs.Var(maxOutput, "max-output-tokens", "per-response output token cap (flag > spec > model-config > LOOM_MAX_OUTPUT_TOKENS > 8192; ollama: 32768)")
	maxContextTokens := &optionalIntFlag{}
	fs.Var(maxContextTokens, "max-context-tokens", "pre-send compaction token ceiling (flag > spec > model-config > LOOM_MAX_CONTEXT_TOKENS > 28000)")
	reserveTokens := &optionalIntFlag{}
	fs.Var(reserveTokens, "reserve-tokens", "headroom tokens reserved for response and turn growth (flag > spec > model-config)")
	turnWarning := &optionalIntFlag{}
	fs.Var(turnWarning, "turn-warning", "emit a notice W turns before --max-turns (default 5; 0 disables warn notice)")
	maxConsecToolErrs := &optionalIntFlag{}
	fs.Var(maxConsecToolErrs, "max-consecutive-tool-errors", "end with tool_error_strikes (exit 1) after N consecutive tool errors (0 = unlimited, default 0)")
	maxRepeatCalls := &optionalIntFlag{}
	fs.Var(maxRepeatCalls, "max-repeat-calls", "end with repeated_call (exit 1) after N consecutive identical tool calls, success or failure (0 = off, default 0)")
	return budgetFlags{
		maxCmdTimeout:     maxCmdTimeout,
		passEnv:           &passEnv,
		maxOutput:         maxOutput,
		maxContextTokens:  maxContextTokens,
		reserveTokens:     reserveTokens,
		modelConfig:       fs.String("model-config", "", "path to per-model budgets JSON file (fallback: LOOM_MODEL_CONFIG)"),
		maxTotalTokens:    fs.Int("max-total-tokens", 0, "cumulative prompt+completion token budget (0 = unlimited)"),
		deadline:          fs.Duration("deadline", 0, "wall-clock deadline for the run, e.g. 90s (0 = none)"),
		maxToolCalls:      fs.Int("max-tool-calls", 0, "reject a model turn returning more tool calls than this (0 = unlimited)"),
		jobsRoot:          fs.String("jobs-root", "", "store job_* state in the nexus-lite job-record layout under DIR (flag > NEXUS_LITE_JOBS_ROOT; default .loom/jobs in the workspace)"),
		maxToolResult:     fs.Int("max-tool-result-bytes", 0, "cap each tool result fed back to the model, bytes (0 = spec, then 4096; clamped to 256..262144)"),
		keepToolResult:    fs.Int("keep-tool-results", 0, "keep only the last K tool results verbatim, older ones become their first lines (0 = spec, then keep all)"),
		compaction:        fs.String("compaction", "", "what a threshold compaction does: fold (default; old tool results become stubs) or summarize (fold, plus one extra model call that summarizes the folded span; counted in usage; failure falls back to fold)"),
		turnWarning:       turnWarning,
		noTurnNotices:     fs.Bool("no-turn-notices", false, "disable turn-cap warning and final-turn notices"),
		maxConsecToolErrs: maxConsecToolErrs,
		maxRepeatCalls:    maxRepeatCalls,
		tokenFile:         fs.String("token-file", "", "KEY=VALUE file of provider keys, read behind the environment (the only file loom reads keys from; no implicit tokens.env)"),
		outputSchema:      fs.String("output-schema", "", "JSON Schema file: the final answer must validate (supported subset: docs/contract.md); invalid answers are fed back for up to 2 retries, then exit 1"),
	}
}

// applyTokenFile loads --token-file, if given. An unreadable file is a config error.
func (b budgetFlags) applyTokenFile() error {
	if b.tokenFile == nil || strings.TrimSpace(*b.tokenFile) == "" {
		return nil
	}
	return policy.LoadTokenFile(strings.TrimSpace(*b.tokenFile))
}

func (b budgetFlags) overrides() engine.BudgetOverrides {
	var ov engine.BudgetOverrides
	if b.maxContextTokens != nil && b.maxContextTokens.v != nil {
		ov.MaxContextTokens = b.maxContextTokens.v
	}
	if b.maxOutput != nil && b.maxOutput.v != nil {
		ov.MaxOutputTokens = b.maxOutput.v
	}
	if b.reserveTokens != nil && b.reserveTokens.v != nil {
		ov.ReserveTokens = b.reserveTokens.v
	}
	return ov
}

func (b budgetFlags) modelConfigPath() string {
	if b.modelConfig != nil {
		return *b.modelConfig
	}
	return ""
}

// apply overlays explicitly-set (non-zero) budget flags onto the task constraints.
func (b budgetFlags) apply(spec *engine.TaskSpec) {
	if *b.maxTotalTokens > 0 {
		spec.Constraints.MaxTotalTokens = *b.maxTotalTokens
	}
	if *b.deadline > 0 {
		spec.Constraints.DeadlineMs = int(b.deadline.Milliseconds())
	}
	if *b.maxToolCalls > 0 {
		spec.Constraints.MaxToolCallsPerTurn = *b.maxToolCalls
	}
	if *b.maxCmdTimeout > 0 {
		spec.Constraints.MaxCmdTimeoutSec = *b.maxCmdTimeout
	}
	if b.maxOutput != nil && b.maxOutput.v != nil && *b.maxOutput.v > 0 {
		spec.Constraints.MaxOutputTokens = *b.maxOutput.v
	}
	if b.maxContextTokens != nil && b.maxContextTokens.v != nil && *b.maxContextTokens.v > 0 {
		spec.MaxContextTokens = *b.maxContextTokens.v
	}
	if b.reserveTokens != nil && b.reserveTokens.v != nil && *b.reserveTokens.v > 0 {
		spec.ReserveTokens = *b.reserveTokens.v
	}
	if b.jobsRoot != nil && *b.jobsRoot != "" {
		spec.Constraints.JobsRoot = *b.jobsRoot
	}
	if *b.maxToolResult > 0 {
		spec.Constraints.MaxToolResultBytes = *b.maxToolResult
	}
	if *b.keepToolResult > 0 {
		spec.Constraints.KeepToolResults = *b.keepToolResult
	}
	if b.compaction != nil && *b.compaction != "" {
		spec.Constraints.Compaction = *b.compaction
	}
	if b.turnWarning != nil && b.turnWarning.v != nil {
		spec.Constraints.TurnWarning = b.turnWarning.v
	}
	if b.noTurnNotices != nil && *b.noTurnNotices {
		spec.Constraints.NoTurnNotices = true
	}
	if b.maxConsecToolErrs != nil && b.maxConsecToolErrs.v != nil {
		spec.Constraints.MaxConsecutiveToolErrors = b.maxConsecToolErrs.v
	}
	if b.maxRepeatCalls != nil && b.maxRepeatCalls.v != nil {
		spec.Constraints.MaxRepeatCalls = b.maxRepeatCalls.v
	}
	for _, raw := range *b.passEnv {
		for _, name := range strings.Split(raw, ",") {
			name = strings.TrimSpace(name)
			if name != "" && !containsStr(spec.Constraints.PassEnv, name) {
				spec.Constraints.PassEnv = append(spec.Constraints.PassEnv, name)
			}
		}
	}
}

// applyOutputSchema loads --output-schema PATH into the constraints (flag > task.json). An
// unreadable or unsupported schema is a config error (exit 2) reported by the caller.
func (b budgetFlags) applyOutputSchema(spec *engine.TaskSpec) error {
	if b.outputSchema == nil || *b.outputSchema == "" {
		return nil
	}
	raw, err := os.ReadFile(*b.outputSchema)
	if err != nil {
		return fmt.Errorf("--output-schema: %w", err)
	}
	if _, err := jsonschema.Compile(raw); err != nil {
		return fmt.Errorf("--output-schema %s: %w", *b.outputSchema, err)
	}
	spec.Constraints.OutputSchema = json.RawMessage(raw)
	return nil
}

// secondsFlag parses integer seconds ("600") or a duration ("10m") into whole seconds.
type secondsFlag int

func (s *secondsFlag) String() string {
	if s == nil {
		return "0"
	}
	return strconv.Itoa(int(*s))
}

func (s *secondsFlag) Set(v string) error {
	n, err := parseSeconds(v)
	if err != nil {
		return err
	}
	*s = secondsFlag(n)
	return nil
}

func parseSeconds(v string) (int, error) {
	v = strings.TrimSpace(v)
	if n, err := strconv.Atoi(v); err == nil {
		if n < 0 {
			return 0, fmt.Errorf("must be >= 0")
		}
		return n, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("want integer seconds or a duration like 10m")
	}
	return int(d / time.Second), nil
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// parseAllowCmds turns repeated --allow-cmd values into command prefixes.
func parseAllowCmds(raw []string) engine.AllowCommandList {
	var out engine.AllowCommandList
	for _, r := range raw {
		if fields := strings.Fields(r); len(fields) > 0 {
			out = append(out, fields)
		}
	}
	return out
}

// applyPolicyExtras copies spec-level policy knobs onto the policy config and
// warns on stderr when a secret-looking env name is explicitly passed through.
func applyPolicyExtras(spec engine.TaskSpec, pol *policy.PolicyConfig) {
	if len(spec.Constraints.AllowCommands) > 0 {
		pol.AllowCommands = policy.EffectiveAllowCommands([][]string(spec.Constraints.AllowCommands))
	}
	if len(spec.Constraints.OpenWrappers) > 0 {
		pol.OpenWrappers = policy.EffectiveOpenWrappers(spec.Constraints.OpenWrappers)
	}
	if len(spec.Constraints.FetchDomains) > 0 {
		pol.FetchDomains = policy.EffectiveFetchDomains(spec.Constraints.FetchDomains)
	}
	pol.PassEnv = spec.Constraints.PassEnv
	pol.JobsRoot = spec.Constraints.JobsRoot
	pol.ReadonlyCommands = spec.Constraints.ReadonlyCommands
	pol.ReadonlyGitCommonDirs = spec.Constraints.ReadonlyGitCommonDirs
	pol.ReadonlyGlabGroups = spec.Constraints.ReadonlyGlabGroups
	if n := spec.Constraints.MaxToolResultBytes; n > 0 {
		pol.MaxOutputBytes = policy.ClampToolResultBytes(n)
	}
	if w := spec.Constraints.WriteGlobs; len(w) > 0 {
		pol.WriteAllow = append([]string(nil), w...)
	}
	if r := spec.Constraints.ReadGlobs; len(r) > 0 {
		// Written files stay readable so the model can verify its own output.
		pol.ReadAllow = append(append([]string(nil), r...), spec.Constraints.WriteGlobs...)
	}
	secs := spec.Constraints.MaxCmdTimeoutSec
	if secs <= 0 {
		if n, err := parseSeconds(os.Getenv("LOOM_MAX_CMD_TIMEOUT")); err == nil {
			secs = n
		}
	}
	if secs > 0 {
		pol.MaxCmdTimeoutSec = secs
	}
	for _, name := range pol.PassEnv {
		if policy.IsSecretEnvName(name) {
			fmt.Fprintf(os.Stderr, "loom warning: --pass-env exposes secret-looking variable %s to run_command children\n", name)
		}
	}
}

// exitCodeNames is the machine-readable exit-code contract emitted by
// `loom capabilities --json`; TestCapabilitiesExitCodesParity pins it to policy.Exit*.
var exitCodeNames = map[string]int{
	"ok":                      policy.ExitOK,
	"task_failure":            policy.ExitTaskFail,
	"harness_or_policy_error": policy.ExitHarnessErr,
	"escalation_required":     policy.ExitEscalate,
	"budget_exhausted":        policy.ExitBudget,
	"interrupted":             policy.ExitInterrupted,
}

func runCapabilities(args []string) int {
	fs := flag.NewFlagSet("capabilities", flag.ContinueOnError)
	jsonOut := fs.Bool("json", true, "emit capabilities as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return policy.ExitOK
		}
		fmt.Fprintf(os.Stderr, "loom capabilities error: %v\n", err)
		return policy.ExitHarnessErr
	}
	_ = jsonOut

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(capabilitiesMap()); err != nil {
		return policy.ExitHarnessErr
	}
	return policy.ExitOK
}

// capabilitiesMap is the `loom capabilities --json` document (docs/contract.md).
func capabilitiesMap() map[string]any {
	var toolNames []string
	for _, s := range tools.BuiltinSchemas() {
		toolNames = append(toolNames, s.Name)
	}
	return map[string]any{
		"schema_version":     1,
		"version":            version,
		"commit":             commit,
		"harness":            "loom",
		"spec_version":       "0.1",
		"invariants":         []string{"I1", "I2", "I3", "I4"},
		"builtin_tools":      toolNames,
		"providers":          []string{"ollama", "openai", "anthropic", "anthropic-api", "gemini", "gemini-api", "google-agent-platform", "google-agent-platform-openai", "typesafe", "mock", "mock2"},
		"subcommands":        []string{"run", "resume", "serve", "capabilities", "models", "version"},
		"default_models":     defaultModels(),
		"agents_md_autoload": true,
		"token_file": map[string]any{
			"flag":    "--token-file",
			"default": "none",
			"note":    "provider keys come from the environment; --token-file PATH adds a KEY=VALUE file behind it; no tokens.env or other file is read implicitly, and run_command children get a token only via --pass-env",
		},
		"context_continuation": map[string]any{
			"schema":      engine.ContextSchema,
			"flags":       []string{"--context-in", "--context-out"},
			"task_keys":   []string{"context_in", "context_out"},
			"stdio":       "- = stdin/stdout",
			"broken_rule": "drop dangling tool_call and orphan tool_result; unknown schema or invalid JSON exits 2",
		},
		"loop_mode": map[string]any{
			"bus_format":  filebus.Format,
			"bus_version": filebus.MajorVersion,
			"kinds":       append(append([]string{}, loopKindsIn...), loopKindsOut...),
			"command":     "loom serve --bus-dir DIR --name ID",
		},
		"read_only_commands": true,
		"open_wrapper": map[string]any{
			"flag":          "--open-wrapper",
			"task_key":      "constraints.open_wrappers",
			"default":       []string{},
			"openable":      policy.OpenableWrappers(),
			"always_closed": policy.ClosedWrappers(),
			"layers":        "LOOM_GLOBAL_OPEN_WRAPPERS, LOOM_AGENT_OPEN_WRAPPERS (comma-separated, intersected)",
			"allowlist":     "an opened wrapper still needs a matching allow_commands prefix",
			"trace_event":   "run_start.open_wrappers",
		},
		"fallback_model": map[string]any{
			"flag":        "--fallback-model",
			"task_key":    "constraints.fallback_models",
			"format":      "PROVIDER:MODEL",
			"default":     []string{},
			"switch_on":   []string{"model_not_found", "rate_limited", "server_error", "transport_error"},
			"phi":         "every fallback must be a local provider; a cloud one exits 2 at startup",
			"trace_event": "provider_switch",
		},
		"readonly_commands": map[string]any{
			"tool":      "run_readonly",
			"task_key":  "constraints.readonly_commands",
			"default":   "off",
			"enable":    policy.ReadonlySupported,
			"allowlist": policy.ReadonlyAllowlist(),
			"shell":     false,
			"env":       "PATH, HOME, LANG, LC_*, TZ, XDG_CONFIG_HOME; GITLAB_*/GLAB_* only when named in constraints.pass_env",
		},
		"fetch_url": map[string]any{
			"tool":      "fetch_url",
			"flag":      "--allow-fetch",
			"task_key":  "constraints.fetch_domains",
			"default":   "off",
			"entries":   "exact host or host:port (port 443 unless given); no wildcards",
			"layers":    "LOOM_GLOBAL_FETCH_DOMAINS, LOOM_AGENT_FETCH_DOMAINS (comma-separated, intersected)",
			"method":    "GET",
			"scheme":    "https",
			"redirects": "each hop re-checked against the list; at most 5",
			"private":   "a host resolving to a loopback, private or link-local address is refused unless the entry is an IP literal or localhost",
			"phi":       "refused under --phi (recoverable allowlist error)",
			"cookies":   false,
			"auth":      false,
			"cap":       "response text capped at the tool result size (--max-tool-result-bytes); non-text content refused",
			"trace":     "tool_call.host only (no path or query)",
		},
		"tool_result_cap": map[string]any{
			"task_key": "constraints.max_tool_result_bytes",
			"flag":     "--max-tool-result-bytes",
			"default":  policy.DefaultPolicyConfig("").MaxOutputBytes,
			"min":      policy.MinToolResultBytes,
			"max":      policy.MaxToolResultBytes,
			"marker":   "[loom:truncated N bytes in middle]",
		},
		"keep_tool_results": map[string]any{
			"task_key": "constraints.keep_tool_results",
			"flag":     "--keep-tool-results",
			"default":  0,
			"elided":   "[loom:elided bytes=N lines=N] followed by the first lines",
		},
		"compaction": map[string]any{
			"task_key":    "constraints.compaction",
			"flag":        "--compaction",
			"default":     engine.CompactionFold,
			"modes":       []string{engine.CompactionFold, engine.CompactionSummarize},
			"trace_event": "compaction",
			"note":        "summarize: a threshold compaction makes one extra model call that summarizes the folded span into one user message; its tokens count in usage and max_total_tokens; the call reuses the frozen prefix; any failure falls back to fold; overflow compactions always fold; trace field mode",
		},
		"repeat_call_guard": map[string]any{
			"flag":            "--max-repeat-calls",
			"task_key":        "constraints.max_repeat_calls",
			"default":         0,
			"terminal_status": "repeated_call",
			"trace_event":     "repeated_call",
			"min":             engine.MinRepeatCalls,
			"note":            "counts consecutive calls with the same tool and arguments regardless of success; in-band warning at N-1; 0 = off; 1 clamps to 2",
		},
		"text_tool_call_nudge": map[string]any{
			"task_key":    "constraints.max_text_tool_call_nudges",
			"default":     engine.DefaultTextToolCallNudges,
			"trace_event": "text_tool_call",
			"note":        "a reply with no native tool calls whose whole content is a JSON tool call (bare, one code fence, or <tool_call>/<|call|> wrapped) for an offered tool is not accepted as final: one in-band notice per nudge, then accepted as the final answer; 0 = off; no flag; runs before output_schema validation",
		},
		"empty_reply_nudge": map[string]any{
			"task_key":        "constraints.max_empty_reply_nudges",
			"default":         engine.DefaultEmptyReplyNudges,
			"terminal_status": "empty_response",
			"trace_event":     "empty_reply",
			"note":            "a reply with no native tool calls and empty content (a thinking model that spent its tokens on thinking) is not a final answer: one in-band notice per nudge, then status empty_response (exit 1); 0 = end on the first empty reply; also on the last turn; no flag",
		},
		"output_truncation_recovery": map[string]any{
			"task_key":        "constraints.max_output_truncations",
			"default":         engine.DefaultOutputTruncations,
			"terminal_status": "max_tokens",
			"trace_event":     "output_truncated",
			"note":            "a response cut off at max_output_tokens keeps its text but never executes its tool calls; one in-band notice (write large files in parts) per recovery, then status max_tokens as before; 0 = end on the first truncation; never on the last turn; no flag",
		},
		"capability_restriction": map[string]any{
			"flags":           []string{"--tools", "--read-glob", "--write-glob", "--max-disallowed-tool-requests"},
			"task_keys":       []string{"tools", "read_globs", "write_globs", "max_disallowed_tool_requests"},
			"refusal_kinds":   []string{"tool_not_available", "allowlist", "path_not_allowed"},
			"terminal_status": "constraint_failure",
			"note":            "run_command and job tools are exposed only with a non-empty allowlist, run_readonly only with readonly_commands, fetch_url only with fetch_domains; read/write globs do not confine command children",
		},
		"exit_codes": exitCodeNames,
	}
}

func runSubcommand(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	agent := fs.String("agent", "coder", "agent profile name")
	taskFile := fs.String("task-file", "", "path to task.json")
	workspace := fs.String("workspace", ".", "workspace directory")
	providerName := fs.String("provider", "auto", "model provider (auto|ollama|openai|anthropic|gemini|google-agent-platform|typesafe|mock)")
	modelName := fs.String("model", "", "model identifier")
	tracePath := fs.String("trace", "", "JSONL trace file path")
	nonInteractive := fs.Bool("non-interactive", true, "unattended execution mode")
	noDaemon := fs.Bool("no-daemon", false, "force in-process tool broker")
	noAgentsMD := fs.Bool("no-agents-md", false, "disable automatic AGENTS.md loading into prefix")
	phiFlag := fs.Bool("phi", false, "enforce PHI local-only model confinement")
	jsonFlag := fs.Bool("json", false, "emit TaskResult as JSON")
	bf := addBudgetFlags(fs)
	cf := addContextFlags(fs)
	capf := addCapabilityFlags(fs)
	var allowCmds multiStringFlag
	fs.Var(&allowCmds, "allow-cmd", "allowlisted command prefix, unioned with task.json constraints.allow_commands (repeatable)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return policy.ExitOK
		}
		fmt.Fprintf(os.Stderr, "loom run flag error: %v\n", err)
		return policy.ExitHarnessErr
	}
	_ = nonInteractive
	_ = noDaemon

	if strings.TrimSpace(*taskFile) == "" {
		fmt.Fprintln(os.Stderr, "loom run error: --task-file is required")
		return policy.ExitHarnessErr
	}

	spec, err := engine.LoadTaskFile(*taskFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "loom run error loading task file: %v\n", err)
		return policy.ExitHarnessErr
	}
	if spec.Agent == "" {
		spec.Agent = *agent
	}
	bf.apply(&spec)
	if err := bf.applyOutputSchema(&spec); err != nil {
		fmt.Fprintf(os.Stderr, "loom run error: %v\n", err)
		return policy.ExitHarnessErr
	}
	if err := bf.applyTokenFile(); err != nil {
		fmt.Fprintf(os.Stderr, "loom run error: %v\n", err)
		return policy.ExitHarnessErr
	}
	cf.apply(&spec)
	capf.apply(&spec)
	spec.Constraints.AllowCommands = append(spec.Constraints.AllowCommands, parseAllowCmds(allowCmds)...)

	return executeSpec(spec, *workspace, *providerName, *modelName, *tracePath, *phiFlag, *noAgentsMD, *jsonFlag, bf.modelConfigPath(), bf.overrides())
}

func runPromptMode(args []string) int {
	fs := flag.NewFlagSet("loom", flag.ContinueOnError)
	prompt := fs.String("p", "", "single-shot task instruction")
	workspace := fs.String("workspace", ".", "workspace directory")
	providerName := fs.String("provider", "auto", "model provider (auto|ollama|openai|anthropic|gemini|google-agent-platform|typesafe|mock)")
	modelName := fs.String("model", "", "model identifier")
	maxTurns := fs.Int("max-turns", 8, "maximum agent turns")
	tracePath := fs.String("trace", "", "JSONL trace file path")
	noAgentsMD := fs.Bool("no-agents-md", false, "disable automatic AGENTS.md loading into prefix")
	phiFlag := fs.Bool("phi", false, "enforce PHI local-only model confinement")
	jsonFlag := fs.Bool("json", false, "emit TaskResult as JSON")
	bf := addBudgetFlags(fs)
	cf := addContextFlags(fs)
	capf := addCapabilityFlags(fs)
	var allowCmds multiStringFlag
	fs.Var(&allowCmds, "allow-cmd", "allowlisted command prefix (repeatable)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return policy.ExitOK
		}
		fmt.Fprintf(os.Stderr, "loom flag error: %v\n", err)
		return policy.ExitHarnessErr
	}
	if strings.TrimSpace(*prompt) == "" {
		printUsage()
		return policy.ExitHarnessErr
	}

	parsedAllow := parseAllowCmds(allowCmds)

	spec := engine.TaskSpec{
		SchemaVersion: 1,
		TaskID:        "cli-oneshot",
		Agent:         "worker",
		Instruction:   *prompt,
		Constraints: engine.TaskConstraints{
			MaxTurns:      *maxTurns,
			AllowCommands: parsedAllow,
		},
	}
	bf.apply(&spec)
	if err := bf.applyOutputSchema(&spec); err != nil {
		fmt.Fprintf(os.Stderr, "loom error: %v\n", err)
		return policy.ExitHarnessErr
	}
	if err := bf.applyTokenFile(); err != nil {
		fmt.Fprintf(os.Stderr, "loom error: %v\n", err)
		return policy.ExitHarnessErr
	}
	cf.apply(&spec)
	capf.apply(&spec)

	return executeSpec(spec, *workspace, *providerName, *modelName, *tracePath, *phiFlag, *noAgentsMD, *jsonFlag, bf.modelConfigPath(), bf.overrides())
}

func executeSpec(spec engine.TaskSpec, workspace, providerName, modelName, tracePath string, phiFlag, noAgentsMD, jsonOut bool, modelConfigPath string, budgetOv engine.BudgetOverrides) int {
	if fi, err := os.Stat(workspace); err != nil || !fi.IsDir() {
		fmt.Fprintf(os.Stderr, "loom error: invalid --workspace %q: not an accessible directory\n", workspace)
		return policy.ExitHarnessErr
	}
	if spec.ContextPack == "-" && spec.ContextIn == "-" {
		fmt.Fprintln(os.Stderr, "loom context error: --context-in and --context-pack cannot both read stdin")
		return policy.ExitHarnessErr
	}
	var prior *engine.Context
	if spec.ContextIn != "" {
		c, err := loadContext(spec.ContextIn)
		if err != nil {
			fmt.Fprintf(os.Stderr, "loom context error: %v\n", err)
			return policy.ExitHarnessErr
		}
		prior = c
	}
	if err := policy.ValidateOpenWrappers(spec.Constraints.OpenWrappers); err != nil {
		fmt.Fprintf(os.Stderr, "loom error: %v\n", err)
		return policy.ExitHarnessErr
	}
	if err := policy.ValidateFetchDomains(spec.Constraints.FetchDomains); err != nil {
		fmt.Fprintf(os.Stderr, "loom error: %v\n", err)
		return policy.ExitHarnessErr
	}
	pol := policy.DefaultPolicyConfig(workspace)
	pol.PHIMode = phiFlag || strings.EqualFold(os.Getenv("NEXUS_SENSITIVITY"), "phi")
	if err := phiFetchConflict(pol.PHIMode, spec.Constraints.FetchDomains); err != nil {
		fmt.Fprintf(os.Stderr, "loom error: %v\n", err)
		return policy.ExitHarnessErr
	}

	applyPolicyExtras(spec, pol)

	// Auto-load AGENTS.md into frozen PrefixHeader.RepoSummary (Invariant I2)
	if !noAgentsMD && os.Getenv("LOOM_NO_AGENTS_MD") != "1" && strings.TrimSpace(spec.RepoSummary) == "" {
		if _, content := engine.DiscoverAgentsMD(workspace); content != "" {
			spec.RepoSummary = content
		}
	}

	if spec.ContextPack != "" {
		pack, err := loadContextPack(spec.ContextPack)
		if err != nil {
			fmt.Fprintf(os.Stderr, "loom context error: %v\n", err)
			return policy.ExitHarnessErr
		}
		if pack != "" {
			spec.RepoSummary = strings.TrimSpace(spec.RepoSummary + "\n\n" + pack)
		}
	}

	prov, err := buildProviderChain(providerName, modelName, spec.Constraints.FallbackModels, pol.PHIMode)
	if err != nil {
		fmt.Fprintf(os.Stderr, "loom provider error: %v\n", err)
		return policy.ExitHarnessErr
	}

	meta := runMeta{
		Workspace:       workspace,
		Provider:        providerName,
		Model:           modelName,
		PHI:             pol.PHIMode,
		Trace:           tracePath,
		ContextOut:      spec.ContextOut,
		ModelConfigPath: modelConfigPath,
		BudgetOverrides: budgetOv,
	}
	if prior != nil {
		// Metadata only: the checkpoint already carries the messages.
		p := *prior
		p.Messages = nil
		meta.Prior = &p
	}
	return runAndReport(spec, pol, prov, meta, nil, prior, jsonOut)
}

// runMeta is stored beside the checkpoint so `loom resume` can rebuild the run.
type runMeta struct {
	Workspace string `json:"workspace"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	PHI       bool   `json:"phi"`
	Trace     string `json:"trace"`
	// ContextOut / Prior let `loom resume` finish a context-continued run: Prior is the
	// earlier context without its messages (runs and cumulative usage only).
	ContextOut      string                 `json:"context_out,omitempty"`
	Prior           *engine.Context        `json:"prior,omitempty"`
	ModelConfigPath string                 `json:"model_config_path,omitempty"`
	BudgetOverrides engine.BudgetOverrides `json:"budget_overrides,omitempty"`
}

type ckptFile struct {
	Meta       runMeta           `json:"meta"`
	Checkpoint engine.Checkpoint `json:"checkpoint"`
}

func ckptPath(tracePath string) string { return tracePath + ".ckpt" }

// writeCkpt atomically replaces the checkpoint file (0600).
func writeCkpt(meta runMeta, cp engine.Checkpoint) {
	raw, err := json.Marshal(ckptFile{Meta: meta, Checkpoint: cp})
	if err != nil {
		return
	}
	dst := ckptPath(meta.Trace)
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".ckpt-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(raw)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Chmod(tmp.Name(), 0o600) != nil || os.Rename(tmp.Name(), dst) != nil {
		os.Remove(tmp.Name())
	}
}

func runAndReport(spec engine.TaskSpec, pol *policy.PolicyConfig, prov providers.Provider, meta runMeta, resume *engine.Checkpoint, ctxIn *engine.Context, jsonOut bool) int {
	release, lerr := acquireRunLocks(meta.Workspace, meta.Trace)
	if lerr != nil {
		fmt.Fprintln(os.Stderr, lerr)
		return policy.ExitHarnessErr
	}
	defer release()
	tw, err := trace.NewFileWriter(meta.Trace)
	if err != nil {
		fmt.Fprintf(os.Stderr, "loom trace error: %v\n", err)
		return policy.ExitHarnessErr
	}
	defer tw.Close()

	// SIGINT/SIGTERM cancel the context; the engine then emits a done event before returning.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := engine.RunOptions{
		Resume:          resume,
		TracePath:       meta.Trace,
		Context:         ctxIn,
		ModelConfigPath: meta.ModelConfigPath,
		ProviderName:    meta.Provider,
		ModelName:       meta.Model,
		BudgetOverrides: meta.BudgetOverrides,
	}
	if ctxIn == nil && meta.Prior != nil {
		opts.PriorUsage, opts.PriorUserTurn = meta.Prior.CumulativeUsage, meta.Prior.UserTurn
	}
	if meta.Trace != "" {
		opts.OnCheckpoint = func(cp engine.Checkpoint) { writeCkpt(meta, cp) }
	}
	res := engine.RunTaskWithOptions(ctx, spec, pol, prov, tw, opts)
	if meta.Trace != "" && res.Status == "success" {
		os.Remove(ckptPath(meta.Trace))
	}

	outW := resultWriter(meta.ContextOut)
	if meta.ContextOut != "" && len(res.Msgs) > 0 {
		base := ctxIn
		if base == nil {
			base = meta.Prior
		}
		if err := writeContext(meta.ContextOut, engine.BuildContext(base, res.Msgs, res)); err != nil {
			fmt.Fprintf(os.Stderr, "loom context error: %v\n", err)
			return policy.ExitHarnessErr
		}
		if meta.ContextOut != "-" {
			res.ContextPath = meta.ContextOut
		}
	}

	if res.ExitCode == policy.ExitEscalate && res.Escalation != nil {
		raw, _ := json.Marshal(res.Escalation)
		fmt.Fprintln(outW, string(raw))
		return policy.ExitEscalate
	}

	if jsonOut {
		raw, _ := json.Marshal(res)
		fmt.Fprintln(outW, string(raw))
	} else if res.Output != "" {
		if res.ExitCode == policy.ExitOK {
			fmt.Fprintln(outW, res.Output)
		} else {
			fmt.Fprintln(os.Stderr, res.Output)
		}
	}

	return res.ExitCode
}

func runResume(args []string) int {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	jsonFlag := fs.Bool("json", false, "emit TaskResult as JSON")
	bf := addBudgetFlags(fs)
	// Go's flag package stops at the first positional; accept the trace path on either side.
	var pos []string
	rest := args
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			fmt.Fprintf(os.Stderr, "loom resume flag error: %v\n", err)
			return policy.ExitHarnessErr
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "usage: loom resume <trace-file> [--max-total-tokens N] [--deadline D] [--max-tool-calls N] [--max-output-tokens N] [--pass-env NAME]")
		return policy.ExitHarnessErr
	}
	raw, err := os.ReadFile(ckptPath(pos[0]))
	if err != nil {
		fmt.Fprintf(os.Stderr, "loom resume error: no checkpoint for %s: %v\n", pos[0], err)
		return policy.ExitHarnessErr
	}
	var cf ckptFile
	if err := json.Unmarshal(raw, &cf); err != nil {
		fmt.Fprintf(os.Stderr, "loom resume error: bad checkpoint: %v\n", err)
		return policy.ExitHarnessErr
	}
	cf.Meta.Trace = pos[0]
	if mc := bf.modelConfigPath(); mc != "" {
		cf.Meta.ModelConfigPath = mc
	}
	ov := bf.overrides()
	if ov.MaxContextTokens != nil {
		cf.Meta.BudgetOverrides.MaxContextTokens = ov.MaxContextTokens
	}
	if ov.MaxOutputTokens != nil {
		cf.Meta.BudgetOverrides.MaxOutputTokens = ov.MaxOutputTokens
	}
	if ov.ReserveTokens != nil {
		cf.Meta.BudgetOverrides.ReserveTokens = ov.ReserveTokens
	}
	spec := cf.Checkpoint.Spec
	bf.apply(&spec)
	if err := bf.applyOutputSchema(&spec); err != nil {
		fmt.Fprintf(os.Stderr, "loom resume error: %v\n", err)
		return policy.ExitHarnessErr
	}
	if err := bf.applyTokenFile(); err != nil {
		fmt.Fprintf(os.Stderr, "loom resume error: %v\n", err)
		return policy.ExitHarnessErr
	}

	pol := policy.DefaultPolicyConfig(cf.Meta.Workspace)
	pol.PHIMode = cf.Meta.PHI
	applyPolicyExtras(spec, pol)
	prov, err := buildProviderChain(cf.Meta.Provider, cf.Meta.Model, spec.Constraints.FallbackModels, pol.PHIMode)
	if err != nil {
		fmt.Fprintf(os.Stderr, "loom provider error: %v\n", err)
		return policy.ExitHarnessErr
	}
	return runAndReport(spec, pol, prov, cf.Meta, &cf.Checkpoint, nil, *jsonFlag)
}

// testProviderHook lets tests substitute a scripted provider for mock/mock2.
var testProviderHook func(name string) providers.Provider

func buildProvider(name, model string, phiMode bool) (providers.Provider, error) {
	name, err := providers.ResolveProviderNamePHI(name, providers.OllamaReachable, phiMode)
	if err != nil {
		return nil, err
	}
	switch name {
	case "ollama":
		return providers.NewOllamaProvider("", model, phiMode), nil
	case "openai":
		p := providers.NewOpenAIProvider("", "", model, phiMode)
		return needKey(p, p.APIKey, phiMode, "OPENAI_API_KEY")
	case "anthropic", "anthropic-api":
		p := providers.NewAnthropicProvider("", "", model, phiMode)
		return needKey(p, p.APIKey, phiMode, "ANTHROPIC_API_KEY")
	case "gemini", "gemini-api":
		p := providers.NewGeminiProvider("", "", model, phiMode)
		return needKey(p, p.APIKey, phiMode, "GEMINI_API_KEY or GOOGLE_API_KEY")
	case "google-agent-platform-openai", "gap-openai":
		p, err := providers.NewGoogleAgentPlatformOpenAIProvider(model, phiMode)
		if err != nil {
			return nil, err
		}
		return needKey(p, p.APIKey, phiMode, "NEXUS_GOOGLE_AGENT_API_KEY")
	case "google-agent-platform", "vertex":
		p := providers.NewGoogleAgentPlatformProvider("", "", model, phiMode)
		return needKey(p, p.APIKey, phiMode, "NEXUS_GOOGLE_AGENT_API_KEY")
	case "typesafe", "jev":
		p := providers.NewTypeSafeProvider("", "", model, phiMode)
		return needKey(p, p.APIKey, phiMode, "TYPESAFE_API_KEY")
	case "mock", "mock2":
		if testProviderHook != nil {
			if p := testProviderHook(name); p != nil {
				return p, nil
			}
		}
		return providers.NewScriptedMockProvider(providers.Response{
			Content:       name + " task complete",
			RawStopReason: "stop",
			Provider:      name,
		}), nil
	default:
		return nil, &policy.ViolationError{Reason: fmt.Sprintf("unknown provider %q", name)}
	}
}

// needKey turns a missing API key into a config error (exit 2) at startup
// instead of a task failure (exit 1) on the first Chat call. PHI mode keeps
// its own violation path.
func needKey(p providers.Provider, key string, phiMode bool, envNames string) (providers.Provider, error) {
	if !phiMode && strings.TrimSpace(key) == "" {
		return nil, fmt.Errorf("missing API key: set %s in the environment (or pass --token-file PATH), or choose another --provider (e.g. ollama, mock)", envNames)
	}
	return p, nil
}

// defaultModels is the per-provider default model id (docs/contract.md); LOOM_MODEL overrides at run time.
func defaultModels() map[string]string {
	return map[string]string{
		"ollama":                providers.DefaultOllamaModel(runtime.GOOS),
		"openai":                "gpt-4o-mini",
		"anthropic":             "claude-sonnet-5-5",
		"gemini":                "gemini-3.8-flash",
		"google-agent-platform": "gemini-3.8-flash",
		"typesafe":              "jev-latest",
	}
}

// runModels implements `loom models --provider P [--json]`: the only path that lists models over the network.
func runModels(args []string) int {
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	provider := fs.String("provider", "", "provider: ollama|openai|anthropic|gemini")
	jsonOut := fs.Bool("json", false, "emit {provider, models} as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return policy.ExitOK
		}
		fmt.Fprintf(os.Stderr, "loom models flag error: %v\n", err)
		return policy.ExitHarnessErr
	}
	if *provider == "" {
		fmt.Fprintln(os.Stderr, "loom models error: --provider is required (ollama|openai|anthropic|gemini)")
		return policy.ExitHarnessErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ids, err := providers.ListModels(ctx, *provider)
	if err != nil {
		fmt.Fprintf(os.Stderr, "loom models error: %v\n", err)
		return policy.ExitHarnessErr
	}
	if *jsonOut {
		if ids == nil {
			ids = []string{}
		}
		raw, _ := json.MarshalIndent(map[string]any{"schema_version": 1, "provider": *provider, "models": ids}, "", "  ")
		fmt.Println(string(raw))
		return policy.ExitOK
	}
	for _, id := range ids {
		fmt.Println(id)
	}
	return policy.ExitOK
}
