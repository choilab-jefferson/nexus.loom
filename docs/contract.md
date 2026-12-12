# Loom machine contract (schema_version 1)

Consumers (for example nexus.lite) pin to this document. Everything here is derived from code; the
`file:line` citations are the source of truth if the two ever disagree.

## Versioning rules

- Three documents carry an integer `schema_version`: the `capabilities --json` object, the
  `TaskResult` / `EscalationPayload` JSON (`--json`, exit 3), and every trace JSONL event (`--trace`).
  All are `1` today. They are separate constants (`engine.SchemaVersion`, `trace.SchemaVersion`,
  `capabilitiesMap`) so they can move independently.
- Additive changes (new optional key, new event type, new `status` string) keep the version.
  Removing or renaming a key, or changing a type or meaning, bumps it.
- Consumers must ignore unknown keys and unknown trace event types `t`.
- A missing `schema_version` means a binary older than this document; treat it as `1`.

## 1. Exit codes

Constants: `pkg/policy/policy.go:15-22`. Names map: `cmd/loom/main.go:130` (`exitCodeNames`).

| Code | `exit_codes` key | Meaning |
|---|---|---|
| 0 | `ok` | Success |
| 1 | `task_failure` | Task failure (provider error, max turns, `tool_error_strikes` when `--max-consecutive-tool-errors` is set, `repeated_call` when `--max-repeat-calls` is set, `constraint_failure`, `output_schema_invalid`, `empty_response`, ...) |
| 2 | `harness_or_policy_error` | Harness invariant or fatal policy violation (deny glob, PHI refusal, path escape in PHI mode), bad flags |
| 3 | `escalation_required` | Model called `escalate`; `EscalationPayload` JSON on stdout |
| 4 | `budget_exhausted` | Token, deadline or tool-call budget exhausted |
| 130 | `interrupted` | SIGINT / SIGTERM |

### Run locks (parallel runs)

`run`, prompt mode and `resume` take an advisory `flock(LOCK_EX|LOCK_NB)` on the `--trace` file (when non-empty) for the whole run. If another live loom process holds it, loom prints one line to stderr (`loom: trace <abs> is in use by another loom process (parallel runs need distinct --trace)`) and exits 2. The workspace is not locked: parallel runs may share one `--workspace` (a team working in one project directory). Instead `write_file` and `edit_file` take an exclusive advisory `flock` on the file they write, for the whole write (`edit_file`: read, replace and write under one lock), waiting up to 30 s while another process writes the same file (then a tool error `<path> is being written by another process; try again`). Reads take no lock. The kernel releases locks on process death; no lock files are created. Unix only (build tag `unix`); a no-op on other platforms. Code: `cmd/loom/lock*.go`, `pkg/tools/filelock*.go`.

### Write tools

After earendil-works/pi (`packages/coding-agent/src/core/tools/edit.ts`, `edit-diff.ts`), plus a stale-write guard.

- `edit_file {path, edits: [{target, replacement}, ...]}` (legacy top-level `target`/`replacement`, and `oldText`/`newText` or `old_text`/`new_text` inside a block, are accepted). Under the file's write lock loom reads the file as it is now, finds every block, and writes once. Each `target` must occur exactly once: exact match first (CRLF and a BOM ignored), else a tolerant match that ignores trailing whitespace and maps typographic quotes, dashes and special spaces to ASCII (a tolerant match that ends a line also replaces that line's trailing whitespace). All blocks are matched against the current file, not against each other's results. Errors change nothing: `the target|edits[i] in <path> is empty`, `<target|edits[i]> not found in <path>: it must match the file exactly, including whitespace and line breaks (read the file again)`, `found N occurrences of <target|edits[i]> in <path>; a target must be unique: add more context around it`, `edits[a] and edits[b] overlap in <path>: ...`, `no change in <path>: ...`. Only the matched bytes are replaced; a BOM, CRLF endings and untouched bytes are kept, and newlines in a replacement take the file's line ending (CRLF when most lines use it). Success: `edited <path>: replaced N block(s)` followed by a unified diff (3 context lines). `edit_file` does not create files.
- `write_file {path, content}` creates a file, or replaces an existing one only when this run has seen its current content: the run records the sha256 of each file it reads (`read_file`) or writes, and before overwriting loom re-reads the file under its lock and compares. Refusals: `<path> exists and was not read in this run: read it first, or change it with edit_file`, `<path> changed since you read it (another process wrote it): read it again before overwriting, or use edit_file`. Success: `wrote N bytes to <path> (created|replaced)`. The record lives for one process (a `resume` starts empty).

### Read tool (`read_file`)

Line count counts text lines (`wc -l` counts newline characters and is one less when a file has no trailing newline); a final `\n` terminates the last line and does not add a phantom empty line, an empty file has 0 lines, and CRLF `\r` is stripped in displayed entries. Numbered lines use `N: <text>`, followed by one `[loom: ...]` footer line:

- Empty file: `[loom: empty file, 0 lines]`
- `start_line` past end: `[loom: start_line K is past the end; file has N lines]`
- More lines remain: `[loom: lines A-B of N; continue with start_line=B+1]`
- End reached with trailing newline: `[loom: lines A-B of N; file ends with a newline]`
- End reached without trailing newline: `[loom: lines A-B of N; no newline at end of file]`
- CRLF files append `; CRLF line endings` inside the closing bracket (e.g. `[loom: lines 1-3 of 3; file ends with a newline; CRLF line endings]`).

Several files in one call: `read_file {paths: [...]}` (with or without `path`, which is read first). Each entry is a workspace path or a glob pattern (`*`, `?`, `[...]`; `*` does not cross `/`, no `**`; matches sorted, directories skipped). Every file is read whole as `read_file {path}` reads it (same confinement, deny and read globs, PHI rules, 400-line cap, footer, and the stale-write record) under a `--- <path> ---` header, in the given order, duplicates once. At most 8 files are read per call; the rest are named in a final `[loom: N more files not read (limit 8 per call): a, b, ...]` line. A glob pattern that is absolute or contains `..` is refused before expansion (`path_escape`, fatal under PHI), so no name outside the workspace is listed; glob matches that policy refuses (deny or read globs, symlinks out of the workspace) are skipped without being named and counted in `[loom: N glob matches skipped by workspace policy]`. A pattern with no readable match shows `error: no readable files match this pattern` under its header. An explicit path behaves as in `then_read`: a recoverable refusal or a missing file shows the `read_file` error text and sets `violation_kind`; a fatal one (deny patterns, escape under PHI) is fatal. Caps: each file section is clamped by `max_output_bytes` like a single result, and the whole result by `max_output_bytes` times the number of files read (bounded by 262144), so several small files are not squeezed into one cap. `start_line`/`end_line` apply only to the single-path form. `path` or `paths` is required (`read_file needs path or paths`, recoverable).


## 2. `loom capabilities --json`

Built by `capabilitiesMap()` (`cmd/loom/main.go:160`). Always a JSON object.

| Key | Type | Notes |
|---|---|---|
| `schema_version` | int | `1` |
| `version` | string | Same ldflags value as `loom version` (`cmd/loom/version.go:11`); `"dev"` when unstamped |
| `commit` | string | Same ldflags value as `loom version`; `"unknown"` when unstamped |
| `harness` | string | `"loom"` |
| `context_continuation` | object | `schema` (`loom.context.v1`), `flags`, `task_keys`, `stdio`, `broken_rule`. Present from v0.2.3. |
| `subcommands` | array | `run`, `resume`, `serve`, `capabilities`, `models`, `version` (additive) |
| `loop_mode` | object | `bus_format` (`nexus.filebus`), `bus_version` (1), `kinds` (message kinds loom handles or emits), `command`. Additive; see "Loop mode". |
| `default_models` | object | provider -> default model id (additive); `LOOM_MODEL` / `--model` override |
| `spec_version` | string | `"0.1"` |
| `invariants` | string[] | `I1`..`I4` |
| `builtin_tools` | string[] | Built-in tool names, sorted; includes `job_kill`, `job_log`, `job_start`, `job_status`, `job_wait` (additive, see "Background jobs"), `run_script` (see "run_script and then_read") and `fetch_url` (listed always, exposed to the model only with `--allow-fetch`; see "Web fetch") |
| `providers` | string[] | Accepted `--provider` values (`mock2` = a second mock for cross-provider tests) |
| `agents_md_autoload` | bool | |
| `token_file` | object | `flag` (`--token-file`), `default` (`"none"`: no key file is read unless the flag is given), `note`. Additive. |
| `capability_restriction` | object | `flags`, `task_keys`, `refusal_kinds`, `terminal_status` (`constraint_failure`), `note`. Additive; see "Capability restriction" below. |
| `exit_codes` | object | name -> int, table above |
| `fetch_url` | object | `tool` (`fetch_url`), `flag` (`--allow-fetch`), `task_key` (`constraints.fetch_domains`), `default` (`off`), `entries`, `layers`, `method` (`GET`), `scheme` (`https`), `redirects`, `private`, `phi`, `cookies` (`false`), `auth` (`false`), `cap`, `trace`. Additive. See "Web fetch". |
| `read_only_commands` | bool | `true` when `run_readonly` exists. Additive, from v0.3.0. |
| `fallback_model` | object | `flag` (`--fallback-model`), `task_key` (`constraints.fallback_models`), `format` (`PROVIDER:MODEL`), `default` (`[]`), `switch_on`, `phi`, `trace_event` (`provider_switch`). Additive. See "Provider fallback". |
| `readonly_commands` | object | `tool` (`run_readonly`), `task_key` (`constraints.readonly_commands`), `default` (`off`), `enable` (executables that can be enabled: `git`, `glab`), `allowlist` (executable -> allowed argv shapes), `shell` (`false`), `env`. Additive, from v0.3.0. See "Read-only commands". |
| `open_wrapper` | object | `flag` (`--open-wrapper`), `task_key` (`constraints.open_wrappers`), `default` (`[]`), `openable` (`make`, `npm`, `npx`, `uvx`), `always_closed` (`dash`, `bash`, `eval`, `exec`, `fish`, `sh`, `su`, `sudo`, `zsh`), `layers`, `allowlist`, `trace_event` (`run_start.open_wrappers`). Additive. See "Opening wrappers". |
| `tool_result_cap` | object | `task_key` (`constraints.max_tool_result_bytes`), `flag` (`--max-tool-result-bytes`), `default` (4096), `min` (256), `max` (262144), `marker`. Additive. |
| `compaction` | object | `task_key` (`constraints.compaction`), `flag` (`--compaction`), `default` (`fold`), `modes` (`fold`, `summarize`), `trace_event`, `note`. Additive. |
| `keep_tool_results` | object | `task_key` (`constraints.keep_tool_results`), `flag` (`--keep-tool-results`), `default` (0 = keep all), `elided` (stub format). Additive. |

Pinned by `cmd/loom/capabilities_test.go`.

## 3. TaskResult JSON (`--json`)

Struct: `pkg/engine/engine.go:120` (`TaskResult`), printed by `runAndReport` (`cmd/loom/main.go`, `res` marshalled
when `--json`). Exit code of the process equals `exit_code`.

| Key | Type | Notes |
|---|---|---|
| `schema_version` | int | `1` |
| `exit_code` | int | Table in section 1 |
| `status` | string | Open set: `success`, `max_turns_exhausted`, `budget_exhausted`, `interrupted`, `escalation_required`, `provider_error`, `auth_error`, `model_stop_error`, `unknown_stop_reason`, `max_tokens`, `empty_response`, `tool_error_strikes`, `repeated_call`, `constraint_failure`, `output_schema_invalid`, `policy_violation`, `prefix_violation`, `model_not_found`, `harness_error`, `paused`. Key off `exit_code`; treat unknown statuses as opaque. |
| `output` | string | Final assistant text or error message |
| `turns` | int | |
| `prefix_hash` | string | |
| `compactions` | int | |
| `escalation` | object, optional | `EscalationPayload`; present when `exit_code` is 3 |
| `run_id` | string, optional | |
| `usage` | object | `prompt_tokens`, `completion_tokens`, `total_tokens` (ints), optional `cache_creation_tokens`, `cache_read_tokens`, `reasoning_tokens` (omitted when zero; see Usage below), `pkg/engine/engine.go:205` |
| `user_turn` | int | 1-based user-turn index of this call within its context (1 for a fresh run). Additive. |
| `cumulative_usage` | object | Same shape as `usage`: prior user turns from `--context-in` plus this call. `usage` is THIS call only; budgets (`--max-total-tokens`, deadline, tool calls) apply per call. Additive. |
| `context_path` | string, optional | The `--context-out` file, when one was written (not set for `-`). |
| `partial_output` | string, optional | On `max_turns_exhausted`: the last non-empty assistant text of the run (empty if none). Additive. |
| `partial_output_turn` | int, optional | On `max_turns_exhausted`: 1-based turn index from which `partial_output` came (0 if none). Additive. |
| `last_error` | string, optional | On `max_turns_exhausted`: the last tool error observed (empty if none). On `output_schema_invalid`: the last validation error. Additive. |
| `turns_used` | int, optional | On `max_turns_exhausted`: turns executed before hitting the cap. Additive. |
| `max_turns` | int, optional | On `max_turns_exhausted`: the configured `--max-turns` cap. Additive. |
| `stop_class` | string | Stable class of `status` (enum and table below). Additive; `schema_version` stays 1. |
| `retryable` | bool | `true` when the same task, unchanged, may succeed on another attempt. Additive; `schema_version` stays 1. |
| `files_changed` | object | `added`, `modified`, `deleted` (sorted, workspace-relative, slash paths; always arrays, empty when nothing changed) and `truncated` (bool). Additive; `schema_version` stays 1. See below. |

**`stop_class` / `retryable` table.** One table, `pkg/engine/stopclass.go` (`Classify`), pinned by `TestStopClassTable` (`pkg/engine/stopclass_test.go`). `retryable` is `true` for limits, provider or model hiccups and interruption (another attempt may succeed); `false` for success, deterministic failures (policy, config, auth, refused capability, usage error) and an escalation, which needs a human decision. An unknown status maps to `unknown` / `false`. Stop classes are a stable enum: new classes are additive, renames are breaking.

| `status` | `stop_class` | `retryable` |
|---|---|---|
| `success` | `success` | false |
| `max_turns_exhausted` | `max_turns` | true |
| `max_tokens` | `max_tokens` | true |
| `budget_exhausted` | `budget` (`timeout` when the wall-clock deadline hit, trace `done.reason` `deadline`) | true |
| `interrupted` | `interrupted` | true |
| `empty_response` | `empty_response` | true |
| `provider_error`, `model_stop_error`, `unknown_stop_reason` | `provider_error` | true |
| `paused` | `paused` | true |
| `repeated_call` | `loop` | true |
| `tool_error_strikes` | `tool_errors` | true |
| `output_schema_invalid` | `output_schema` | true |
| `constraint_failure` | `constraint` | false |
| `policy_violation` | `policy_violation` | false |
| `escalation_required` | `escalation` | false |
| `auth_error`, `model_not_found` | `config_error` | false |
| `harness_error`, `prefix_violation` | `harness_error` | false |

The same two keys appear on the trace `done` event, on the exit-3 `EscalationPayload` (always `escalation` / `false`) and on loop-mode `loom.result` messages. A usage or config error that exits 2 before a run starts prints no JSON; treat exit 2 as `harness_error` / not retryable.

`files_changed`: computed by snapshotting path+size+mtime+mode of regular files and symlinks in the workspace at first start and at the end (`.git` skipped; symlinks are recorded themselves, never followed). A size/mtime/mode change = `modified`. Total entries across the three lists are capped at 1000, and the snapshot walk at 20000 files; `truncated` is true when either cap hit. The baseline is stored in the checkpoint (`<trace>.ckpt`, `checkpoint.baseline`), so `loom resume` reports changes since the original start. Old checkpoints without a baseline still resume; their baseline is a snapshot taken at resume time (earlier changes are not reported). Loom's own files are excluded when they resolve inside the workspace: the `--trace` file, `<trace>.ckpt`, `<trace>.lock`, and checkpoint temp files (`.ckpt-*`) in the trace directory.

On exit 3 the process prints the `EscalationPayload` itself (not the full `TaskResult`) to stdout, with or
without `--json` (`cmd/loom/main.go`, `runAndReport`). Struct: `pkg/engine/engine.go:103`. Keys:
`schema_version`, `t` (`"escalation_required"`), `stop_class`, `retryable`, `reason`, `attempts`, `last_error`, `patch`, `branch`
(the last three optional), `cloud_eligible`, `task_slice` (`seed_symbols`, `context_files`,
`minimal_context`, `attempted`, `artifact_path`; `pkg/engine/engine.go:94`).

Pinned by `TestSchemaVersionOnResultAndTrace` (`pkg/engine/stopreason_test.go`).

## 4. Trace JSONL (`--trace <file>`)

One JSON object per line, file mode 0600, append-only. `pkg/trace/trace.go` (`Emit`) stamps
`schema_version` on every event. `t` is the event type. Emit sites are in `pkg/engine/engine.go`.

| `t` | Keys besides `t` and `schema_version` |
|---|---|
| `run_start` | `run_id`, `task_id`, `agent`, `daemon`, `frozen_prefix_hash`, `cloud_eligible`, `open_wrappers` (the effective opened-wrapper names; `[]` when none), `budgets` (`{context_window, max_output_tokens, reserve_tokens, compaction_at, keep_recent, source}`) |
| `turn_start` | `turn`, `prompt_tokens`, `context_tokens_used_for_decision`, `compacted_this_turn`, `frozen_prefix_hash`, `rendered_prefix_hash` |
| `provider_retry` | `provider`, `status` (HTTP code that triggered the retry: 429 or 5xx), `attempt` (1-based retry number within one provider call), `wait_s` (seconds waited before the retry), `retry_after` (bool: the wait came from a `Retry-After` header) |
| `provider_switch` | `from`, `to` (`provider:model` that failed / now serving), `reason` (`model_not_found`, `rate_limited`, `server_error`, `transport_error`), `status` (HTTP code, omitted when none), `max_output_tokens` and `compaction_at` (budgets after the switch; `budgets_error` instead when they could not be resolved for the fallback). At most one per fallback step; see "Provider fallback" |
| `compaction` | `reason` (`"threshold"` \| `"overflow"`), `tokens_before`, `tokens_after`, `target_tokens` (the low watermark a threshold compaction folds down to: 80% of `compaction_at`), `folded`, `reasoning_dropped` (only when non-zero: assistant messages whose kept reasoning was dropped first), `mode` (`"fold"` \| `"summarize"`: `summarize` only when `--compaction summarize` produced a summary), optional `summary_prompt_tokens` / `summary_output_tokens` (the extra summary call, when one was made) and `summary_error` (that call failed or returned nothing: the compaction fell back to `fold`) |
| `compaction_reinject` | `turn`, `bytes` (injected stdout bytes, after the cap; 0 if nothing was injected), `exit_code` (the `--on-compact-cmd` exit status; `-1` = refused by policy, killed or not started). Emitted once after each compaction that folded messages, only when `--on-compact-cmd` is set |
| `stop` | exactly one per model turn: `turn` (1-based), `reason` (normalized, see below), `raw_reason`, `provider`, `prompt_eval_count`, `prompt_tokens`, `output_tokens`, `total_tokens` (this turn), `cumulative` (`prompt_tokens`, `output_tokens`, `total_tokens` after this turn), optional `cache_creation_tokens`, `cache_read_tokens`, `reasoning_tokens` (this turn, only when >0) |
| `tool_call` | `name`, `kind`, `args_hash`; `read_file` with `paths` additionally `paths_n` (number of entries, never the names); `run_command`, `run_script`, `job_start` and `run_readonly` additionally `argv` (for `run_script`: interpreter + script path + args) (array of strings, redacted: secret-named `KEY=value` and `--token`/`--password`/`--api-key`-style flag values (`--f x` or `--f=x`) become `***`, `Bearer <tok>` becomes `Bearer ***`; capped at 64 elements, 256 bytes each, ~4 KiB total, a final `...[truncated]` element marks a cut; `args_hash` is still over the unredacted args) |
| `tool_result` | `name`, `is_error` (bool), `consecutive_errors` (int), plus `status` + `consecutive` (tool unavailable) or `bytes_raw`, `bytes_passed`, `truncated`; `run_command`, `run_script` and `run_readonly` additionally `exit_code` (int; `-1` = killed by signal/timeout or not started), `timed_out` (bool) |
| `policy_violation_recovered` | `kind` (`allowlist` \| `eval_flag` \| `path_not_allowed` \| `path_escape` \| `malformed` \| `tool_not_available`), `tool` (`run_command`, `run_script`, `job_start` or `run_readonly` for `allowlist`/`eval_flag`/`malformed`; the refused tool for the other kinds). Non-allowlisted argv0, shell wrapper or interpreter eval flag: returned to the model as a tool error (counted toward `--max-consecutive-tool-errors` when set). A command call with a missing or empty `argv` (`malformed`) is likewise a tool error that states the expected shape, counted toward the same limit. A file-tool path outside the workspace or a write through a symlink (`path_escape`) is returned to the model as a tool error and traced, and the run continues: the OS sandbox around loom is the hard boundary and the host records the attempt from the trace. In PHI mode a path escape stays fatal (`policy_violation`, exit 2), as do PHI cloud refusals and deny-pattern matches. |
| `output_validation` | only with `--output-schema`; one per final answer: `turn`, `attempt` (1-based), `ok` (bool), and on failure `error` (the violations fed back to the model) and `will_retry` (bool) |
| `text_tool_call` | `turn`, `name` (first called tool), `nudge` (1-based), `limit`. One per nudge: the model replied with no native tool calls but its whole content was a tool call written as text (see "Text-formatted tool calls") |
| `empty_reply` | `turn`, `nudge` (1-based), `limit`. One per nudge: the model replied with no native tool calls and empty content (see "Empty replies") |
| `output_truncated` | `turn`, `count` (1-based), `limit`, `max_output_tokens`. One per recovered truncation: the response was cut off at `max_output_tokens` (stop reason `max_tokens`), its tool calls were NOT executed, and the run continues (see "Truncated responses") |
| `escalation_required` | `reason`, `attempts`, `cloud_eligible` |
| `repeated_call` | `turn`, `name`, `args_hash`, `count`, `limit`. Emitted once, just before a run ends with status `repeated_call` (`--max-repeat-calls`). |
| `checkpoint` | `turn`, `run_id` |
| `turn_notice` | `turn`, `kind` (`"warn"` \| `"final"` \| `"steer"`). `warn`/`final` also carry `remaining`: emitted when `--turn-warning W` (default 5; `0` disables warn only) or final turn is reached unless `--no-turn-notices` is set; when `max_turns < W`, only the final-turn notice fires. `steer` (loop mode only) carries `count` and `bytes` of the `loom.steer` messages appended before the model call of `turn`; never the text; not affected by `--no-turn-notices`. |
| `done` | `status`, `stop_class`, `retryable` (see section 3), `exit_code`, `turns`, `wall_ms`, `run_id`, `usage`, `tool_errors_total`, optional `reason`, `error`; on `max_turns_exhausted`, also `turns_used`, `max_turns`, `partial_output_bytes`, `last_tool_ok` |

Normalized stop `reason` set (`pkg/providers/providers.go:RawStopKind`; tool calls present always yield `tool_use`):

| `reason` | Raw values (case-insensitive) |
|---|---|
| `end_turn` | OpenAI `stop`; Anthropic `end_turn`, `stop_sequence`; Gemini `STOP`; Ollama `stop`; `eos`, `completed`, `finish` |
| `tool_use` | OpenAI `tool_calls`/`function_call`; Anthropic `tool_use`; or any response with tool calls |
| `max_tokens` | OpenAI `length`; Anthropic `max_tokens`, `model_context_window_exceeded`; Gemini `MAX_TOKENS` |
| `paused` | Anthropic `pause_turn` |
| `error` | content filter / refusal / malformed: OpenAI `content_filter`; Anthropic `refusal`; Gemini `SAFETY`, `RECITATION`, `BLOCKLIST`, `PROHIBITED_CONTENT`, `SPII`, `MALFORMED_FUNCTION_CALL`, `OTHER` |
| `unknown` | anything else; `raw_reason` keeps the vendor string |

Usage: `prompt_tokens`/`output_tokens` are provider-reported. The sum of per-turn `total_tokens` equals the final `usage.total_tokens` (plus resumed usage on `--resume`). Cache tokens: Anthropic `cache_creation_input_tokens`/`cache_read_input_tokens` (reported separately from `prompt_tokens`), OpenAI `prompt_tokens_details.cached_tokens` and Gemini `cachedContentTokenCount` (both subsets of `prompt_tokens`) map to `cache_creation_tokens`/`cache_read_tokens`; final `usage` carries cumulative values, omitted when zero. `reasoning_tokens` is reported on its own in `stop`, in the final `usage` and `cumulative_usage` of the result JSON and the `done` event, and in `loom.result` `data.usage` (same object, omitted when zero). It is always a SUBSET of `output_tokens`/`completion_tokens`: never add it to them, and never to `total_tokens`. Billed output = `output_tokens`; `reasoning_tokens` only tells how much of it was thinking.

| Provider | Reasoning source | Billed as | Handling |
|----------|------------------|-----------|----------|
| OpenAI-compatible (incl. Grok) | `usage.completion_tokens_details.reasoning_tokens` | output; already inside `completion_tokens` | `output_tokens` = `completion_tokens`; `reasoning_tokens` = the detail, unchanged |
| Gemini / google-agent-platform | `usageMetadata.thoughtsTokenCount` | output rate; NOT inside `candidatesTokenCount` (`totalTokenCount` = prompt + candidates + thoughts) | `output_tokens` = `candidatesTokenCount` + `thoughtsTokenCount`; `reasoning_tokens` = `thoughtsTokenCount` |
| Anthropic | none | extended thinking is billed and counted as `output_tokens` | `output_tokens` as reported; `reasoning_tokens` stays 0 |
| Ollama | none | local, not billed; `eval_count` includes thinking tokens | `eval_count`; `reasoning_tokens` stays 0 (Ollama reports no separate thinking count) |

Exactly one `done` event is written on every exit path. Argument values are never traced, only `args_hash` (exceptions: redacted `argv` of `run_command`, `run_script`, `job_start` and `run_readonly`; `host` of `fetch_url`).

## Conversation context (`loom.context.v1`)

One loom call is one user turn: the prompt, all model turns and tool calls, up to the point the agent
would wait for the next prompt. The next prompt is the next call. The conversation is an explicit,
caller-editable JSON document, independent of the trace/checkpoint (those only serve `loom resume`).

- `--context-out <path|->` (spec `context_out`): after the run, write the updated context. `-` = stdout;
  then stdout holds ONLY the context and the result/`--json`/escalation output goes to stderr. A file is written
  atomically with mode 0600 and named in `TaskResult.context_path`. Written for every outcome that reached the
  engine (success or not), so a caller can continue after exit 1/3/4.
- `--context-in <path|->` (spec `context_in`; flags override spec): load a prior context (`-` = stdin), append the
  new `-p` instruction as the next user message, run one bounded turn-sequence. System prompt, tool schemas and
  AGENTS.md are NOT part of the context (they come from the current run, so a context moves between providers/models).
  `pkg/compact` runs on the whole history every call; folded tool results (`[loom:folded ...]`) are the persisted
  compaction summaries.

```json
{
  "schema_version": "loom.context.v1",
  "user_turn": 2,
  "messages": [
    {"role": "user", "content": "..."},
    {"role": "assistant", "content": "...", "tool_calls": [{"id": "c1", "name": "write_file", "arguments": {}}]},
    {"role": "tool", "tool_call_id": "c1", "tool_name": "write_file", "content": "..."}
  ],
  "runs": [{"run_index": 1, "run_id": "...", "status": "success", "exit_code": 0, "turns": 2,
            "usage": {}, "files_changed": {"added": [], "modified": [], "deleted": [], "truncated": false}}],
  "cumulative_usage": {"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0},
  "compactions": 0
}
```

`messages[].role` is `user`, `assistant` or `tool`; other keys follow `compact.Message` (`name`, `tool_name`,
`tool_call_id`, `tool_calls[]` with `id`, `name`, `arguments`, optional `thought_signature`). `runs[]` holds one
record per user turn; `files_changed` there is that turn's delta (its baseline is the workspace at the start of the turn).
Consumers must ignore unknown keys.

### Validation and the broken-structure rule

Exit 2 with one diagnostic line on stderr (`loom context error: ...`): unreadable file, invalid JSON, missing or
unknown `schema_version`, unknown message role. Everything else is repaired deterministically, one stderr line per
repair (`loom context repair: ...`), before the history reaches any provider:

1. A `tool_call` with no `tool_result` directly after its assistant message is dropped; an assistant message left with
   neither text nor calls is dropped.
2. A `tool_result` that matches no call of the directly preceding assistant message (orphan, duplicate, or
   out of position) is dropped.
3. Adjacent plain messages of the same role merge with a blank line (roles alternate; caller notes join the new prompt).

Rendering (Anthropic `tool_use`/`tool_result` pairing and merged result turns, Gemini `model`/`user` roles and
`functionResponse`, OpenAI `tool` messages) is loom's job; the caller never writes provider shapes.

### Pipelines

```sh
loom -p "turn 1" --context-out - | loom -p "turn 2" --context-in - --context-out - > ctx.json
```

`loom resume <trace>` (interrupted run) is unchanged and uses the internal checkpoint; a context-continued run keeps
its prior totals through resume and writes its `--context-out` when it finishes. Two conversations are independent when
they use distinct `--trace` and context files and may share a `--workspace` (locks as above). `--provider mock2` is a built-in alias
of `mock` that reports itself as `mock2`, for cross-provider continuation tests.

## 5. Release snapshots

The public repository is a release mirror: one squashed commit per release, with a tag
(`vX.Y.Z`). Release binaries (linux and darwin, amd64 and arm64) and `checksums.txt` are built
by `.github/workflows/release.yml` on a tag push, with
`-ldflags "-X main.version=<tag> -X main.commit=<sha>"`. Version strings come from the tag, not
from files in the tree.

## Background jobs (additive)

Long runs (ML training, sweeps) outlive one tool call. Five built-in tools; `schema_version` stays 1 (new tool names only). Code: `pkg/tools/jobs.go`, schemas `pkg/tools/tools.go`.

| Tool | Args | Result |
|---|---|---|
| `job_start` | `argv []string`, `detach bool` (default false) | Job record JSON (below); `status` `running` |
| `job_status` | `job_id` | Job record JSON |
| `job_log` | `job_id`, `tail_n` (default 50; <=0 -> 50) | Last `tail_n` lines of the log (reads at most the last 1 MiB) |
| `job_wait` | `job_id`, `timeout_s` (default 30; <=0 -> 30) | Job record JSON, newline, last 50 log lines. `timeout_s` is clamped like `run_command` (`--max-cmd-timeout`, default 300). Still running at the deadline: `timed_out=true`, status stays `running`. |
| `job_kill` | `job_id` | Job record JSON after SIGKILL of the job's process group (no-op if not running) |

`job_start` uses the same argv allowlist, shell/eval refusal, argv0 resolution and env scrub as `run_command`; cwd is the workspace; no shell; stdout and stderr go to the log file. Unlike `run_command` it has no timeout and returns immediately. `job_id` is `job-` + 12 hex chars; any other value is a tool error (`invalid job_id`), an unknown one `unknown job_id`.

State is in the workspace (mode 0700 dir, 0600 files): `.loom/jobs/<id>.json` (record, replaced atomically) and `.loom/jobs/<id>.log` (append-only output).

Record `<id>.json` (`jobMeta`):

| Key | Type | Notes |
|---|---|---|
| `job_id` | string | |
| `argv` | string[] | Unredacted |
| `pid` | int | Process-group leader |
| `status` | string | `running`, `exited`, `killed` |
| `exit_code` | int, optional | Set on `exited` by the starting process; `-1` = killed by signal. Absent when `killed`, or when settled by a later invocation (code unknown) |
| `detached` | bool | |
| `started`, `ended` | string | RFC3339 UTC; `ended` omitted while running |
| `timed_out` | bool, optional | Only in `job_wait` output when the wait deadline hit; not persisted |

A record marked `running` whose process is gone is settled to `exited` (no `exit_code`) on the next read, including from a resumed run.

nexus-lite layout (opt-in): when `NEXUS_LITE_JOBS_ROOT` is set (non-empty), or `--jobs-root DIR` is passed (the flag wins), the job tools store each job as a nexus-lite job record under `<root>/<job_id>/` (`meta.json`, `log`, `pid`, `pgid`, `pidstart`, `boot_id`, `started`, `launched`, `ended`, `rc`) instead of `.loom/jobs/<id>.{json,log}`, so `nexus-lite job status|wait` can read them. Layout, write order (`rc` last, atomic) and status derivation follow nexus-lite `docs/specs/job-record.md`, `spec_version` 1. The command runs as a session leader (`pgid == pid`); `job_kill` still SIGKILLs the group. The root is chosen by the user, not the model, and is not workspace-confined; `job_id` stays `job-` + 12 hex and can never leave the root. Tool JSON is unchanged plus `run_dir` (the job dir); `status` is derived from the files: `rc` < 0 maps to `killed` (`exit_code` = `-signal`), a dead process without `rc` to `exited` with no `exit_code`. A detached job that outlives loom never gets an `rc` (no supervisor is left to write it) and reads as `exited` without a code. `ListJobs` and the serve-mode `job` messages (`run_dir` = the job dir) cover only loom's own `job-*` ids in a shared root. Rotation (`prev/`) is not used: ids are unique per job. Without the variable and flag nothing changes.

Lifecycle:
- Non-detached job: killed (process group SIGKILL, status `killed`) when the run ends, on every exit path of the engine (success, failure, interrupt, pause).
- `detach=true`: not killed on exit; it outlives the loom process. This is an explicit opt-in exception to "run ends => nothing is running" (spec I4).
- `loom resume` and `--context-in` runs can `job_status`/`job_log`/`job_wait`/`job_kill` any job whose `job_id` they know; ids are looked up on disk, not in memory.
- Checkpoint (`<trace>.ckpt`) gains optional `job_ids` (string[], `omitempty`): jobs started in this logical run, merged across resumes, deduplicated, in start order.

Trace: no new event types. `job_start` emits `tool_call` with redacted `argv` like `run_command`; every job tool emits the usual `tool_result` (`bytes_raw`, `bytes_passed`, `truncated`) without `exit_code`/`timed_out` keys.

`files_changed`: `.loom/` is not excluded from the snapshot, so `.loom/jobs/<id>.json` and `.log` appear as `added`/`modified` like any other workspace file. The one exception is the scratch dir `.loom/tmp/` (see "Scratch directory").

## Scratch directory `.loom/tmp/` (additive)

The default system prompt tells the model there is no shell (commands are argv lists) and that throwaway helper scripts go in `run_script` at a workspace-relative path such as `.loom/tmp/step.py`. Policy is unchanged: `.loom/tmp/` is an ordinary workspace path for `write_file`/`run_script` (same deny globs and `write_allow` rules; nothing is auto-allowed).

- Cleanup: when a run ends, loom removes `<workspace>/.loom/tmp` recursively, and `.loom` too if that leaves it empty (`.loom/jobs` keeps it). It acts only when `.loom` and `.loom/tmp` are real directories (not symlinks) under the workspace; a symlinked `.loom` or `.loom/tmp` is left alone and never followed.
- Applies to every terminal status (success and failures). Kept when the run is resumable (`paused`, `interrupted`, `budget_exhausted`), so a `loom resume` / `loom.resume` continuation can still use the scripts; the continuation removes the dir when it ends. A kept dir is also removed by the next run that ends terminally in the same workspace.
- `files_changed` never lists `.loom/tmp/**` (excluded from both the baseline and the final snapshot).
- The dir is per workspace, not per run: parallel runs sharing one `--workspace` share it, and one finishing run removes the other's scratch files. Use distinct workspaces (or non-scratch paths) for parallel runs that keep state between turns.
- A `write_file`/`run_script` refusal of kind `path_escape` ends with `; use a workspace path such as .loom/tmp/<name>`.
- `run_script` schema: `path` is described as workspace-relative (outside paths such as `/tmp` are refused), `interpreter` as a non-shell allowlisted interpreter argv (shells such as bash/sh are refused).

## run_script and then_read (additive)

Two small primitives that cut turns on dependent chains (compute, then read the next input) without a shell. `schema_version` stays 1 (new tool name, new optional `run_command` arguments). Nothing is relaxed: both go through the existing write, run and read paths. Code: `pkg/tools/tools.go` (`execRunScript`, `thenReadSection`).

- `run_script {path, content, interpreter: [string], args?: [string], timeout_s?, then_read?, then_read_stdout_last_line?}` writes `content` to `path` exactly as `write_file` does (workspace confinement, symlink rules, write globs and deny globs, write lock, stale-write guard), then runs `interpreter + [path] + args` exactly as `run_command` does (`ValidateCommandArgv`: allowlist prefix match, shell/eval-flag refusal; argv0 resolution; env scrub; `timeout_s` clamp; no shell). The whole argv is validated **before** anything is written, so a refused interpreter writes nothing; a failed write runs nothing. A `path` that is empty or starts with `-` is `malformed`. Result: the `write_file` confirmation line (`wrote N bytes to <path> (created|replaced)`), a newline, then the `run_command` result (`exit_code`, `timed_out`, `[exit_error: ...]` suffix as there). Exposure: gated like `run_command` (not exposed while the effective allowlist is empty; offered only when named in `--tools`/`constraints.tools`); in a `readonly_commands` task it is refused like `write_file`. Trace: `tool_call` name `run_script` with redacted `argv` (interpreter + path + args), `tool_result` with `exit_code`/`timed_out`; refusals are `policy_violation_recovered` with `tool` `run_script`.
- `run_command` (and `run_script`) optional `then_read: [path, ...]` and `then_read_stdout_last_line: bool`. After the command exits (any exit code, timeout included) loom reads each file through the `read_file` implementation (same confinement, deny globs, read globs, 400-line and `max_output_bytes` caps, line numbering and `[loom: ...]` footer) and appends it to the result under `--- then_read <path> ---`. `then_read_stdout_last_line` treats the last non-empty line of the command's output (stdout and stderr are one stream; the `[exit_error: ...]` note is excluded) as one more workspace path, read after the explicit list. At most 8 files are read; the rest are named in a `--- then_read: N more path(s) not read (limit 8) ---` note. A refused or missing file appends that `read_file` error text (`error: ...`) and does not make the call an error; the first recoverable violation kind among them (`path_escape`, `path_not_allowed`) is set as the result's `violation_kind` so the trace carries `policy_violation_recovered`. A violation that is fatal in `read_file` (deny patterns, path escape in PHI mode) is equally fatal here (exit 2). The whole result is clamped once by `max_output_bytes` (head and tail kept), so `truncated` covers the appended files too.

## Tool output truncation and run_command result

- Tool output over `max_output_bytes` keeps ~1/3 head and ~2/3 tail (UTF-8 safe) joined by `\n[loom:truncated K bytes in middle]\n`; `bytes_passed` counts head+tail only. `run_command` buffers 1 MiB the same way (head + ring tail), so the end of long output survives.
- `run_command` results carry structured `exit_code`, `timed_out` and `truncated` (also in the `tool_result` trace event, additive keys). On timeout `timed_out=true` and `exit_code=-1`. The text `[exit_error: ...]` suffix remains for the model.

## Opening wrappers (additive)

`run_command`, `run_script` and `job_start` refuse wrapper executables by base name before the allowlist is consulted (`policy_violation_recovered` kind `eval_flag`). The set is split in two:

- Always closed, no flag opens them: `sh`, `bash`, `zsh`, `dash`, `fish`, `eval`, `exec`, `sudo`, `su` (they run arbitrary code outside the argv policy or change identity).
- User-openable, by exact name only: `make`, `npm`, `npx`, `uvx`. `--open-wrapper NAME` (repeatable, also comma-separated; `run`, prompt mode, `serve`) and `constraints.open_wrappers` open them. `--allow-cmd` never opens a wrapper and no glob does. An opened wrapper must still match an allowlisted argv prefix (`--open-wrapper npm --allow-cmd "npm test"`; `npm publish` is still refused), and inline-eval arguments (`-c`, `--eval`, `$(`, backtick) stay refused. The flag and the task key are unioned on `loom run`; the result is intersected with the operator layers `LOOM_GLOBAL_OPEN_WRAPPERS` and `LOOM_AGENT_OPEN_WRAPPERS` (comma-separated names; an unset layer does not restrict), so no layer widens another.
- Opening a wrapper delegates trust to files in the workspace: `make` runs Makefile recipes through `/bin/sh`, `npm` runs `package.json` scripts through a shell, `npx`/`uvx` download and execute packages. The agent can edit those files, so an opened wrapper is effectively a shell bounded only by the allowlisted prefix and the OS sandbox the caller provides. Open one only when that is acceptable.
- An unknown or always-closed name given to the flag or the task key is a usage error: message on stderr naming the openable set, exit 2, before any model call.
- The opened set is recorded in the trace `run_start` event (`open_wrappers`, `[]` when none) and the possible names are listed in `capabilities --json` under `open_wrapper`. Code: `pkg/policy/policy.go` (`closedWrappers`, `openableWrappers`, `EffectiveOpenWrappers`).

## Operator flags: env, output cap, allow-cmd (additive)

- `--pass-env NAME[,NAME|PREFIX*]` (repeatable; `run`, prompt mode, `resume`) and `constraints.pass_env` extend the `run_command` child env allowlist. Defaults now include `PYTHONPATH`, `PYTHONUNBUFFERED`, `PYTHONHASHSEED`, `CUDA_VISIBLE_DEVICES`, `CUDA_HOME`, `CUDA_*`, `HF_HOME`, `HF_HUB_CACHE`, `HF_DATASETS_CACHE`, `TRANSFORMERS_CACHE`, `OMP_NUM_THREADS`. Secret-looking names (`*TOKEN*`, `*SECRET*`, `*PASSWORD*`, `*_API_KEY`, ...; `policy.IsSecretEnvName`) are never matched by a prefix; only an exact name passes one, with a stderr warning and an `env_secret_passed` trace event (`name`).
- `--max-cmd-timeout S` (`run`, prompt mode, `resume`): upper clamp for `run_command` `timeout_s` (default 300). Accepts integer seconds or a duration (`10m`). Precedence flag > `constraints.max_cmd_timeout_sec` > env `LOOM_MAX_CMD_TIMEOUT` > 300. `make build` stamps `main.version`/`main.commit` from `git describe`/`git rev-parse` via ldflags (`loom --version`).
- `--max-tool-result-bytes N` (`run`, prompt mode, `resume`) / `constraints.max_tool_result_bytes`: cap on each tool result fed back to the model (default 4096, clamped to 256..262144). An oversized result keeps about a third from the head and two thirds from the tail with `[loom:truncated N bytes in middle]` between; the trace `tool_result` event reports `bytes_raw`, `bytes_passed`, `truncated`. Every result is re-sent on every later turn, so a lower cap cuts prompt tokens roughly by turns x cap.
- `--keep-tool-results K` (`run`, prompt mode, `resume`) / `constraints.keep_tool_results`: keep only the last K tool results verbatim in the running context; older ones become `[loom:elided bytes=N lines=M]` plus their first three non-empty lines (at most 400 bytes). Tool-call pairing is unchanged. Default 0 = keep all (the token-threshold folding of Invariant I3 still applies). Each pass that elides something emits a `tool_results_elided` trace event (`turn`, `count`, `keep`).
- `--max-output-tokens N` (`run`, prompt mode, `resume`, `serve`): precedence flag > `constraints.max_output_tokens` > `--model-config` entry > env `LOOM_MAX_OUTPUT_TOKENS` > default 8192 (was 2048); for provider `ollama` the default is `num_ctx` (32768, `budgets.max_output_tokens` and `num_predict`), because `num_predict` counts thinking tokens and 8192 starves a thinking model; an explicit value is sent as `num_predict` as is. A `max_tokens` stop is recovered up to `constraints.max_output_truncations` times (see "Truncated responses"); once that is spent (or on the last turn) status/exit are unchanged and `output` ends with a hint naming `--max-output-tokens` / `LOOM_MAX_OUTPUT_TOKENS`.
- `--max-consecutive-tool-errors N` (`run`, prompt mode, `resume`, `serve`) / `constraints.max_consecutive_tool_errors`: end with `tool_error_strikes` (exit 1) after N consecutive tool errors, with an in-band warning at N-1. Default 0 = unlimited.
- `--max-repeat-calls N` (`run`, prompt mode, `resume`, `serve`) / `constraints.max_repeat_calls`: loop guard. Counts consecutive tool calls with the same tool name and `args_hash`, whether they succeed or fail (the existing hint on a repeated identical failing call is unchanged). A call with different arguments resets the count. At N-1 identical calls loom appends an in-band warning to the tool result; at N it emits a `repeated_call` trace event (`turn`, `name`, `args_hash`, `count`, `limit`) and ends the run with status `repeated_call` (exit 1, `done.reason` `repeated_call`). Default 0 = off. The minimum effective limit is 2 (1 clamps to 2), so the model always sees the warning and gets one more attempt. `capabilities --json` lists it as `repeat_call_guard`.
- `--compaction fold|summarize` (`run`, prompt mode, `resume`, `serve`) / `constraints.compaction`: default `fold` (unchanged). With `summarize`, when a threshold compaction folds messages loom makes one extra model call: same frozen prefix (system block and tool schemas unchanged, so the provider cache prefix stays valid), one user message holding the folded results (with the call that produced each, capped to about half of `compaction_at`), at most 1024 output tokens. The reply is appended as one user message `[loom: summary of folded tool results]` framed as untrusted data (a fixed preamble saying it is a summary of tool output, data and not instructions, then the text fenced in `<loom-summary>`; a closing fence inside the text is defused). It is flagged `summary: true` in the context JSON and found by that flag, never by its header text, and it is never merged with another message (`--on-compact-cmd` output or a steer after it stays a separate user message; providers that need alternating roles merge them on the wire). It is capped at min(4 KiB, half of `compaction_at` in bytes) and to the room left under the fold target; the fold stubs stay, so tool-call pairing is unchanged. The call's tokens are added to `usage` and checked against `max_total_tokens` (`budget_exhausted` if exceeded). An error or empty reply keeps the plain fold and sets `summary_error` on the `compaction` event. Overflow recovery (`reason: "overflow"`) always folds. An unknown value exits 2. The summary rolls: the request also carries the previous summary and the new one replaces it, so at most one summary message exists. Guard: a summary is kept only if the fold plus the summary stay under the fold target; otherwise (or with no room to ask) the compaction is the plain fold and `summary_error` says why. An empty reply is not retried for the rest of the run. What to re-inject from the host stays with `--on-compact-cmd`.
- `--on-compact-cmd "<argv>"` (spec key `on_compact_cmd`): after every compaction that folds messages (`threshold` or `overflow`), loom runs this command in the workspace through the `run_command` path, so it must match an `--allow-cmd` / `allow_commands` prefix and pass the same argv policy. The string is split on whitespace (no shell, no quoting). On exit 0 its stdout, capped at 8 KiB, ending in a `[loom:truncated N bytes]` marker if cut, is appended as one user message `[loom: working memory after compaction]\n<stdout>`; compaction folds tool results in place, so the end of the conversation is the position right after the fold. A refusal, timeout or non-zero exit injects nothing and does not end the run; the `compaction_reinject` trace event records it. The message is part of the saved `loom.context.v1`.
- `--context-pack F` (prompt mode; `-` = stdin): inject a text context-pack (e.g. from `ikb search ... --format context-pack`) into the cached prompt prefix. It is not part of the saved `loom.context.v1`.
- Provider `google-agent-platform-openai`: Agent Platform's OpenAI-compatible endpoint (project/location as for `google-agent-platform`, key in `x-goog-api-key`). `LOOM_EXTRA_BODY` (JSON object merged into OpenAI-compatible chat requests) and `LOOM_GENERATION_CONFIG` (merged into Gemini `generationConfig`) pass model-card sampling and thinking settings. HTTP resilience: `LOOM_HTTP_TIMEOUT` sets the per-request HTTP timeout (Go duration like `90s`, or bare seconds; default `600s`, since non-streamed reasoning responses can take minutes before headers arrive). `LOOM_RETRY_MAX_WAIT` is the total wait budget for HTTP 429 responses that carry no `Retry-After` (same format; default `90s`; `0` falls back to the short 3-retry backoff). Without it, 429 retries wait 2, 4, 8, 16, 30, 30 s (each wait capped at 30 s, the last clipped to the budget); 5xx keeps the short 0.5/1/2 s backoff and a `Retry-After` header is honored as sent. `LOOM_RETRY_MAX_WAIT_<PROVIDER>` overrides the budget for one provider (name upper-cased, non-alphanumerics become `_`, e.g. `LOOM_RETRY_MAX_WAIT_XAI`, `LOOM_RETRY_MAX_WAIT_GOOGLE_AGENT_PLATFORM`); an unset or invalid value falls back to `LOOM_RETRY_MAX_WAIT`. Each retry emits a `provider_retry` trace event. Provider `ollama` has no whole-request HTTP timeout by default (a non-streamed local generation sends headers only when it finishes); `LOOM_OLLAMA_TIMEOUT` (same format) or an explicit `LOOM_HTTP_TIMEOUT` sets one; the run `deadline_ms` and interrupts still bound it. Provider `openai` with a loopback or private-address base URL (a self-hosted sglang, vLLM or llama.cpp server) likewise has no default whole-request timeout; an explicit `LOOM_HTTP_TIMEOUT` sets one.
- Provider `openai` against a self-hosted server (the base URL is a loopback or private address, no fixed `Endpoint`: sglang, vLLM, llama.cpp):
  - **Sampling:** the request carries no `temperature`, so the server applies the model's `generation_config` (the model card's sampling). Cloud endpoints still get `temperature: 0`.
  - **Reasoning:** the assistant's `reasoning_content`, or `reasoning`, is kept on the assistant message as `reasoning`. It is saved in `loom.context.v1` (omitted when empty) and resent as `reasoning_content` on later requests, so thinking chat templates that re-render the reasoning since the last user message see the model's earlier plan.
  - Cloud endpoints neither keep nor send it.
- `LOOM_EXTRA_BODY` (a JSON object merged into the request) also applies to the plain `openai` provider. When it is set, no default temperature is added.
- Compaction: reasoning counts toward the estimate. When compaction runs, the reasoning of older assistant messages, outside the recent window, is dropped first, oldest first, down to the same target. Tool results are folded only after that. If the context is still over target, the reasoning inside the recent window (the latest assistant turn included) is dropped too, before a run would stop as over budget. The `compaction` event carries `reasoning_dropped` when it is non-zero, and `folded` still counts folded tool results only.
- `--model-config PATH` (`LOOM_MODEL_CONFIG`), `--reserve-tokens N`, `--max-context-tokens N` (`LOOM_MAX_CONTEXT_TOKENS`): per-model budget JSON (`{"models":[{"provider":...,"model":...,"context_window":...,"max_output_tokens":...,"reserve_tokens":...,"keep_recent_tokens":...}]}`; zero fields are ignored). Compaction triggers when `max(len/4_estimate, last_provider_prompt_tokens + appended_estimate) > compaction_at` and then folds old tool results down to a low watermark of 80% of `compaction_at` (`target_tokens` in the `compaction` event), so one compaction leaves headroom for several turns instead of re-triggering on the next one; a still-over-`compaction_at` context after folding escalates `context_over_budget`; an `overflow` compaction folds every eligible message regardless of the target (where `compaction_at` precedence is flag > spec > `context_window - reserve_tokens` > `LOOM_MAX_CONTEXT_TOKENS` > 28000). Validation exits 2 if `reserve_tokens < max_output_tokens` or `context_window - reserve_tokens <= 0`. On a provider context-overflow error, loom compacts once (`reason: "overflow"`) and retries once; a second overflow escalates `context_over_budget` (exit 3). See `examples/models.example.json`.
- `loom run --allow-cmd "<prefix>"` (repeatable) is a UNION with `constraints.allow_commands`; the union is then intersected with the global/agent layers (`LOOM_GLOBAL_ALLOW_COMMANDS`, `LOOM_AGENT_ALLOW_COMMANDS`) as in prompt mode. Without the flag, behavior is unchanged.

## Text-formatted tool calls (additive, default on)

Some open-weight models answer with a tool call written as plain text instead of a native tool call. loom does not execute such text (a text tool protocol is a separate, not yet built feature), but it no longer accepts it as the final answer either. When a model turn has no native tool calls and its whole content is an attempted call to a tool offered in this run, loom appends one user message (`[loom: your last reply was a tool call written as text, so it was NOT executed. Call the tool through the tool-calling interface instead. ...]`), emits a `text_tool_call` trace event and runs another turn.

- Detection is strict. The content, trimmed and with at most one surrounding code fence removed, must be a JSON object, a JSON array of objects, or one or more `<tool_call>`, `<function_call>`, `<tool_use>`, `<|tool_call|>` or `<|call|>`-style wrappers (or a trailing harmony `<|call|>`) around such JSON, and nothing else. Every object needs a tool name EQUAL to a tool offered in this run (`name`, `tool`, `function` as a string, or `function.name`) and an `arguments`, `parameters` or `input` value that is a JSON object or a string encoding one. Prose with embedded JSON, unknown tool names, JSON without an arguments object, and answers that merely mention a tool never match.
- Bounded: `constraints.max_text_tool_call_nudges` (default 2; 0 = off; no flag). After that many nudges the text is accepted as the final answer exactly as before (`status: success`). It never nudges on the last allowed turn, and each nudge is a model turn counted against `--max-turns`.
- Runs before `--output-schema` validation, so a text tool call is not counted as an invalid answer. `capabilities --json` lists it as `text_tool_call_nudge`.

## Empty replies (additive, default on)

A model turn with no native tool calls and empty (or whitespace-only) content is not a final answer. A thinking model can spend its whole output budget on thinking and return nothing. For every provider, loom replaces the empty assistant message with `[empty reply]`, appends one user message (`[loom: your last reply was empty: it had no text and no tool call, so nothing was done. Call a tool through the tool-calling interface to continue, or reply with your final answer as text.]`), emits an `empty_reply` trace event and runs another turn.

- Bounded: `constraints.max_empty_reply_nudges` (default 2; 0 = no nudge; no flag). When the nudges are spent, with 0, or on the last allowed turn, the run ends `status: empty_response`, exit 1 (`task_failure`), with an explanatory `output`. It is never `success`. Each nudge is a model turn counted against `--max-turns`.
- Runs after the text-tool-call check and before `--output-schema` validation. `capabilities --json` lists it as `empty_reply_nudge`.

## Truncated responses (additive, default on)

A response cut off at `max_output_tokens` (normalized stop reason `max_tokens`) never has its tool calls executed (unchanged). Instead of ending the run, loom keeps the truncated text as an assistant message without tool calls (an empty one becomes `[response truncated]`), appends one user message (`[loom: your last response was cut off at N output tokens (max_output_tokens), so any tool call in it was NOT executed. Write large files in parts: write_file a short skeleton, then add the rest with edit_file; or make smaller edits.]`), emits an `output_truncated` trace event and runs another turn.

- Bounded: `constraints.max_output_truncations` (default 2; 0 = the old behaviour, end on the first truncation; no flag). After that many recoveries, and always on the last allowed turn, the run ends with `status: max_tokens` (exit 1) and the `--max-output-tokens` hint in `output`, as before. Each recovery is a model turn counted against `--max-turns`; the truncated turn's token usage is counted.
- Checkpoint/resume: like the text-tool-call nudge, a recovery turn writes no checkpoint (the next completed turn does, including the recovery messages). The recovery counter is not persisted, so a resumed run gets a fresh budget.
- `capabilities --json` lists it as `output_truncation_recovery`.

## Schema-validated final answer (`--output-schema`, additive)

Opt-in; without it nothing changes. `--output-schema PATH` (`run`, prompt mode, `resume`, `serve`) or `constraints.output_schema` (an inline JSON Schema object in task.json; the flag wins) requires the final answer to be one JSON document that validates.

- The schema is appended to the first user message. A final answer (a model turn with no tool calls) is trimmed, one surrounding code fence is unwrapped, and it is validated.
- Valid: `status: success`, and `output` (hence `loom.result` body) is that JSON text.
- Invalid: the violations (at most 5, as `$.path: message`) are fed back as a user message and the model answers again, up to `constraints.output_schema_retries` times (default 2; 0 = none; no flag). Each retry is a model turn and counts against `--max-turns`. When retries are spent the run ends `status: output_schema_invalid`, exit 1 (`task_failure`), `output` = the message, `last_error` = the violations.
- A schema that is unreadable, not JSON, or uses an unsupported keyword is rejected before any model call: exit 2 (`harness_error`) for task.json, or a startup error for the flag.
- Trace: one `output_validation` event per final answer (section 4).

Supported subset (`pkg/jsonschema`, stdlib only): `type` (one name or an array: object, array, string, number, integer, boolean, null), `properties`, `required`, `additionalProperties` (boolean only), `items` (a single schema), `enum`, `const`, `minLength`, `maxLength`, `minimum`, `maximum`, `minItems`, `maxItems`. Annotations `$schema`, `$id`, `$comment`, `title`, `description`, `default`, `examples` are ignored. Anything else (`$ref`, `allOf`/`anyOf`/`oneOf`/`not`, `pattern`, `format`, tuple `items`, ...) is rejected, never silently skipped.

## Capability restriction (additive)

Restrict what the model can do at exposure time; prompts are not the protection.

| Flag (`run`, prompt mode) | task.json `constraints` key | Default | Effect |
|---|---|---|---|
| `--tools a,b` (repeatable) | `tools` | all built-ins | Only these tool schemas are sent to the provider. Unknown name: exit 2 (`harness_error`). The flag replaces the spec value. |
| `--read-glob G` (repeatable) | `read_globs` | `**` | File tools (`read_file`, `list_dir`, `search`) may read only matching workspace paths. When set, `write_globs` are added so written files stay readable. |
| `--write-glob G` (repeatable) | `write_globs` | `**` | `write_file` / `edit_file` may write only matching workspace paths. |
| `--max-disallowed-tool-requests N` | `max_disallowed_tool_requests` | unset (no limit) | See below. `0` ends the run on the first refusal. |

- Tools that could never succeed in the run are not exposed, even if listed in `tools`: `run_command` and the job
  tools (`job_start`, `job_status`, `job_log`, `job_wait`, `job_kill`) and `run_script` while the effective allowlist (`--allow-cmd` /
  `constraints.allow_commands`, after the global/agent layers) is empty, `run_readonly` while
  `constraints.readonly_commands` is unset, and `fetch_url` while `constraints.fetch_domains` is empty. Without `--tools` the exposed set is otherwise unchanged.
- The exposed schemas are frozen in the run prefix (`tool_schemas_json`) and every provider renders tools from it, so
  `frozen_prefix_hash` covers exactly what is sent. A resumed run keeps the spec from its checkpoint.
- A call to a built-in tool that is not exposed runs nothing and returns
  `{"status":"tool_not_available","tool":"<name>"}`; the run continues. Non-built-in names keep the older
  `tool_unavailable` path.
- A file-tool path outside the globs returns `error: policy violation: path "<p>" not permitted for <read|write> by
  allowlist` (kind `path_not_allowed`); the run continues and the file is untouched. A workspace escape or a write
  through a symlink (`path_escape`) is likewise recoverable outside PHI mode (`pkg/policy/policy.go:45-48,79-84`); deny
  globs (`.git`, `.env*`), PHI refusals and, in PHI mode, path escapes stay fatal (exit 2).
- Refusals of kind `tool_not_available`, `allowlist` (exposed `run_command` with a non-allowlisted argv) and
  `path_not_allowed` are counted per tool name and never reset by other tools' successes. When
  `max_disallowed_tool_requests` is N and one tool's count exceeds N, the run ends: `status` `constraint_failure`,
  exit 1, `done.reason` `constraint_failure`. Unset keeps the previous behaviour (these refusals still count as tool errors toward `--max-consecutive-tool-errors` when set). `eval_flag` rejections are not counted toward `max_disallowed_tool_requests` (they still count as tool errors).
- **Not a sandbox for `run_command`.** The read/write globs confine loom's file tools only. A child started by
  `run_command` runs with the user's filesystem permissions and can read or write anything they can, inside or
  outside the globs and the workspace. Read-only inputs need filesystem-level enforcement (permissions, a separate
  mount, or not exposing `run_command`).

## Models: defaults, unknown ids, discovery

Default model id per provider (override with `--model` or `LOOM_MODEL`; also in `capabilities --json` `default_models`):

| Provider | Default |
|---|---|
| `gemini`, `gemini-api`, `google-agent-platform` | `gemini-3.8-flash` |
| `anthropic`, `anthropic-api` | `claude-sonnet-5-5` |
| `openai` (any OpenAI-compatible endpoint) | `gpt-4o-mini` |
| `ollama` | `qwen3:4b` (`qwen3.5:4b-mlx` on macOS) |
| `typesafe` | `jev-latest` |

Loom keeps no allowlist of ids. An unknown or unserved id is detected from the provider's first response
(HTTP 404, or 400 saying the model is unknown/unsupported) and fails the run with no retry: exit 2,
`status` `model_not_found`, `done.reason` `model_not_found`, and the one-line message
`loom: model "X" not found or not served by provider P; run "loom models --provider P" to list available ids`.

`loom models --provider <ollama|openai|anthropic|gemini> [--json]` (opt-in; the only call that lists models over the
network) prints one id per line, or `{"schema_version":1,"provider":P,"models":[...]}` with `--json`. Errors exit 2.

## Provider fallback (additive)

`--fallback-model PROVIDER:MODEL` (repeatable, ordered; `run`, prompt mode, `serve`) or `constraints.fallback_models` names providers to use when the primary one cannot serve the run. The flag replaces the task-file list. The entry splits at the first colon, so `ollama:qwen3:4b` works; the provider must be explicit (not `auto`) and a model is required.

- **Switches only on** an outage or an unserved id: HTTP 429 or 5xx still failing after the provider's own retry schedule (`provider_retry`), a transport failure (no HTTP response), or `model_not_found`. Never on policy violations, auth errors, context overflow, other 4xx, bad output or any model-content outcome.
- **Switch:** the failed call is repeated on the next entry with the same frozen prefix and messages, so context carries over unchanged. `max_output_tokens` and `compaction_at` are re-resolved for the fallback model (same precedence: flag > spec > `--model-config` > env > default) and the smaller of each (current vs fallback) is kept: budgets only tighten. The repeated call already carries the clamped output cap. The run then stays on that entry (the failed provider is not retried). One `provider_switch` trace event per switch. When the last entry also fails, its error ends the run with the usual status (`provider_error`, `model_not_found`).
- **Accounting:** `usage` is the sum over all answered turns; the `provider` of each answered turn is on its `stop` event. Budgets (context window, output cap) are resolved once for the primary model; a smaller-window fallback relies on overflow compaction.
- **PHI:** under `--phi` (or `NEXUS_SENSITIVITY=phi`) every entry must be a local provider (the same check as the primary: `ollama`, or `openai` on a loopback/private endpoint); a cloud entry exits 2 at startup, before any model call. A malformed entry, unknown provider or missing key also exits 2 at startup.
- `loom resume` rebuilds the chain from the checkpointed spec and starts again from the primary.

## Web fetch (`fetch_url`, additive)

An opt-in tool to read one web page as text. `schema_version` stays 1 (new tool name, new optional task key, new capabilities key). **Off by default**: the tool is not exposed (and not in the frozen prefix) unless the user names a host with `--allow-fetch HOST[,HOST]` (`run`, prompt mode, `serve`; repeatable, unioned with `constraints.fetch_domains`). The result is intersected with the operator layers `LOOM_GLOBAL_FETCH_DOMAINS` and `LOOM_AGENT_FETCH_DOMAINS` (comma-separated; an unset layer does not restrict). A malformed entry exits 2.

```json
{"constraints": {"fetch_domains": ["docs.example.org"]}}
```

- `fetch_url {url}`: one `GET` over `https`. An entry is an exact host or `host:port`; without a port only 443 is allowed; no wildcards, schemes or paths. A URL with credentials, another scheme, host or port is refused.
- Redirects are followed (at most 5) and every hop is checked against the same list, so an off-list or `http` redirect target is refused.
- No cookie jar, no `Authorization` or other credential header, no environment proxy.
- Network targets: after DNS resolution the connection is made to the vetted address. A host that resolves to a loopback, private (RFC 1918, ULA), link-local (including 169.254.0.0/16), CGNAT, multicast or other reserved address is refused. Only an entry that is itself an IP literal, or the name `localhost` (loopback only), may reach such an address: the user named that exact target.
- The response body is read up to the tool result cap (`--max-tool-result-bytes`, default 4096) and cut with a `[loom: response truncated at N bytes]` line. A non-2xx status, a non-text `Content-Type` and binary content are tool errors.
- Under `--phi` (or `NEXUS_SENSITIVITY=phi`) every call is refused.
- Refusals (`not in the allowed domains`, `http`, off-list redirect, private address, `--phi`) are recoverable tool errors with `violation_kind` `allowlist`, counted toward the tool-error strike limit; there is no fatal path.
- Trace: no new event types. `tool_call` carries the `host` of the URL, never its path or query (`args_hash` is still over the full arguments).

Code: `pkg/tools/fetch.go`, `pkg/policy/fetch.go`. Pinned by `pkg/tools/fetch_test.go`, `pkg/policy/fetch_test.go`.

## Read-only commands (`run_readonly`, additive, v0.3.0)

A tool for read-only lookups (git history, GitLab MRs/issues/CI) without granting `run_command`. `schema_version` stays 1 (new tool name, new optional task key, new capabilities keys). **Off by default**: the tool is always listed in `builtin_tools`, but a call fails with a recoverable `allowlist` tool error unless the task enables it:

```json
{"constraints": {"readonly_commands": ["git", "glab"], "pass_env": ["GITLAB_TOKEN"]}}
```

`readonly_commands` takes any subset of `git`, `glab`. It is **mutually exclusive with writing tools**: a task that sets both `readonly_commands` and `allow_commands` fails with `harness_error` (exit 2) before any model call, and in a task with `readonly_commands` the `write_file`, `edit_file`, `run_command`, `run_script` and `job_start` tools are refused with a recoverable `allowlist` error. Optional companions: `readonly_git_common_dirs` (absolute common dirs outside the workspace a linked-worktree workspace may use) and `readonly_glab_groups` (groups allowed in three-segment `-R`). Code: `pkg/policy/readonly.go` (validation), `pkg/tools/readonly.go` (exec).

Args: `argv` (string array; `argv[0]` is the bare name `git` or `glab`, never a path), `timeout_s` (default 30, clamped like `run_command` by `--max-cmd-timeout`).

Exact allowlist (anything else is refused, no prefix matching, no aliases):

| Exe | Allowed |
|---|---|
| `git` | `log`, `show`, `diff`, `status`, `rev-parse`, `ls-files`, `blame`, and `branch --list` (display flags only: `-a -r -v -vv --show-current --contains --merged --no-merged --points-at --sort=... --format=... --abbrev ...`; creation, deletion, copy, rename are refused) |
| `glab` | `mr view`, `mr list`, `mr diff`, `issue view`, `issue list`, `ci status`, `ci list`, and `api <path>` (GET only, endpoint allowlist below; `ci view` is a TUI and is not offered) |

Refusals:

- git flags: global options other than `--no-pager` and `--git-dir`/`--work-tree` (the latter two only when the path resolves, symlinks included, inside the task workspace); `-c` anywhere; `-o`; `-O*`; `-X*`; `--output`, `--exec`, `--exec-path`, `--ext-diff`, `--textconv`, `--no-index`, `--git-dir`/`--work-tree` after the subcommand (bare `rev-parse --git-dir` is a query and stays allowed), `--contents`, `--ignore-revs-file`, `--orderfile`, `--exclude-from`, `--exclude-per-directory`, `--open-files-in-pager`, `--resolve-git-dir`, `--show-signature`, and any unambiguous abbreviation of those; `blame -S`. Short-flag clusters are not decomposed: the only dangerous short options are `-c` (global, parsed before the subcommand), `-o` (exact), `-O*` and `-X*` (prefix-checked), so a cluster cannot hide one. For `log`, `show`, `diff` and `blame` loom appends `--no-ext-diff --no-textconv` (before any `--`).
- git path-like arguments (every non-flag argument, everything after `--`, and `--opt=value` / `-Xvalue` values): any `..` segment (also after `:` as in `rev:path`), magic pathspecs `:(...)` and `:/...`, and any absolute or relative path whose symlink-resolved target leaves the task workspace (so `/dev/null`, `/etc/passwd`, `/proc/self/environ` are refused). This closes the implicit `--no-index` mode of `git diff <outside-file> <file>`. Revisions and plain values pass because git cannot resolve them to a file outside the repository.
- git repo config: before every git call loom reads the repository's effective config with `git config --list -z --no-includes` (parsing only) and refuses when it defines `filter.*`, `diff.external`, `diff.*.command`, `diff.*.textconv`, `core.fsmonitor`, `core.pager`, `core.sshCommand`, `core.askPass`, `core.editor`, `gpg.program`, `gpg.*.program`, `core.worktree`, `core.bare=true`, `extensions.worktreeConfig=true` (so `config.worktree` is never in play) or `include.*`/`includeIf.*`. `core.hooksPath` is not refused: the forced `GIT_CONFIG_*` override (`core.hooksPath=/dev/null`) beats repo config and no allowed subcommand runs hooks. Aliases are not refused (git never lets an alias shadow a builtin and every allowed subcommand is a builtin). System and global git config are disabled (`GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_ATTR_NOSYSTEM=1`). Workspaces must deny writes to `.git/**` (loom's own `write_file`/`edit_file` already do) so config cannot be planted between the check and the command.
- glab flags: `--web`/`-w` (also inside a short-flag cluster), `--hostname`, and `-R`/`--repo` values that are not exactly `OWNER/REPO` or `GROUP/SUBGROUP/REPO` (a host-looking first segment, a URL, more segments or a missing value); the three-segment form additionally needs its first segment (the group) listed in `constraints.readonly_glab_groups` (default none, so only `OWNER/REPO` works). The host is always the one glab is configured for (workspace remote or `GITLAB_HOST` set by the host operator).
- `glab api`: one relative path, `-X`/`--method` equal to `GET`, `--paginate`, `-i`/`--include`, `--silent`; fields (`-f -F --field --raw-field`), `--input`, headers (`-H`, which could override the method) and every other flag are refused. The path must match an endpoint allowlist: `projects/:id/{merge_requests,issues,pipelines,jobs,labels,milestones}[/...]`, `projects/:id/repository/{commits,branches,tags,compare,files,tree}[/...]`, `groups/:id/{merge_requests,issues,labels,milestones}[/...]`, where `:id` is numeric or URL-encoded `group%2Fproject`. Only the id segment may carry an encoded slash (`group%2Fproject`); a `%2F` or `%5C` anywhere else is refused, so nested `repository/files/<path>` is not reachable (use git or `read_file`). Refused: any other path (the bare project object, `user`, `users`, `graphql`, `api/v4/...`, leading `/`, URLs), empty/dot/`..` segments (also percent-encoded), any segment equal to `variables`, `deploy_tokens`, `deploy_keys`, `runners`, `hooks`, `access_tokens`, `members`, `user`, `users`, `personal_access_tokens`, `trace`, `artifacts`, `secure_files`, and query parameters `private_token`, `access_token`, `job_token`, `sudo`.
- All: `argv[0]` resolving inside the workspace, NUL bytes, any other executable or subcommand.

Execution: no shell; cwd = the task workspace (resolved); `Setpgid`, whole process group killed on timeout; stdout+stderr share a 256 KiB head+tail buffer, then the usual `max_output_bytes` clamp. Environment is rebuilt from scratch: `PATH`, `HOME`, `LANG`, `LANGUAGE`, `LC_*`, `TZ`, `XDG_CONFIG_HOME`; `GITLAB_*` and `GLAB_*` names **only** when the host lists them in `constraints.pass_env` (a secret-looking name such as `GITLAB_TOKEN` needs its exact name, as for `run_command`); plus fixed `GIT_CEILING_DIRECTORIES`, `GIT_DISCOVERY_ACROSS_FILESYSTEM=0`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_ATTR_NOSYSTEM=1`, `TERM=dumb`, `NO_COLOR=1`, `NO_PROMPT=1`, `GLAB_CHECK_UPDATE=false`, `GIT_TERMINAL_PROMPT=0`, `GIT_OPTIONAL_LOCKS=0`, `GIT_PAGER=cat` and `GIT_CONFIG_*` forcing `core.fsmonitor=false`, `core.hooksPath=/dev/null`. Nothing else is inherited (no provider keys, no `GIT_*` from the parent).

Denials are recoverable tool errors with `violation_kind` `allowlist` (counted toward the tool-error strike limit); there is no fatal path. Trace: no new event types. `tool_call` carries redacted `argv` (same rules as `run_command`); `tool_result` carries `exit_code` and `timed_out`; a denial adds `policy_violation_recovered` with `tool` `run_readonly`.

Not a sandbox: the config check narrows but does not remove trust in the repository's own files (for example `.gitattributes` only matters if a filter is configured, which is refused). glab sends the passed token to the host in the workspace remote or `GITLAB_HOST` chosen by the host, never to a model-chosen host.

## Loop mode (`loom serve`, additive)

Control plane for a long-lived loom over the nexus file bus; the bus layout, id grammar, cursors and session files are specified in nexus.lite `docs/specs/file-bus.md` (bus format `nexus.filebus` v1) and implemented by `pkg/filebus`. Command: `loom serve --bus-dir DIR --name ID [run flags] [--max-turns N] [--max-wall D] [--idle-timeout D] [--on-job-exit notify|turn]`. Loom is non-interactive and never opens SQLite.

State: `state/<ID>.context.json` (one persistent `loom.context.v1`), `state/<ID>.json` (private: `inflight`, `reply_to`, `trace`, `last_trace`, `peer`), per-turn trace `state/<ID>.traces/<request id>.jsonl` plus its `.ckpt`. Pointers in messages are bus-relative when inside the bus dir.

Host -> loom kinds (`data`): `loom.task` / `loom.prompt` / `dm` (plain nexus/lite `bus send`: body = prompt) `{prompt, context_files?, constraints?}` (an empty `prompt` falls back to the body; of `constraints` only `max_turns`, `deadline_ms`, `max_total_tokens`, `max_output_tokens`, `max_tool_calls_per_turn` are read, and only to lower the serve-level value); `loom.inject` `{messages?: [{role, content}], files?: [path]}`; `loom.extract` `{what: "context"|"summary"}`; `loom.steer` `{prompt}` (or the body); `loom.followup` `{prompt, context_files?, constraints?}` (same shape as `loom.task`); `loom.stop` `{reason?}`; `loom.resume` `{checkpoint?}` (a trace path or its `.ckpt`, bus-relative or absolute; default = the last turn). Unknown kinds are acked and ignored.

Steer and follow-up (inside a running turn): loom reads its inbox between model calls of a turn, never inside a tool call. `loom.steer` is read at that point (not acked) and its text is appended to the conversation as a user message before the next model call; several steers read together are appended in id order. It is also read once after a model call that produced a final answer: if one arrived, the run continues with that message while turns remain (`max_turns` still caps the turn; on the last turn the answer stands and the steer is handled as below). A steer has no reply of its own (the turn's `loom.result` answers) and carries no `constraints`: the budgets of the running turn apply. It is traced as `turn_notice` kind `steer` and is part of the persisted context. `loom.followup` is a `loom.task` that a running turn leaves unacked: it runs as the next user turn after the current one, in message-id order with other queued tasks, with its own `loom.result` (`meta.corr` = the follow-up id) and its `constraints` (lower-only). A `loom.steer` that reaches a turn boundary (no turn was running, or it arrived after the last in-turn read) is handled like a `loom.task` and starts a turn. Nothing is acked on the bus during a turn: a steer is acked at the next boundary, in id order, only after the context that holds it is written, so a crash or interrupt never loses one (a steer that never reached the conversation stays unacked and runs as a task). As soon as that context is written, the applied steer ids are recorded in the participant state (`steers_applied`); a restarted loom acks those at its first drain instead of running them, so a signal between the context write and the drain does not replay an applied steer. A crash also leaves an unconsumed follow-up unacked.

Loom -> host kinds, addressed to `--reply-to` when set, else `meta.reply_to` (when a valid single bus target, not `ALL`) else the request's `sender` (a structured sender such as `uid/project/iid` is a valid sender but not a valid target; use `--reply-to`), always with `meta.corr` = request id:
- `loom.result`: body = the turn's output; `data` `{request, status, exit_code, turns, user_turn, usage, trace, context_path?, run_id?, escalation?}`. `status`/`exit_code` as in section 3 (exit 3 does not end the loop). A failed control message (no checkpoint, unknown extract target, empty prompt) is answered with `status: harness_error`, `exit_code: 2` and `data.reason`; it is acked and loom keeps serving (exit 2 is only for startup/config errors). A turn lost to a crash: `status: interrupted`, `exit_code: 130`.
- `loom.extracted`: `{request, path: "blob/<t>/<id>.json", sha256, schema: "loom.context.v1"|"loom.summary.v1"}`; the summary blob is `{schema_version, summary}`, built without a model call.
- `loom.state`: `{state: started|idle|busy|stopped|exiting, reason?, turns_used, wall_ms}`.
- `job`: shared job event (spec 13.6) for `.loom/jobs` jobs: `summary` `<job_id> <verdict> rc=<rc>`, `data` `{name, verdict, rc, run_dir: ".loom/jobs/<id>.json", ts, supervisor: "loom", job_id}`; `RUNNING` on start, then `OK` (rc 0), `FAIL`, `GONE` (process vanished, rc null) or `KILLED`. Jobs already present at startup are not reported, except that a still-running one is reported when it ends.

Startup seeds: `--context-in PATH` loads a `loom.context.v1` into `state/<ID>.context.json` only when that file does not exist yet; `--context-pack PATH` text is appended to the cached prefix (`repo_summary`) of every fresh turn. Neither reads stdin in serve mode; an unreadable file is exit 2.

Exit codes: 0 `loom.stop` or `--idle-timeout`; 4 `--max-turns` (checked when the next task arrives, the task stays unacked), `--max-wall` (also cuts a running turn) or token budgets inside a turn (the loop continues); 130 SIGINT/SIGTERM (the running turn ends `interrupted`, `loom.state exiting` follows); 2 bad flags, bus layout newer than known, session name held by another live session. `--max-turns` here counts user turns; the per-turn agent step cap is `--max-agent-turns`.

Pinned by `cmd/loom/serve_test.go` and `pkg/filebus/filebus_test.go`.
