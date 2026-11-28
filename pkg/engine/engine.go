package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/choilab-jefferson/nexus.loom/pkg/compact"
	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
	"github.com/choilab-jefferson/nexus.loom/pkg/providers"
	"github.com/choilab-jefferson/nexus.loom/pkg/tools"
	"github.com/choilab-jefferson/nexus.loom/pkg/trace"
)

// AllowCommandList unmarshals allow_commands whether specified as ["pytest", "go test"] (§5.2)
// or [["pytest"], ["go", "test"]].
type AllowCommandList [][]string

func (a *AllowCommandList) UnmarshalJSON(data []byte) error {
	var matrix [][]string
	if err := json.Unmarshal(data, &matrix); err == nil {
		*a = matrix
		return nil
	}
	var flat []string
	if err := json.Unmarshal(data, &flat); err != nil {
		return err
	}
	out := make([][]string, 0, len(flat))
	for _, entry := range flat {
		fields := strings.Fields(entry)
		if len(fields) > 0 {
			out = append(out, fields)
		}
	}
	*a = out
	return nil
}

// TaskConstraints mirrors `constraints` in task.json (§5.2).
type TaskConstraints struct {
	// MaxTurns is the per-run turn cap (default 8).
	MaxTurns   int `json:"max_turns"`
	DeadlineMs int `json:"deadline_ms"`
	// TurnWarning emits a notice W turns before MaxTurns (nil = DefaultTurnWarning (5); 0 = off).
	TurnWarning *int `json:"turn_warning,omitempty"`
	// NoTurnNotices disables both the warn-window notice and the final-turn notice.
	NoTurnNotices bool `json:"no_turn_notices,omitempty"`
	// MaxTotalTokens caps cumulative prompt+completion tokens (0 = unlimited).
	MaxTotalTokens int `json:"max_total_tokens,omitempty"`
	// MaxOutputTokens caps tokens per model response (0 = LOOM_MAX_OUTPUT_TOKENS or providers.DefaultMaxOutputTokens).
	MaxOutputTokens int `json:"max_output_tokens,omitempty"`
	// ReserveTokens reserves headroom for output and tool-result growth.
	ReserveTokens int `json:"reserve_tokens,omitempty"`
	// MaxToolCallsPerTurn rejects a model turn returning more tool calls (0 = unlimited).
	MaxToolCallsPerTurn int              `json:"max_tool_calls_per_turn,omitempty"`
	AllowCommands       AllowCommandList `json:"allow_commands"`
	// PassEnv extends the run_command env allowlist (names or PREFIX* patterns).
	// Secret-looking names pass only when listed exactly.
	PassEnv []string `json:"pass_env,omitempty"`
	// ReadonlyCommands enables the run_readonly tool for these executables
	// (subset of ["git","glab"]); off by default. Secret-looking GITLAB_*/GLAB_*
	// names reach its children only when also listed in PassEnv.
	ReadonlyCommands []string `json:"readonly_commands,omitempty"`
	// ReadonlyGitCommonDirs: absolute git common dirs outside the workspace that
	// run_readonly may use (linked-worktree workspaces). Default: none.
	ReadonlyGitCommonDirs []string `json:"readonly_git_common_dirs,omitempty"`
	// ReadonlyGlabGroups: groups allowed as the first segment of a 3-segment
	// glab -R value. Default: none (3-segment forms refused).
	ReadonlyGlabGroups []string `json:"readonly_glab_groups,omitempty"`
	// MaxCmdTimeoutSec raises/lowers the run_command timeout_s clamp (0 = policy default 300).
	MaxCmdTimeoutSec int `json:"max_cmd_timeout_sec,omitempty"`
	// MaxToolResultBytes caps each tool result fed back to the model (head and tail
	// kept, "[loom:truncated N bytes in middle]" between). 0 = compiled default
	// (policy.DefaultPolicyConfig MaxOutputBytes); clamped to
	// [policy.MinToolResultBytes, policy.MaxToolResultBytes].
	MaxToolResultBytes int `json:"max_tool_result_bytes,omitempty"`
	// KeepToolResults keeps only the last K tool results verbatim in the running
	// context; older ones are replaced by their first lines (0 = keep all).
	KeepToolResults int `json:"keep_tool_results,omitempty"`
	// Tools is the explicit set of built-in tools exposed to the model (empty = all).
	// run_command is never exposed while the effective allow_commands list is empty.
	Tools []string `json:"tools,omitempty"`
	// MaxDisallowedToolRequests ends the run with status constraint_failure once one tool
	// has been refused more than this many times (not exposed, allowlist rejection, path_not_allowed).
	// nil = no limit; there is no default.
	MaxDisallowedToolRequests *int `json:"max_disallowed_tool_requests,omitempty"`
	// MaxConsecutiveToolErrors ends the run with status tool_error_strikes when consecutive
	// tool errors reach N (nil or 0 = unlimited, the default).
	MaxConsecutiveToolErrors *int `json:"max_consecutive_tool_errors,omitempty"`
	// ReadGlobs / WriteGlobs confine the file tools (empty = "**"). A miss is the recoverable
	// path_not_allowed observation. They do NOT confine run_command children.
	ReadGlobs  []string `json:"read_globs,omitempty"`
	WriteGlobs []string `json:"write_globs,omitempty"`
}

// TaskSpec represents a Loom v5.1 §5.2 task specification.
type TaskSpec struct {
	SchemaVersion    int             `json:"schema_version"`
	TaskID           string          `json:"task_id"`
	Agent            string          `json:"agent"`
	Instruction      string          `json:"instruction"`
	SeedSymbols      []string        `json:"seed_symbols"`
	SeedFiles        []string        `json:"seed_files"`
	ErrorTrace       string          `json:"error_trace"`
	Constraints      TaskConstraints `json:"constraints"`
	TierHint         string          `json:"tier_hint"`
	CloudEligible    bool            `json:"cloud_eligible"`
	MaxContextTokens int             `json:"max_context_tokens"`
	ReserveTokens    int             `json:"reserve_tokens,omitempty"`
	SystemPrompt     string          `json:"system_prompt,omitempty"`
	RepoSummary      string          `json:"repo_summary,omitempty"`
	// ContextIn / ContextOut are the conversation context paths ("-" = stdin / stdout);
	// the --context-in / --context-out flags override them (docs/contract.md).
	ContextIn  string `json:"context_in,omitempty"`
	ContextOut string `json:"context_out,omitempty"`
	// ContextPack is a text file (IKB context-pack; "-" = stdin) appended to the frozen
	// prefix (RepoSummary) so it sits on the cache breakpoint; --context-pack overrides.
	ContextPack string `json:"context_pack,omitempty"`
}

// LoadTaskFile parses a task.json file while ignoring unknown fields (§5.3).
func LoadTaskFile(path string) (TaskSpec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return TaskSpec{}, err
	}
	var spec TaskSpec
	if err := json.Unmarshal(data, &spec); err != nil {
		return TaskSpec{}, err
	}
	if spec.SchemaVersion == 0 {
		spec.SchemaVersion = 1
	}
	return spec, nil
}

// TaskSlice holds the handover context inside an EscalationPayload (§5.5).
type TaskSlice struct {
	SeedSymbols    []string `json:"seed_symbols"`
	ContextFiles   []string `json:"context_files"`
	MinimalContext string   `json:"minimal_context,omitempty"`
	Attempted      []string `json:"attempted,omitempty"`
	ArtifactPath   string   `json:"artifact_path,omitempty"`
}

// EscalationPayload is the structured Exit Code 3 handover object (§5.5).
type EscalationPayload struct {
	SchemaVersion int       `json:"schema_version"`
	T             string    `json:"t"`
	Reason        string    `json:"reason"`
	Attempts      int       `json:"attempts"`
	LastError     string    `json:"last_error,omitempty"`
	Patch         string    `json:"patch,omitempty"`
	Branch        string    `json:"branch,omitempty"`
	CloudEligible bool      `json:"cloud_eligible"`
	TaskSlice     TaskSlice `json:"task_slice"`
}

// SchemaVersion is the version of the TaskResult / EscalationPayload JSON contract
// (docs/contract.md). Additive field changes keep it; breaking changes bump it.
const SchemaVersion = 1

// TaskResult captures the terminal outcome of RunTask.
type TaskResult struct {
	SchemaVersion int                `json:"schema_version"`
	ExitCode      int                `json:"exit_code"`
	Status        string             `json:"status"`
	Output        string             `json:"output"`
	Turns         int                `json:"turns"`
	PrefixHash    string             `json:"prefix_hash"`
	Compactions   int                `json:"compactions"`
	Escalation    *EscalationPayload `json:"escalation,omitempty"`
	RunID         string             `json:"run_id,omitempty"`
	Usage         Usage              `json:"usage"`
	FilesChanged  FilesChanged       `json:"files_changed"`
	// UserTurn is the 1-based user-turn index of this invocation within its context
	// (1 for a fresh run). Usage above is THIS invocation only; CumulativeUsage adds all
	// prior user turns from --context-in. Budgets (max_total_tokens) apply to Usage.
	UserTurn        int   `json:"user_turn"`
	CumulativeUsage Usage `json:"cumulative_usage"`
	// ContextPath is set by the CLI when --context-out names a file.
	ContextPath string `json:"context_path,omitempty"`
	// PartialOutput, PartialOutputTurn, LastError, TurnsUsed, and MaxTurns are populated on max_turns_exhausted.
	PartialOutput     string `json:"partial_output,omitempty"`
	PartialOutputTurn int    `json:"partial_output_turn,omitempty"`
	LastError         string `json:"last_error,omitempty"`
	TurnsUsed         int    `json:"turns_used,omitempty"`
	MaxTurns          int    `json:"max_turns,omitempty"`
	// Msgs is the final history of this invocation (not serialized; feeds BuildContext).
	Msgs []compact.Message `json:"-"`
}

// Usage is cumulative provider-reported token usage for a run.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	// Cache tokens, cumulative; omitted when no provider reported them.
	CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
	CacheReadTokens     int `json:"cache_read_tokens,omitempty"`
}

// Checkpoint is the resumable loop state written after every completed turn.
type Checkpoint struct {
	RunID       string            `json:"run_id"`
	Spec        TaskSpec          `json:"spec"`
	Turn        int               `json:"turn"`
	Msgs        []compact.Message `json:"msgs"`
	Usage       Usage             `json:"usage"`
	Compactions int               `json:"compactions"`
	// Baseline is the workspace snapshot taken at the first start; absent in old checkpoints.
	Baseline *Snapshot `json:"baseline,omitempty"`
	// JobIDs lists background jobs (.loom/jobs/<id>.json) started in this logical run, so a
	// resumed run can job_status/job_wait/job_kill them.
	JobIDs []string `json:"job_ids,omitempty"`
	// ToolErrorsTotal carries cumulative tool errors across resume.
	ToolErrorsTotal int `json:"tool_errors_total,omitempty"`
}

// RunOptions carries optional resume/checkpoint hooks.
type RunOptions struct {
	Resume       *Checkpoint
	OnCheckpoint func(Checkpoint)
	// TracePath, when set, excludes loom's own trace/checkpoint files from files_changed.
	TracePath string
	// Context is the validated prior conversation (--context-in); its messages precede the
	// new user prompt and its cumulative usage feeds TaskResult.CumulativeUsage.
	Context *Context
	// PriorUsage / PriorUserTurn carry the prior-context totals when Context.Messages is
	// not available (a resumed run whose checkpoint already holds the messages).
	PriorUsage    Usage
	PriorUserTurn int
	// ModelConfigPath, ProviderName, ModelName, and BudgetOverrides drive per-model budget resolution.
	ModelConfigPath string
	ProviderName    string
	ModelName       string
	BudgetOverrides BudgetOverrides
}

// runState is mutated by runTask so the RunTaskWithOptions wrapper can emit
// a single done event (with usage and run_id) on every exit path.
type runState struct {
	runID  string
	usage  Usage
	reason string
	opts   RunOptions
	// baseline is the workspace snapshot from the first start of the logical run.
	baseline        *Snapshot
	msgs            []compact.Message
	lastToolOK      bool
	toolErrorsTotal int
}

// jobIDs merges job IDs from the resumed checkpoint with those started by this process.
func (st *runState) jobIDs() []string {
	var out []string
	seen := map[string]bool{}
	var prior []string
	if st.opts.Resume != nil {
		prior = st.opts.Resume.JobIDs
	}
	for _, id := range append(prior, tools.StartedJobIDs()...) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func newRunID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// MaxToolStrikes is the default consecutive tool error limit (0 = unlimited).
// Set constraints.max_consecutive_tool_errors / --max-consecutive-tool-errors N to enable a cap.
const MaxToolStrikes = 0

// DefaultTurnWarning is the default number of remaining turns at which a turn-cap
// warning notice is appended to the conversation context.
const DefaultTurnWarning = 5

const defaultSystemPrompt = `You are Loom, the Nexus bounded single-agent leaf execution harness.
Operate strictly within the workspace policy. Use built-in tools to inspect, edit, and verify code.
If a task exceeds local capability or permissions, call the escalate tool.`

// wireHash hashes the bytes providers actually send: the rendered system block plus the live
// exposed tool schemas (re-read each call, so schema drift mid-run is detected).
func wireHash(p compact.PrefixHeader, exposed []string) string {
	s, err := tools.FilterSchemas(exposed)
	if err != nil {
		return ""
	}
	return compact.WireHash(p.RenderSystemBlock(), tools.SchemasJSON(s))
}

// countedRefusals are the recoverable refusals counted by MaxDisallowedToolRequests.
var countedRefusals = map[string]bool{
	tools.NotAvailableKind:             true,
	policy.KindAllowlist.String():      true,
	policy.KindPathNotAllowed.String(): true,
}

// commandTools run allowlisted commands (job_* manage what job_start started); none can
// succeed while the effective allow_commands list is empty.
var commandTools = map[string]bool{"run_command": true, "job_start": true, "job_status": true,
	"job_log": true, "job_wait": true, "job_kill": true}

// exposedTools resolves the tool names offered to the model: constraints.tools (or every
// built-in), minus the tools that could never succeed in this run: the command tools when no
// command is allowlisted, run_readonly when readonly_commands is not set.
func exposedTools(requested []string, pol *policy.PolicyConfig) ([]string, error) {
	schemas, err := tools.FilterSchemas(requested)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, s := range schemas {
		if commandTools[s.Name] && len(pol.AllowCommands) == 0 {
			continue
		}
		if s.Name == "run_readonly" && len(pol.ReadonlyCommands) == 0 {
			continue
		}
		names = append(names, s.Name)
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("no tools left to expose (tools=%v, allow_commands empty)", requested)
	}
	return names, nil
}

// RunTask executes the bounded Loom M1 leaf loop enforcing Invariants I1, I2, I3, and I4.
func RunTask(ctx context.Context, spec TaskSpec, pol *policy.PolicyConfig, prov providers.Provider, traceWriter *trace.Writer) TaskResult {
	return RunTaskWithOptions(ctx, spec, pol, prov, traceWriter, RunOptions{})
}

// RunTaskWithOptions is RunTask plus resume/checkpoint hooks. It guarantees exactly one
// terminal "done" trace event on every exit path.
func RunTaskWithOptions(ctx context.Context, spec TaskSpec, pol *policy.PolicyConfig, prov providers.Provider, traceWriter *trace.Writer, opts RunOptions) TaskResult {
	startWall := time.Now()
	st := &runState{runID: newRunID(), opts: opts}
	if opts.Resume != nil {
		st.runID = opts.Resume.RunID
		st.usage = opts.Resume.Usage
		st.baseline = opts.Resume.Baseline
	}
	exclude := loomOwnedExcluder(opts.TracePath)
	if st.baseline == nil && pol != nil {
		// Fresh run, or resume from an old checkpoint without a baseline (snapshot at resume time).
		st.baseline = TakeSnapshot(pol.Workspace, exclude)
	}
	res := runTask(ctx, spec, pol, prov, traceWriter, st)
	tools.KillAttachedJobs() // non-detached background jobs die with the run
	res.SchemaVersion = SchemaVersion
	if res.Escalation != nil {
		res.Escalation.SchemaVersion = SchemaVersion
	}
	res.RunID = st.runID
	res.Usage = st.usage
	prior, priorTurn := opts.PriorUsage, opts.PriorUserTurn
	if opts.Context != nil {
		prior, priorTurn = opts.Context.CumulativeUsage, opts.Context.UserTurn
	}
	res.CumulativeUsage = AddUsage(prior, st.usage)
	res.UserTurn = priorTurn + 1
	res.Msgs = st.msgs
	res.FilesChanged = emptyFilesChanged()
	if pol != nil {
		res.FilesChanged = DiffSnapshots(st.baseline, TakeSnapshot(pol.Workspace, exclude))
	}
	done := map[string]any{
		"t":                 "done",
		"status":            res.Status,
		"exit_code":         res.ExitCode,
		"turns":             res.Turns,
		"wall_ms":           time.Since(startWall).Milliseconds(),
		"run_id":            st.runID,
		"usage":             st.usage,
		"tool_errors_total": st.toolErrorsTotal,
	}
	if st.reason != "" {
		done["reason"] = st.reason
	}
	if res.ExitCode != policy.ExitOK && res.Output != "" {
		done["error"] = res.Output
	}
	if res.Status == "max_turns_exhausted" {
		done["turns_used"] = res.TurnsUsed
		done["max_turns"] = res.MaxTurns
		done["partial_output_bytes"] = len(res.PartialOutput)
		done["last_tool_ok"] = st.lastToolOK
	}
	_ = traceWriter.Emit(done)
	return res
}

func ctxResult(ctx context.Context, st *runState, turn int, hash string, compactions int) TaskResult {
	if ctx.Err() == context.DeadlineExceeded {
		st.reason = "deadline"
		return TaskResult{ExitCode: policy.ExitBudget, Status: "budget_exhausted", Output: "deadline exceeded", Turns: turn, PrefixHash: hash, Compactions: compactions}
	}
	st.reason = "signal"
	return TaskResult{ExitCode: policy.ExitInterrupted, Status: "interrupted", Output: "interrupted", Turns: turn, PrefixHash: hash, Compactions: compactions}
}

func runTask(ctx context.Context, spec TaskSpec, pol *policy.PolicyConfig, prov providers.Provider, traceWriter *trace.Writer, st *runState) TaskResult {
	if pol == nil {
		return TaskResult{
			ExitCode: policy.ExitHarnessErr,
			Status:   "harness_error",
			Output:   "nil PolicyConfig",
		}
	}
	if prov == nil {
		return TaskResult{
			ExitCode: policy.ExitHarnessErr,
			Status:   "harness_error",
			Output:   "nil Provider",
		}
	}
	if strings.TrimSpace(spec.Instruction) == "" {
		return TaskResult{
			ExitCode: policy.ExitHarnessErr,
			Status:   "harness_error",
			Output:   "empty task instruction",
		}
	}

	if len(spec.Constraints.ReadonlyCommands) > 0 && len(spec.Constraints.AllowCommands) > 0 {
		return TaskResult{
			ExitCode: policy.ExitHarnessErr,
			Status:   "harness_error",
			Output:   "constraints.readonly_commands and constraints.allow_commands are mutually exclusive: a read-only task cannot also enable run_command",
		}
	}

	maxTurns := spec.Constraints.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 8
	}
	budgets, bErr := ResolveBudgets(spec, st.opts, prov)
	if bErr != nil {
		return TaskResult{
			ExitCode: policy.ExitHarnessErr,
			Status:   "harness_error",
			Output:   bErr.Error(),
		}
	}
	maxContextTokens := budgets.CompactionAt
	if spec.Constraints.DeadlineMs > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(spec.Constraints.DeadlineMs)*time.Millisecond)
		defer cancel()
	}

	sysPrompt := spec.SystemPrompt
	if strings.TrimSpace(sysPrompt) == "" {
		sysPrompt = defaultSystemPrompt
	}

	exposed, err := exposedTools(spec.Constraints.Tools, pol)
	if err != nil {
		return TaskResult{ExitCode: policy.ExitHarnessErr, Status: "harness_error", Output: err.Error()}
	}
	exposedSchemas, _ := tools.FilterSchemas(exposed)
	exposedSet := make(map[string]bool, len(exposed))
	for _, n := range exposed {
		exposedSet[n] = true
	}
	disallowed := make(map[string]int)
	disallowLimit := spec.Constraints.MaxDisallowedToolRequests

	// Invariant I2: Freeze prefix at run start (§6.1)
	prefix := compact.PrefixHeader{
		SystemPrompt:    sysPrompt,
		ToolSchemasJSON: tools.SchemasJSON(exposedSchemas),
		RepoSummary:     spec.RepoSummary,
	}
	frozenHash := wireHash(prefix, exposed)

	_ = traceWriter.Emit(map[string]any{
		"t":                  "run_start",
		"run_id":             st.runID,
		"task_id":            spec.TaskID,
		"agent":              spec.Agent,
		"daemon":             "inproc",
		"frozen_prefix_hash": frozenHash[:16],
		"cloud_eligible":     spec.CloudEligible,
		"budgets":            budgets.TraceMap(),
	})

	for _, name := range spec.Constraints.PassEnv {
		if policy.IsSecretEnvName(name) {
			_ = traceWriter.Emit(map[string]any{"t": "env_secret_passed", "run_id": st.runID, "name": name})
		}
	}

	initialPrompt := buildInitialUserPrompt(spec)
	var msgs []compact.Message
	if st.opts.Context != nil {
		msgs = append(msgs, st.opts.Context.Messages...)
	}
	msgs = appendPlain(msgs, compact.Message{Role: "user", Content: initialPrompt})
	defer func() { st.msgs = msgs }()

	compactions := 0
	unknownStopRetries := 0
	var lastError string
	var lastAssistantText string
	lastAssistantTurn := 0
	disabledTools := make(map[string]int)
	toolStrikes := 0
	lastFailKey := ""
	repeatFailCount := 0

	startTurn := 1
	if cp := st.opts.Resume; cp != nil {
		msgs = cp.Msgs
		compactions = cp.Compactions
		startTurn = cp.Turn + 1
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "assistant" && strings.TrimSpace(msgs[i].Content) != "" {
				lastAssistantText = msgs[i].Content
				break
			}
		}
		st.toolErrorsTotal = cp.ToolErrorsTotal
	}
	maxToolErrors := MaxToolStrikes
	if spec.Constraints.MaxConsecutiveToolErrors != nil {
		maxToolErrors = *spec.Constraints.MaxConsecutiveToolErrors
	}
	warnWindow := DefaultTurnWarning
	if spec.Constraints.TurnWarning != nil {
		warnWindow = *spec.Constraints.TurnWarning
	}
	warnNoticeSent := false
	finalNoticeSent := false
	maxTotal := spec.Constraints.MaxTotalTokens
	maxOutput := budgets.MaxOutputTokens
	maxToolCalls := spec.Constraints.MaxToolCallsPerTurn
	lastProviderPromptTokens := 0
	lastProviderMsgLen := 0

	for turn := startTurn; turn <= maxTurns; turn++ {
		if ctx.Err() != nil {
			return ctxResult(ctx, st, turn-1, frozenHash, compactions)
		}
		// Invariant I2: Verify prefix hash has not drifted
		currentHash := wireHash(prefix, exposed)
		if currentHash != frozenHash {
			return TaskResult{
				ExitCode:   policy.ExitHarnessErr,
				Status:     "prefix_violation",
				Output:     "frozen_prefix_hash mutated mid-run",
				Turns:      turn,
				PrefixHash: frozenHash,
			}
		}

		if !spec.Constraints.NoTurnNotices {
			remaining := maxTurns - turn + 1
			if remaining == 1 && !finalNoticeSent {
				finalNoticeSent = true
				notice := "[loom: final turn. Tool calls made now run, but you will not see their results. Reply with your final answer and what is left undone.]"
				msgs = appendPlain(msgs, compact.Message{Role: "user", Content: notice})
				_ = traceWriter.Emit(map[string]any{
					"t":         "turn_notice",
					"turn":      turn,
					"remaining": 1,
					"kind":      "final",
				})
			} else if warnWindow > 1 && remaining == warnWindow && !warnNoticeSent {
				warnNoticeSent = true
				notice := fmt.Sprintf("[loom: %d turns remain of %d. Finish the required steps; put your final answer in the last turn.]", remaining, maxTurns)
				msgs = appendPlain(msgs, compact.Message{Role: "user", Content: notice})
				_ = traceWriter.Emit(map[string]any{
					"t":         "turn_notice",
					"turn":      turn,
					"remaining": remaining,
					"kind":      "warn",
				})
			}
		}

		if k := spec.Constraints.KeepToolResults; k > 0 {
			var elided int
			msgs, elided = compact.ElideOldToolResults(msgs, k)
			if elided > 0 {
				lastProviderPromptTokens = 0
				_ = traceWriter.Emit(map[string]any{"t": "tool_results_elided", "turn": turn, "count": elided, "keep": k})
			}
		}

		// C6: context_tokens = max(len/4 estimate, last provider prompt_tokens + appended messages).
		contextTokens := compact.EstimateTotalTokens(prefix, msgs)
		if lastProviderPromptTokens > 0 && lastProviderMsgLen <= len(msgs) {
			appended := 0
			for _, m := range msgs[lastProviderMsgLen:] {
				appended += compact.EstimateMessageTokens(m)
			}
			if provEst := lastProviderPromptTokens + appended; provEst > contextTokens {
				contextTokens = provEst
			}
		}

		// Invariant I3: Pre-send token compaction preserving prefix and initial user prompt
		var cStats compact.CompactionStats
		msgs, cStats = compact.CompactMessagesWithOptions(prefix, msgs, compact.CompactionOptions{
			MaxContextTokens: maxContextTokens,
			KeepRecentMsgs:   4,
			KeepRecentTokens: budgets.KeepRecentTokens,
			CurrentTokens:    contextTokens,
		})
		if cStats.Compacted {
			compactions += cStats.FoldedCount
			lastProviderPromptTokens = 0
			_ = traceWriter.Emit(map[string]any{
				"t":             "compaction",
				"reason":        "threshold",
				"tokens_before": cStats.TokensBefore,
				"tokens_after":  cStats.TokensAfter,
				"folded":        cStats.FoldedCount,
			})
		}

		// Invariant I3: still over budget after folding => escalate, never send oversized context.
		if maxContextTokens > 0 && cStats.TokensAfter > maxContextTokens {
			reason := fmt.Sprintf("context_over_budget: %d tokens after compaction exceeds max_context_tokens %d", cStats.TokensAfter, maxContextTokens)
			esc := &EscalationPayload{
				T:             "escalation_required",
				Reason:        reason,
				Attempts:      turn,
				LastError:     lastError,
				CloudEligible: spec.CloudEligible,
				TaskSlice:     TaskSlice{SeedSymbols: spec.SeedSymbols, ContextFiles: spec.SeedFiles},
			}
			_ = traceWriter.Emit(map[string]any{
				"t":              "escalation_required",
				"reason":         reason,
				"attempts":       turn,
				"cloud_eligible": spec.CloudEligible,
			})
			return TaskResult{
				ExitCode:    policy.ExitEscalate,
				Status:      "escalation_required",
				Output:      reason,
				Turns:       turn,
				PrefixHash:  frozenHash,
				Compactions: compactions,
				Escalation:  esc,
			}
		}

		_ = traceWriter.Emit(map[string]any{
			"t":                                "turn_start",
			"turn":                             turn,
			"prompt_tokens":                    cStats.TokensAfter,
			"context_tokens_used_for_decision": contextTokens,
			"compacted_this_turn":              cStats.FoldedCount,
			"frozen_prefix_hash":               frozenHash[:16],
			"rendered_prefix_hash":             currentHash[:16],
		})

		resp, err := prov.Chat(ctx, prefix, msgs, maxOutput)
		if err != nil && ctx.Err() != nil {
			return ctxResult(ctx, st, turn, frozenHash, compactions)
		}
		// C7: on context overflow, compact once and retry once.
		if err != nil && providers.IsContextOverflow(err) {
			var oStats compact.CompactionStats
			msgs, oStats = compact.CompactMessagesWithOptions(prefix, msgs, compact.CompactionOptions{
				MaxContextTokens: maxContextTokens,
				KeepRecentMsgs:   4,
				KeepRecentTokens: budgets.KeepRecentTokens,
				CurrentTokens:    contextTokens,
				Force:            true,
			})
			if oStats.Compacted {
				compactions += oStats.FoldedCount
			}
			lastProviderPromptTokens = 0
			_ = traceWriter.Emit(map[string]any{
				"t":             "compaction",
				"reason":        "overflow",
				"tokens_before": oStats.TokensBefore,
				"tokens_after":  oStats.TokensAfter,
				"folded":        oStats.FoldedCount,
			})
			resp, err = prov.Chat(ctx, prefix, msgs, maxOutput)
			if err != nil && ctx.Err() != nil {
				return ctxResult(ctx, st, turn, frozenHash, compactions)
			}
			if err != nil && providers.IsContextOverflow(err) {
				reason := fmt.Sprintf("context_over_budget: provider rejected request after overflow compaction: %v", err)
				esc := &EscalationPayload{
					T:             "escalation_required",
					Reason:        reason,
					Attempts:      turn,
					LastError:     lastError,
					CloudEligible: spec.CloudEligible,
					TaskSlice:     TaskSlice{SeedSymbols: spec.SeedSymbols, ContextFiles: spec.SeedFiles},
				}
				_ = traceWriter.Emit(map[string]any{
					"t":              "escalation_required",
					"reason":         reason,
					"attempts":       turn,
					"cloud_eligible": spec.CloudEligible,
				})
				return TaskResult{
					ExitCode:    policy.ExitEscalate,
					Status:      "escalation_required",
					Output:      reason,
					Turns:       turn,
					PrefixHash:  frozenHash,
					Compactions: compactions,
					Escalation:  esc,
				}
			}
		}
		if err != nil {
			if policy.IsViolation(err) {
				return TaskResult{
					ExitCode:    policy.ExitHarnessErr,
					Status:      "policy_violation",
					Output:      err.Error(),
					Turns:       turn,
					PrefixHash:  frozenHash,
					Compactions: compactions,
				}
			}
			if providers.IsModelNotFound(err) {
				st.reason = "model_not_found"
				return TaskResult{
					ExitCode:    policy.ExitHarnessErr,
					Status:      "model_not_found",
					Output:      err.Error(),
					Turns:       turn,
					PrefixHash:  frozenHash,
					Compactions: compactions,
				}
			}
			if providers.IsAuthError(err) {
				return TaskResult{
					ExitCode:    policy.ExitHarnessErr,
					Status:      "auth_error",
					Output:      err.Error(),
					Turns:       turn,
					PrefixHash:  frozenHash,
					Compactions: compactions,
				}
			}
			return TaskResult{
				ExitCode:    policy.ExitTaskFail,
				Status:      "provider_error",
				Output:      err.Error(),
				Turns:       turn,
				PrefixHash:  frozenHash,
				Compactions: compactions,
			}
		}

		stopReason := providers.NormalizeStopReason(resp.RawStopReason, resp.ToolCalls)
		if resp.StopReason != "" && len(resp.ToolCalls) == 0 {
			stopReason = resp.StopReason
		}

		st.usage.PromptTokens += resp.PromptTokens
		st.usage.CompletionTokens += resp.OutputTokens
		st.usage.TotalTokens = st.usage.PromptTokens + st.usage.CompletionTokens
		st.usage.CacheCreationTokens += resp.CacheCreationTokens
		st.usage.CacheReadTokens += resp.CacheReadTokens
		if resp.PromptTokens > 0 {
			lastProviderPromptTokens = resp.PromptTokens
			lastProviderMsgLen = len(msgs)
		}

		stopEv := map[string]any{
			"t":                 "stop",
			"turn":              turn,
			"reason":            string(stopReason),
			"raw_reason":        resp.RawStopReason,
			"provider":          resp.Provider,
			"prompt_eval_count": resp.PromptEvalCount,
			"prompt_tokens":     resp.PromptTokens,
			"output_tokens":     resp.OutputTokens,
			"total_tokens":      resp.PromptTokens + resp.OutputTokens,
			"cumulative": map[string]any{
				"prompt_tokens": st.usage.PromptTokens,
				"output_tokens": st.usage.CompletionTokens,
				"total_tokens":  st.usage.TotalTokens,
			},
		}
		if resp.CacheCreationTokens > 0 {
			stopEv["cache_creation_tokens"] = resp.CacheCreationTokens
		}
		if resp.CacheReadTokens > 0 {
			stopEv["cache_read_tokens"] = resp.CacheReadTokens
		}
		_ = traceWriter.Emit(stopEv)
		if maxTotal > 0 && st.usage.TotalTokens > maxTotal {
			st.reason = "max_total_tokens"
			return TaskResult{
				ExitCode:    policy.ExitBudget,
				Status:      "budget_exhausted",
				Output:      fmt.Sprintf("token budget exceeded: %d > %d", st.usage.TotalTokens, maxTotal),
				Turns:       turn,
				PrefixHash:  frozenHash,
				Compactions: compactions,
			}
		}
		if maxToolCalls > 0 && len(resp.ToolCalls) > maxToolCalls {
			st.reason = "max_tool_calls_per_turn"
			return TaskResult{
				ExitCode:    policy.ExitBudget,
				Status:      "budget_exhausted",
				Output:      fmt.Sprintf("turn returned %d tool calls, cap %d; rejected", len(resp.ToolCalls), maxToolCalls),
				Turns:       turn,
				PrefixHash:  frozenHash,
				Compactions: compactions,
			}
		}

		// Invariant I1: StopUnknown retries once, then exits 2 if it persists (§6 Table I1)
		if stopReason == providers.StopUnknown {
			unknownStopRetries++
			if unknownStopRetries > 1 {
				return TaskResult{
					ExitCode:    policy.ExitHarnessErr,
					Status:      "unknown_stop_reason",
					Output:      fmt.Sprintf("persistent unknown stop reason %q", resp.RawStopReason),
					Turns:       turn,
					PrefixHash:  frozenHash,
					Compactions: compactions,
				}
			}
			turn-- // retry current turn once
			continue
		}
		unknownStopRetries = 0

		// Never act on tool calls from a truncated/aborted response.
		if len(resp.ToolCalls) > 0 && providers.IsTruncatedOrAborted(resp.RawStopReason) {
			stopReason = providers.RawStopKind(resp.RawStopReason)
			resp.ToolCalls = nil
		}

		switch stopReason {
		case providers.StopError:
			return TaskResult{
				ExitCode:    policy.ExitTaskFail,
				Status:      "model_stop_error",
				Output:      resp.Content,
				Turns:       turn,
				PrefixHash:  frozenHash,
				Compactions: compactions,
			}
		case providers.StopMaxTokens:
			return TaskResult{
				ExitCode:    policy.ExitTaskFail,
				Status:      "max_tokens",
				Output:      strings.TrimRight(resp.Content, "\n") + fmt.Sprintf(maxTokensHint, maxOutput),
				Turns:       turn,
				PrefixHash:  frozenHash,
				Compactions: compactions,
			}
		case providers.StopPaused:
			return TaskResult{
				ExitCode:    policy.ExitTaskFail,
				Status:      "paused",
				Output:      resp.Content,
				Turns:       turn,
				PrefixHash:  frozenHash,
				Compactions: compactions,
			}
		}

		if strings.TrimSpace(resp.Content) != "" {
			lastAssistantText = resp.Content
			lastAssistantTurn = turn
		}
		msgs = append(msgs, compact.Message{
			Role:      "assistant",
			Content:   resp.Content,
			ToolCalls: resp.ToolCalls,
		})

		if len(resp.ToolCalls) == 0 {
			return TaskResult{
				ExitCode:    policy.ExitOK,
				Status:      "success",
				Output:      resp.Content,
				Turns:       turn,
				PrefixHash:  frozenHash,
				Compactions: compactions,
			}
		}

		for _, tc := range resp.ToolCalls {
			if ctx.Err() != nil {
				return ctxResult(ctx, st, turn, frozenHash, compactions)
			}
			argsHash := trace.HashArgs(tc.Arguments)
			callEv := map[string]any{
				"t":         "tool_call",
				"name":      tc.Name,
				"kind":      "builtin",
				"args_hash": argsHash,
			}
			if tc.Name == "run_command" || tc.Name == "job_start" || tc.Name == "run_readonly" {
				if argv, ok := trace.RedactArgv(tc.Arguments); ok {
					callEv["argv"] = argv
				}
			}
			_ = traceWriter.Emit(callEv)

			// §6.1: If a tool failed with tool_unavailable >= 2 times consecutively, short-circuit
			if disabledTools[tc.Name] >= 2 {
				st.lastToolOK = false
				toolStrikes++
				st.toolErrorsTotal++
				unavailMsg := fmt.Sprintf(`{"status":"tool_unavailable","tool":%q,"disabled":true}`, tc.Name)
				_ = traceWriter.Emit(map[string]any{
					"t":                  "tool_result",
					"name":               tc.Name,
					"status":             "tool_unavailable",
					"consecutive":        disabledTools[tc.Name] + 1,
					"is_error":           true,
					"consecutive_errors": toolStrikes,
				})
				msgs = append(msgs, compact.Message{
					Role:       "tool",
					Name:       tc.Name,
					ToolName:   tc.Name,
					ToolCallID: tc.ID,
					Content:    unavailMsg,
				})
				continue
			}

			var res tools.ToolResult
			var toolErr error
			if tools.IsBuiltin(tc.Name) && !exposedSet[tc.Name] {
				res = tools.NotAvailable(tc.Name)
			} else {
				res, toolErr = tools.Execute(ctx, tc.Name, tc.Arguments, pol)
			}
			if toolErr != nil {
				// Invariant I4: Fatal policy violation exits immediately with Exit Code 2
				if policy.IsViolation(toolErr) {
					return TaskResult{
						ExitCode:    policy.ExitHarnessErr,
						Status:      "policy_violation",
						Output:      toolErr.Error(),
						Turns:       turn,
						PrefixHash:  frozenHash,
						Compactions: compactions,
					}
				}
			}

			if res.Escalation != nil {
				esc := &EscalationPayload{
					T:             "escalation_required",
					Reason:        res.Escalation.Reason,
					Attempts:      turn,
					LastError:     lastError,
					CloudEligible: spec.CloudEligible,
					TaskSlice: TaskSlice{
						SeedSymbols:    spec.SeedSymbols,
						ContextFiles:   spec.SeedFiles,
						MinimalContext: res.Escalation.MinimalContext,
						Attempted:      res.Escalation.Attempted,
					},
				}
				_ = traceWriter.Emit(map[string]any{
					"t":              "escalation_required",
					"reason":         esc.Reason,
					"attempts":       esc.Attempts,
					"cloud_eligible": esc.CloudEligible,
				})
				return TaskResult{
					ExitCode:    policy.ExitEscalate,
					Status:      "escalation_required",
					Output:      res.Output,
					Turns:       turn,
					PrefixHash:  frozenHash,
					Compactions: compactions,
					Escalation:  esc,
				}
			}

			if res.IsError {
				lastError = res.Output
				toolStrikes++
				st.toolErrorsTotal++
				key := tc.Name + "\x00" + argsHash
				if key == lastFailKey {
					repeatFailCount++
				} else {
					lastFailKey = key
					repeatFailCount = 1
				}
			} else {
				toolStrikes = 0
				lastFailKey = ""
				repeatFailCount = 0
			}

			if strings.Contains(res.Output, `"status":"tool_unavailable"`) {
				disabledTools[tc.Name]++
				_ = traceWriter.Emit(map[string]any{
					"t":                  "tool_result",
					"name":               tc.Name,
					"status":             "tool_unavailable",
					"consecutive":        disabledTools[tc.Name],
					"is_error":           res.IsError,
					"consecutive_errors": toolStrikes,
				})
			} else {
				delete(disabledTools, tc.Name)
				ev := map[string]any{
					"t":                  "tool_result",
					"name":               tc.Name,
					"bytes_raw":          res.BytesRaw,
					"bytes_passed":       res.BytesPassed,
					"truncated":          res.Truncated,
					"is_error":           res.IsError,
					"consecutive_errors": toolStrikes,
				}
				if res.ExitCode != nil {
					ev["exit_code"] = *res.ExitCode
					ev["timed_out"] = res.TimedOut
				}
				_ = traceWriter.Emit(ev)
			}

			if res.ViolationKind != "" {
				_ = traceWriter.Emit(map[string]any{
					"t":    "policy_violation_recovered",
					"kind": res.ViolationKind,
					"tool": tc.Name,
				})
			}
			st.lastToolOK = !res.IsError
			toolContent := res.Output
			if res.IsError && repeatFailCount >= 2 {
				toolContent += fmt.Sprintf("\n[loom: this exact call failed %d times in a row; change the command or approach]", repeatFailCount)
			}
			if res.IsError && maxToolErrors > 1 && toolStrikes == maxToolErrors-1 {
				toolContent += fmt.Sprintf("\n[loom: %d consecutive tool errors; the run ends at %d. A successful tool call resets the count.]", toolStrikes, maxToolErrors)
			}

			msgs = append(msgs, compact.Message{
				Role:       "tool",
				Name:       tc.Name,
				ToolName:   tc.Name,
				ToolCallID: tc.ID,
				Content:    toolContent,
			})
			if countedRefusals[res.ViolationKind] {
				disallowed[tc.Name]++
				if disallowLimit != nil && disallowed[tc.Name] > *disallowLimit {
					st.reason = "constraint_failure"
					return TaskResult{
						ExitCode:    policy.ExitTaskFail,
						Status:      "constraint_failure",
						Output:      fmt.Sprintf("tool %s refused %d times (limit %d); last_error=%s", tc.Name, disallowed[tc.Name], *disallowLimit, res.Output),
						Turns:       turn,
						PrefixHash:  frozenHash,
						Compactions: compactions,
					}
				}
			}
			if maxToolErrors > 0 && toolStrikes >= maxToolErrors {
				return TaskResult{
					ExitCode:    policy.ExitTaskFail,
					Status:      "tool_error_strikes",
					Output:      fmt.Sprintf("%d consecutive tool errors; last_error=%s", toolStrikes, lastError),
					Turns:       turn,
					PrefixHash:  frozenHash,
					Compactions: compactions,
				}
			}
		}

		if st.opts.OnCheckpoint != nil {
			st.opts.OnCheckpoint(Checkpoint{
				RunID:           st.runID,
				Spec:            spec,
				Turn:            turn,
				Msgs:            append([]compact.Message(nil), msgs...),
				Usage:           st.usage,
				Compactions:     compactions,
				Baseline:        st.baseline,
				JobIDs:          st.jobIDs(),
				ToolErrorsTotal: st.toolErrorsTotal,
			})
			_ = traceWriter.Emit(map[string]any{"t": "checkpoint", "turn": turn, "run_id": st.runID})
		}
	}

	return TaskResult{
		ExitCode:          policy.ExitTaskFail,
		Status:            "max_turns_exhausted",
		Output:            fmt.Sprintf("max turns (%d) exhausted; last_error=%s", maxTurns, lastError),
		Turns:             maxTurns,
		PrefixHash:        frozenHash,
		Compactions:       compactions,
		PartialOutput:     lastAssistantText,
		PartialOutputTurn: lastAssistantTurn,
		LastError:         lastError,
		TurnsUsed:         maxTurns,
		MaxTurns:          maxTurns,
	}
}

func buildInitialUserPrompt(spec TaskSpec) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(spec.Instruction))
	if len(spec.SeedFiles) > 0 {
		b.WriteString("\n\nSeed files: ")
		b.WriteString(strings.Join(spec.SeedFiles, ", "))
	}
	if len(spec.SeedSymbols) > 0 {
		b.WriteString("\nSeed symbols: ")
		b.WriteString(strings.Join(spec.SeedSymbols, ", "))
	}
	if strings.TrimSpace(spec.ErrorTrace) != "" {
		b.WriteString("\nError trace:\n")
		b.WriteString(strings.TrimSpace(spec.ErrorTrace))
	}
	return b.String()
}

const maxTokensHint = "\n[loom: response truncated at max_output_tokens=%d; raise --max-output-tokens or LOOM_MAX_OUTPUT_TOKENS, or prefer smaller edits]"

// resolveMaxOutputTokens picks the per-response output cap: task spec, then
// LOOM_MAX_OUTPUT_TOKENS, then providers.DefaultMaxOutputTokens. (The CLI flag
// is overlaid onto the spec before this runs, so flag > spec > env > default.)
func resolveMaxOutputTokens(fromSpec int) int {
	if fromSpec > 0 {
		return fromSpec
	}
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("LOOM_MAX_OUTPUT_TOKENS"))); err == nil && v > 0 {
		return v
	}
	return providers.DefaultMaxOutputTokens
}
