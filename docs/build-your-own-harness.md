# Build your own harness around loom

Loom is a leaf executor: your harness hands it one bounded task, reads one result, and decides what to do next. This page is the short path. The full machine contract is [contract.md](contract.md); every field below is derived from the code and the `file:line` citations there are the source of truth.

Two integration styles:

1. **Subprocess (recommended).** Run `loom run` and read the exit code plus the JSON on stdout. No Go needed on your side.
2. **Go import.** The packages under `pkg/` are importable (see [below](#importable-go-packages)); there is no `internal/` directory.

## 1. Discover features

```bash
loom capabilities --json
```

Prints one JSON object (`cmd/loom/main.go`, `capabilitiesMap`; contract section 2). Top-level keys: `schema_version`, `version`, `commit`, `harness`, `subcommands`, `spec_version`, `invariants`, `builtin_tools`, `providers`, `default_models`, `exit_codes`, `agents_md_autoload`, `context_continuation`, `loop_mode`, `capability_restriction`, `read_only_commands`, `readonly_commands`, `tool_result_cap`, `keep_tool_results`. Gate your harness on keys, not on version strings; ignore unknown keys.

`exit_codes` is `{"ok":0,"task_failure":1,"harness_or_policy_error":2,"escalation_required":3,"budget_exhausted":4,"interrupted":130}`.

## 2. Send a task: `task.json`

```json
{
  "schema_version": 1,
  "task_id": "demo-1",
  "agent": "my-harness",
  "instruction": "Say hello.",
  "constraints": { "max_turns": 2, "allow_commands": [], "tools": ["read_file", "escalate"] }
}
```

Struct: `TaskSpec` / `TaskConstraints` (`pkg/engine/engine.go`). Unknown fields are ignored. Other keys include `seed_files`, `error_trace`, `cloud_eligible`, `context_in` / `context_out`, and constraints such as `deadline_ms`, `max_total_tokens`, `read_globs` / `write_globs`, `max_consecutive_tool_errors`, `readonly_commands`. `run_command` is only offered when `allow_commands` is non-empty.

```bash
loom run --task-file task.json --workspace ./ws --provider mock --trace run.jsonl --json
echo $?
```

`--provider mock` replies `mock task complete` with no network and no key, which makes it the right provider for testing your harness.

## 3. Read the result: `TaskResult`

With `--json`, stdout is one `TaskResult` object (`pkg/engine/engine.go`, contract section 3). Real output of the command above:

```json
{"schema_version":1,"exit_code":0,"status":"success","output":"mock task complete","turns":1,"prefix_hash":"5d53c169b6cbcc11a01c6453fb737f41b36077631e451ec9e21b35ff8bb7fb88","compactions":0,"run_id":"ed4e0fdf26c2e8ee","usage":{"prompt_tokens":288,"completion_tokens":0,"total_tokens":288},"files_changed":{"added":[],"modified":[],"deleted":[],"truncated":false},"user_turn":1,"cumulative_usage":{"prompt_tokens":288,"completion_tokens":0,"total_tokens":288}}
```

The process exit code equals `exit_code`. Key off `exit_code`; `status` is an open set (`success`, `max_turns_exhausted`, `budget_exhausted`, `tool_error_strikes`, `constraint_failure`, `policy_violation`, `model_not_found`, ...) and unknown values must be treated as opaque. `files_changed` lists what the run added, modified or deleted in the workspace.

## 4. Exit codes

| Code | Meaning | What your harness does |
|---|---|---|
| 0 | `ok`: task completed | Take `output` and `files_changed` |
| 1 | `task_failure`: provider error, `max_turns` exhausted, `constraint_failure`, `tool_error_strikes` (only when `--max-consecutive-tool-errors` is set) | Retry, or inspect `status` / `last_error` / `partial_output` |
| 2 | `harness_or_policy_error`: bad flags, missing key, unknown model id, run lock held, or a fatal policy violation (deny glob, PHI refusal, path escape in PHI mode) | Fix the call; do not blindly retry |
| 3 | `escalation_required`: the model called the `escalate` tool | stdout is an `EscalationPayload`, not a `TaskResult` |
| 4 | `budget_exhausted`: token, deadline or tool-call budget | Raise the budget or split the task |
| 130 | `interrupted` (SIGINT/SIGTERM) | `loom resume <trace>` continues the run |

**Escalate = exit 3.** The model gives up on purpose. stdout carries the payload itself, with or without `--json`: `schema_version`, `t` (`"escalation_required"`), `reason`, `attempts`, `last_error`, optional `patch` / `branch`, `cloud_eligible`, and `task_slice` (`seed_symbols`, `context_files`, `minimal_context`, `attempted`, `artifact_path`). A typical harness hands the payload to a stronger model or a human.

## 5. Trace events (`--trace run.jsonl`)

One JSON object per line, file mode 0600, append-only; every event carries `schema_version` and `t` (`pkg/trace/trace.go`, contract section 4). Event types: `run_start`, `turn_start`, `provider_retry`, `provider_switch`, `compaction`, `compaction_reinject`, `stop`, `tool_call`, `tool_result`, `policy_violation_recovered`, `escalation_required`, `checkpoint`, `turn_notice`, `done`. Exactly one `done` is written on every exit path. Argument values are never traced, only `args_hash` (plus a redacted `argv` for command tools). Ignore unknown `t` values.

Two events matter most for a harness:

- `policy_violation_recovered` with `kind` one of `allowlist`, `eval_flag`, `path_not_allowed`, `path_escape`, `malformed`, `tool_not_available`. The run continued; your harness is the place to record or audit the attempt. `path_escape` is recoverable outside PHI mode (`pkg/policy/policy.go`, `escapeKind`).
- `done` with `status`, `exit_code`, `turns`, `wall_ms`, `usage`, `tool_errors_total`.

Loom is not an OS sandbox. File tools are confined to `--workspace` and the read/write globs, but `run_command` / `job_start` children run with the user's permissions. Run loom inside the sandbox you need (container, separate user, read-only mounts).

## 6. Longer-lived use

- **Conversation context.** `--context-in` / `--context-out` (`loom.context.v1`) continue a conversation across separate runs, including across providers (contract, "Conversation context").
- **Loop mode.** `loom serve --bus-dir DIR --name ID` keeps one loom alive and talks over the `nexus.filebus` v1 directory format: you send `loom.task` / `loom.inject` / `loom.extract` / `loom.stop`, it answers `loom.result`, `loom.extracted`, `loom.state` and `job` (contract, "Loop mode").

## Importable Go packages

Module `github.com/choilab-jefferson/nexus.loom`, Go 1.22, stdlib only. All of `pkg/` is public:

| Package | Use it for |
|---|---|
| `pkg/filebus` | Standalone client for the `nexus.filebus` v1 bus: `Open`, `Bus.Send`, `Bus.Unacked`, `Bus.Ack`, `Bus.Body`, `Bus.WriteBlob`, `Bus.Register` / `Heartbeat` / `Unregister`, `Bus.StartNotify`. Use it to talk to `loom serve` without shelling out |
| `pkg/engine` | `TaskSpec`, `TaskConstraints`, `TaskResult`, `EscalationPayload`, and `RunTask` / `RunTaskWithOptions` to run the agent loop in-process |
| `pkg/policy` | `PolicyConfig`, `DefaultPolicyConfig`, `ViolationError` / `ViolationKind`, the `Exit*` constants |
| `pkg/providers` | `Provider` implementations, `ResolveAPIKey`, `NormalizeStopReason`, `RedactSecret` |
| `pkg/trace` | JSONL `Writer` (`NewFileWriter`, `NewWriter`), `RedactArgv`, `HashArgs` |
| `pkg/compact` | Message types and prefix-preserving compaction |
| `pkg/tools` | The built-in tool implementations |

`cmd/loom` is the CLI (package `main`) and is not importable. The JSON shapes in this page and in [contract.md](contract.md) are the versioned surface (`schema_version`); the contract makes no such promise for Go signatures in `pkg/`, so prefer the subprocess style unless you need in-process control.
