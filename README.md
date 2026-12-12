# Loom

[![Release](https://img.shields.io/github/v/release/choilab-jefferson/nexus.loom)](https://github.com/choilab-jefferson/nexus.loom/releases/latest)
[![Go 1.22+](https://img.shields.io/badge/go-1.22%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/dl/)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Loom is a small, dependency-free (Go stdlib only) agent CLI. It runs one bounded coding task against a model of your choice (Ollama, Anthropic, OpenAI, Gemini, ...) with a fixed tool set (read, search, edit, write, allowlisted commands, background jobs), workspace-confined file tools, hard turn/token/time budgets, and a JSONL trace. It is built to run unattended as a leaf worker, and works standalone with no configuration files (it does read a few optional host files and env vars; see [Nexus integration](#nexus-integration-optional)). Loom is not an OS sandbox: run it inside one when the inputs are untrusted.

Loom is a single-agent CLI: one agent, one bounded task per run. It has no sub-agent or orchestration features; multi-agent orchestration belongs to nexus (see [Use from nexus.lite](#use-from-nexuslite)). Switching providers is one flag: see [`examples/provider_switch.py`](examples/provider_switch.py).

**Running in Google Colab?** See the [Colab quickstart](docs/colab-quickstart.md) (notebook cells: prebuilt binary, Colab Secrets, Ollama, nexus.lite) or drive Colab from your terminal with the [Colab CLI guide](docs/colab-cli.md).

## Install

```bash
go install github.com/choilab-jefferson/nexus.loom/cmd/loom@latest   # needs Go 1.22+
make build            # from a clone; produces ./bin/loom
# or download a prebuilt binary: https://github.com/choilab-jefferson/nexus.loom/releases/latest
# or install via nexus-lite (PyPI): pip install nexus-lite && nexus-lite loom install
```

Maintainers: see [docs/release.md](docs/release.md) for the GitHub snapshot publish procedure.

## 60-second quickstart

```bash
# Smoke test, no model, no network
./bin/loom -p "hello" --provider mock

# Local model (Ollama must be running: `ollama serve`)
./bin/loom -p "add a unit test for foo()" --provider ollama

# Hosted model
export ANTHROPIC_API_KEY=sk-...
./bin/loom -p "fix the failing test" --provider anthropic --allow-cmd "go test"
```

The default `--provider auto` picks the first of `ANTHROPIC_API_KEY`, `GEMINI_API_KEY`/`GOOGLE_API_KEY`, `OPENAI_API_KEY` that is set, else a running Ollama (`OLLAMA_HOST`, default `127.0.0.1:11434`). If none is available, loom exits 2 with `no model provider configured: ...`. With `--provider ollama` and no server, it reports `ollama not reachable at ... (start it with ollama serve, ...)`.

## Usage

Run `loom` with no arguments (exit 2) or `loom --help` (exit 0) for the full list.

| Flag | Meaning |
|---|---|
| `-p "<text>"` | one-shot instruction (or `loom run --task-file task.json`) |
| `--provider` | `auto`, `ollama`, `openai`, `anthropic`, `gemini`, `google-agent-platform`, `google-agent-platform-openai`, `typesafe`, `mock` |
| `--model` | model id (provider default otherwise; see "Models" below) |
| `--workspace` | workspace root; the file tools (`read_file`, `search`, `edit_file`, `write_file`) are confined here. `run_command` / `job_start` children are not |
| `--allow-cmd "git status"` | allow a command prefix for `run_command` (repeatable; none by default). On `loom run` it is unioned with task.json `constraints.allow_commands`, then intersected with global/agent layers |
| `--open-wrapper NAME` | open one wrapper executable by exact name: `make`, `npm`, `npx` or `uvx` (repeatable; spec `constraints.open_wrappers`; none by default). Never implied by `--allow-cmd` or a glob, and it still needs a matching `--allow-cmd` prefix (e.g. `--open-wrapper npm --allow-cmd "npm test"`). `sh`, `bash`, `zsh`, `dash`, `fish`, `eval`, `exec`, `sudo`, `su` are never openable; an unknown or closed name exits 2. On `loom run` it is unioned with the spec, then intersected with `LOOM_GLOBAL_OPEN_WRAPPERS` / `LOOM_AGENT_OPEN_WRAPPERS` (comma-separated) if set. Recorded in the trace `run_start` (`open_wrappers`) and listed in `capabilities --json` |
| `--token-file PATH` | `KEY=VALUE` file of provider keys, read behind the environment (`run`, prompt mode, `resume`, `serve`); the only key file loom reads, never implicit |
| `--fallback-model PROVIDER:MODEL` | switch to this provider and model when the primary one is down or does not serve its model (repeatable, ordered; spec `constraints.fallback_models`; the flag replaces the spec list; none by default). Switches only after the provider's own retries are spent on a 429/5xx or a transport error, or on `model_not_found`; never on policy, auth, context-overflow or other 4xx errors. The failed call repeats on the next entry with the same context, and the run stays on it. Under `--phi` every entry must be local, else exit 2 at startup. One `provider_switch` trace event per switch; usage is summed and each `stop` event names the `provider` that answered. Listed in `capabilities --json` (`fallback_model`) |
| `--allow-fetch HOST[,HOST]` | enable the opt-in `fetch_url` tool for these exact hosts (repeatable; spec `constraints.fetch_domains`; **off by default**). An entry is a host or `host:port` (port 443 unless given; no wildcards). https GET only, no cookies or auth headers, redirects re-checked against the list (max 5), response text capped at `--max-tool-result-bytes`, non-text content refused, refused under `--phi` (recoverable `allowlist` error). A name that resolves to a loopback, private or link-local address is refused; only an IP literal or `localhost` you list may reach one. Intersected with `LOOM_GLOBAL_FETCH_DOMAINS` / `LOOM_AGENT_FETCH_DOMAINS` if set. The trace `tool_call` records the host only. Listed in `capabilities --json` (`fetch_url`) |
| `--pass-env NAME[,NAME\|PREFIX*]` | extra env vars for `run_command` children (repeatable; also `run`/`resume`, spec `constraints.pass_env`). ML defaults (PYTHONPATH, CUDA_*, HF_HOME, ...) pass already; secrets (`*TOKEN*`, `*_API_KEY`, ...) only by exact name, with a warning |
| `--tools a,b` | expose only these built-in tools to the model (repeatable; spec `constraints.tools`; default all). `run_command` is never exposed without `--allow-cmd`. A call to an unexposed tool returns a `tool_not_available` observation |
| `--read-glob G` / `--write-glob G` | confine file tools to matching workspace paths (repeatable; spec `constraints.read_globs` / `write_globs`; default `**`). A miss is a recoverable `path_not_allowed` observation. **Does not confine `run_command` children** |
| `--max-disallowed-tool-requests N` | end with status `constraint_failure` (exit 1) once one tool is refused more than N times (not exposed, not allowlisted, path not allowed); spec `constraints.max_disallowed_tool_requests`; unset = no limit |
| `--max-cmd-timeout S` | `run_command` `timeout_s` clamp (default 300): integer seconds or duration like `10m`; flag > `constraints.max_cmd_timeout_sec` > `LOOM_MAX_CMD_TIMEOUT` |
| `--max-tool-result-bytes N`, `--keep-tool-results K` | cap each tool result fed back to the model (default 4096, 256..262144); keep only the last K results verbatim, older ones become their first lines (also `run`/`resume`, spec `constraints.max_tool_result_bytes` / `constraints.keep_tool_results`) |
| `--model-config PATH`, `--reserve-tokens N` | per-model context/output budgets from a JSON file (`LOOM_MODEL_CONFIG`; template `examples/models.example.json`); see docs/contract.md |
| `--max-consecutive-tool-errors N` | end with `tool_error_strikes` (exit 1) after N consecutive tool errors (default 0 = unlimited) |
| `--max-repeat-calls N` | end with `repeated_call` (exit 1) after N consecutive identical tool calls (same tool and arguments, success or failure), with an in-band warning at N-1; spec `constraints.max_repeat_calls`; default 0 = off; 1 clamps to 2 so the model always gets one warned retry |
| `--output-schema PATH` | the final answer must validate against this JSON Schema (also `run`/`resume`/`serve`, spec `constraints.output_schema`). Invalid answers are fed back for up to 2 retries (`constraints.output_schema_retries`), then `output_schema_invalid`, exit 1; the validated JSON is the output / `loom.result` body. Stdlib validator, documented subset, unsupported keywords rejected: docs/contract.md |
| `constraints.readonly_commands` (task spec) | enable the shell-less `run_readonly` tool for `git` and/or `glab` (off by default); see docs/contract.md |
| `--max-output-tokens N` | per-response output cap (also `run`/`resume`); flag > spec > `LOOM_MAX_OUTPUT_TOKENS` > 8192 (ollama: 32768, as thinking tokens count) |
| `--max-turns`, `--max-total-tokens`, `--deadline`, `--max-tool-calls` | budgets |
| `--trace file.jsonl`, `--json` | trace output, machine-readable result |
| `loom resume <trace>` | continue an interrupted run |
| `--context-in F` / `--context-out F` | continue a conversation from / write it to a `loom.context.v1` file (`-` = stdin/stdout; spec keys `context_in`/`context_out`) |
| `--context-pack F` | inject an IKB context-pack text file (`-` = stdin) into the cached prefix: `ikb search ... --format context-pack \| loom -p '<task>' --context-pack -` (spec key `context_pack`) |
| `--on-compact-cmd "cmd.."` | after each compaction, run this allowlisted command (like `run_command`) and re-inject its stdout (8 KiB cap) as one user message; trace event `compaction_reinject` (spec key `on_compact_cmd`) |
| `--compaction fold\|summarize` | what a threshold compaction does (spec `constraints.compaction`; default `fold`, unchanged). `summarize` adds one extra model call that summarizes the folded span into one user message; its tokens count in `usage` and `--max-total-tokens`, the frozen prefix is reused unchanged, the summary rolls (at most one, replaced each time, size-capped and kept only if it fits under the fold target); a failed or over-budget call falls back to fold; trace event `compaction` carries `mode`. Overflow recovery always folds |
| `loom capabilities --json` | tools and providers as JSON |

Keys: `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`/`GOOGLE_API_KEY`, `TYPESAFE_API_KEY`.

What `--allow-cmd` can additionally open (web fetch, a nested agent, lite CLIs, pyexec, build wrappers), with copy-paste examples and the launcher caveat: [docs/opt-in-recipes.md](docs/opt-in-recipes.md).

## Conversations: one call = one user turn

Each loom call answers one user prompt (any number of model turns and tool calls). The caller owns the
prompt loop and the history: `--context-out` writes the conversation as `loom.context.v1` JSON, and
`--context-in` continues from it (the new `-p` prompt is appended). Both accept `-` for stdin/stdout, so
calls compose in a shell pipeline; the file is plain JSON you may trim, summarise, redact or merge
between calls, and it works across providers.

```sh
loom -p "create notes.txt" --provider anthropic --context-out ctx.json
loom -p "now show what you wrote" --provider gemini --context-in ctx.json --context-out ctx.json
loom -p "turn 1" --context-out - | loom -p "turn 2" --context-in - --context-out - > ctx.json
```

With `--context-out -` stdout carries only the context; the result/`--json` output goes to stderr.
A dangling `tool_call` or orphan `tool_result` is dropped with a note on stderr; invalid JSON or an
unknown `schema_version` exits 2. `loom resume <trace>` (interrupted run) is unchanged. Format and rules:
[docs/contract.md](docs/contract.md#conversation-context-loomcontextv1).

## Fewer turns on dependent steps

- `run_script(path, content, interpreter, args?)` writes the script (same checks as `write_file`) and runs `interpreter + [path] + args` (same checks as `run_command`) in one call. The argv is validated before the write, so a refused interpreter writes nothing. Throwaway helper scripts belong in `.loom/tmp/`: it is removed when the run ends (kept for resumable `paused`/`interrupted`/`budget_exhausted` runs) and never listed in `files_changed`; docs/contract.md "Scratch directory".
- `run_command` and `run_script` take `then_read: [path, ...]` and `then_read_stdout_last_line: true`: after the command exits, loom appends those workspace files (read through `read_file`: same confinement, deny globs and caps; at most 8) under `--- then_read <path> ---`. A refused or missing file appends the `read_file` error text instead. Compute then read the next input in one call. See docs/contract.md "run_script and then_read".
- `read_file` takes `paths: [path or glob, ...]` to read several files in one call (for example `stages/*.md`): each under `--- <path> ---`, at most 8 per call with the rest named, each capped like a single read and the whole result at that cap times the files read. Globs stay inside the workspace and skip refused matches without naming them. See docs/contract.md "Read tool".

## Background jobs

For long ML runs that exceed the `run_command` timeout clamp. Jobs run allowlisted argv (no shell) and outlive a single tool call.

- `job_start(argv, detach?)` returns a `job_id`; `job_status(job_id)` gives status (`running`/`exited`/`killed`), exit code, pid.
- `job_log(job_id, tail_n?)` returns the last lines of the log (default 50); `job_wait(job_id, timeout_s?)` blocks until exit (default 30, clamped like `run_command`) and returns status plus log tail.
- `job_kill(job_id)` kills the job's process group.
- State and output live in `<workspace>/.loom/jobs/<id>.{json,log}`; the checkpoint records `job_ids`, so `loom resume` can inspect, wait on, or kill them.
- With `NEXUS_LITE_JOBS_ROOT` (or `--jobs-root DIR`, which wins) set, jobs are stored in the nexus-lite job-record layout `<root>/<job_id>/` instead (nexus-lite `docs/specs/job-record.md`, spec_version 1); see [docs/contract.md](docs/contract.md#background-jobs-additive).
- Non-detached jobs are killed when the run exits. `detach: true` jobs survive it and can be inspected from a later invocation on the same workspace.
- The command must match `--allow-cmd`, same as `run_command`.

```sh
loom -p "train with train.py, detached, then report the log tail" --allow-cmd "python train.py"
```

## Loop mode

`loom serve` keeps one loom alive and controls it through a directory instead of a terminal: the nexus **file bus** (spec: nexus.lite `docs/specs/file-bus.md`, sections 3-7 and 13). A host sends messages into `msg/<name>/`, loom answers into the host's inbox. There is no TTY, no stdin and no chat UI, and loom never opens SQLite; the bus client is Go stdlib only (`pkg/filebus`). One-shot `loom -p` / `loom run` are unchanged.

```sh
loom serve --bus-dir .nexus/bus --name loom-a1 --workspace . --provider anthropic \
  --allow-cmd "go test" --max-turns 20 --max-wall 2h --idle-timeout 30m
```

| Flag | Meaning |
|---|---|
| `--bus-dir DIR`, `--name ID` | bus directory (or `NEXUS_BUS_DIR`) and the session name; hosts send to `msg/<ID>/` |
| run flags | `--provider`, `--model`, `--workspace`, `--allow-cmd`, `--phi`, budgets and capability flags, as for `loom -p`; they apply to every user turn |
| `--max-turns N` | user turns for the whole session (0 = unlimited). The per-turn agent step cap is `--max-agent-turns` (default 8) |
| `--max-wall D`, `--idle-timeout D` | session wall-clock budget (exit 4); no message for D (exit 0) |
| `--on-job-exit notify\|turn` | default `notify`: a job exit only emits a `job` message; `turn` also starts one synthetic user turn |
| `--report-to NAME` | target for events outside a request (`started`, `job`, ...); default is the last requester |
| `--reply-to NAME` | send every reply to NAME instead of the sender (structured senders like `uid/project/iid` are not bus targets) |
| `--context-in F`, `--context-pack F` | seed the session from a `loom.context.v1` file (only when no state file exists yet); append a context-pack text file to the cached prefix |
| `--poll-interval`, `--notify-tcp host:port` | poll fallback (default 1s, backs off while idle); optional loopback TCP wake-up endpoint |

How it works: loom registers `sess/<ID>.json` (heartbeat every ttl/3), wakes on a Unix datagram (or the poll), and reads its inbox (cursor `_default`) **at turn boundaries, and between model calls of a running turn for `loom.steer`**. `loom.task` / `loom.prompt` runs one user turn on the persistent `loom.context.v1` (`state/<ID>.context.json`, kept across restarts) and answers with `loom.result` (status, exit code, usage, trace pointer). Control messages are handled and acked immediately:

| Host -> loom | Effect |
|---|---|
| `loom.task` / `loom.prompt` / `dm` | one user turn (`dm` = plain nexus/lite `bus send`, body is the prompt); `data.prompt` (or the body), `context_files`, `constraints` (budgets can only be lowered) |
| `loom.inject` | append `messages` and workspace files (read under the usual path policy) to the context |
| `loom.extract` | write `blob/<requester>/<id>.json` (`context` or `summary`) and reply `loom.extracted` with path and sha256 |
| `loom.steer` | inside a running turn: append `prompt` (or the body) as a user message before the next model call (never mid-tool), acked at the boundary once persisted; traced as `turn_notice` kind `steer`. While idle it starts a turn like `loom.prompt` |
| `loom.followup` | same shape as `loom.task`; queued, runs as the next user turn after the current one with its own `loom.result` |
| `loom.stop` | ack, emit `loom.state stopped`, exit 0; later messages stay unacked |
| `loom.resume` | continue the interrupted or budget-stopped turn from its checkpoint |

Loom -> host: `loom.result`, `loom.extracted`, `loom.state` (`started|idle|busy|stopped|exiting`) and the shared `job` kind for `.loom/jobs` jobs (`RUNNING` on start, `OK|FAIL|GONE|KILLED` on exit). A crash during a turn is reported on restart as `loom.result` `status: interrupted`, exit code 130; the turn is re-run only on `loom.resume`. Jobs started with `job_start` are killed when their turn ends unless `detach: true`. Exit codes: 0 stop or idle timeout, 4 budget, 130 signal, 2 config error. Details: [docs/contract.md](docs/contract.md#loop-mode-loom-serve-additive).

## Models

Defaults: gemini `gemini-3.8-flash`, anthropic `claude-sonnet-5-5`, openai `gpt-4o-mini`, ollama `qwen3:4b` (`qwen3.5:4b-mlx` on macOS). Override with `--model` or `LOOM_MODEL`.
List the ids your key can use (network call, only when invoked): `loom models --provider gemini|openai|anthropic|ollama [--json]`.
An unknown id fails fast on the first call with exit 2 and `loom: model "X" not found or not served by provider P; run "loom models --provider P" ...` (no retry, no allowlist). See docs/contract.md.

## Safety model

- File tools resolve symlinks and refuse paths outside `--workspace` (`path_escape`, also a write through a symlink) or matching deny globs; `--read-glob` / `--write-glob` narrow them further (`path_not_allowed`). `path_escape` and `path_not_allowed` are recoverable: the model gets a tool error, the attempt is traced as `policy_violation_recovered`, and the run continues. A path escape is fatal (exit 2) only in PHI mode; deny-glob matches and PHI cloud refusals are always fatal.
- The OS sandbox around loom is the hard boundary. The workspace and glob limits confine loom's file tools only; they do not confine `run_command` / `job_start` children.
- Only the tools in `--tools` are offered to the model; `run_command` and `run_script` are offered only when a command is allowlisted.
- `run_command` children are not confined by the read/write globs: they run with your filesystem permissions. Do not rely on the globs to protect inputs when `run_command` is exposed.
- `run_command` and `run_script` run only allowlisted argv prefixes (global ∩ agent ∩ task), never through a shell; interpreter eval flags are rejected. Shell and launcher executables are refused by name even when allowlisted: `sh`, `bash`, `zsh`, `dash`, `fish`, `eval`, `exec`, `sudo`, `su` can never be opened; `make`, `npm`, `npx`, `uvx` are closed by default and only the user opens them, one exact name per `--open-wrapper`; inline-eval args (`-c`, `--eval`, `$(`) stay refused for an opened wrapper too. An opened `make`/`npm` runs workspace-defined recipes or scripts through a shell (and `npx`/`uvx` fetch and run packages), so opening one trusts files the agent can edit; see docs/contract.md. A script's own file access is not confined by the globs (same as any `run_command` child).
- `job_start` uses the same allowlist, env scrub and process-group kill as `run_command`; non-detached jobs are killed when the run exits, `detach` jobs outlive it.
- API keys are scrubbed from child-process environments and redacted in errors.
- Budgets (turns, tokens, tool calls, deadline) end the run with a defined exit code and trace.
- Consecutive tool errors are unlimited by default (`MaxToolStrikes = 0`). `--max-consecutive-tool-errors N` (or `constraints.max_consecutive_tool_errors`) opts in to ending the run with `tool_error_strikes` (exit 1) after N in a row.

## Parallel runs

Many loom processes can run at once (e.g. one per task) if each has its own `--trace` and its own `--workspace`.

- Distinct `--trace` paths never collide (the checkpoint is `<trace>.ckpt`, written atomically). `--trace ""` means no trace and no resume.
- A second process on the same `--workspace` or the same `--trace` is refused immediately with exit 2 and a one-line error (advisory `flock`, released by the kernel when a process dies, so there are no stale locks and no lock files). Unix only; elsewhere the check is a no-op.
- Background job state (`.loom/jobs`) is per workspace; detached jobs keep running after the lock is released.
- Provider rate limits and API-key quotas are shared across processes, so many parallel runs may hit 429s.

## Exit codes

| Exit Code | Constant | Meaning |
|---|---|---|
| `0` | `policy.ExitOK` | Task completed within turn budget |
| `1` | `policy.ExitTaskFail` | Task failure: provider error, `max_turns` exhausted, tool-error strikes, or `constraint_failure` (repeated refused tool requests) |
| `2` | `policy.ExitHarnessErr` | Fatal harness error, missing key, or a fatal `policy.ViolationError` (deny glob, PHI refusal, path escape in PHI mode) |
| `3` | `policy.ExitEscalate` | Structured `escalation_required` JSON payload emitted on stdout |
| `4` | `policy.ExitBudget` | Token, deadline or tool-call budget exhausted |
| `130` | `policy.ExitInterrupted` | SIGINT/SIGTERM; resumable via `loom resume <trace>` |

`loom capabilities --json` is the machine-readable contract (tools, providers, exit codes). Building your own harness around loom: [`docs/build-your-own-harness.md`](docs/build-your-own-harness.md). Details: [`docs/spec/loom-v0.1.md`](docs/spec/loom-v0.1.md). Colab: [`docs/colab-quickstart.md`](docs/colab-quickstart.md).

## Nexus integration (optional)

Nothing here is needed to use loom. These features only activate when the files or env vars exist or when you opt in. Loom is not free of host state: it reads `AGENTS.md`, an optional `--token-file` and `NEXUS_SENSITIVITY` as listed below (the standard provider env vars are read too).

- **AGENTS.md autoload**: the first non-empty `AGENTS.md` found walking up from the workspace to the enclosing git root (only the workspace itself when there is no git root; capped at 12,000 bytes) is loaded into the prompt prefix. Disable with `--no-agents-md` or `LOOM_NO_AGENTS_MD=1`.
- **Host-managed context**: loom reads no Nexus STM or project state. The host passes context via the prompt, `task_slice.context_files`, or `--context-in` / `--context-out`.
- **`--phi`**: local-only model confinement (non-local endpoints are refused). `NEXUS_SENSITIVITY=phi` in the environment turns it on too, even without the flag; it also makes a path escape fatal.
- **Provider keys**: the host passes them as environment. Lookup order per provider is the standard env var, then the `NEXUS_*` alias (`NEXUS_ANTHROPIC_API_KEY`, `NEXUS_OPENAI_API_KEY`, `NEXUS_GEMINI_API_KEY`, `NEXUS_GOOGLE_AGENT_API_KEY`), then, only when you pass `--token-file PATH` (`run`, prompt mode, `resume`, `serve`), a `KEY=VALUE` file at that path (`#` comments, optional `export `, quotes stripped; an unreadable file exits 2). Without the flag no key file is read, in particular not `~/.config/nexus/tokens.env`: a key that exists only there ends in exit 2 with a hint naming `--token-file`. `run_command` children get no token unless you name it, e.g. `--allow-cmd ikb --pass-env IKB_MCP_TOKEN`; there is no implicit token injection.

- **google-agent-platform**: the only provider with extra required config: a GCP project via `NEXUS_GCP_PROJECT` (optional `NEXUS_GCP_LOCATION`, default `global`) or a JSON file `{"project","location"}` at `NEXUS_GAP_CREDIT_CONFIG` / `$NEXUS_CONFIG_HOME/google-agent-platform-credit.json`. Without it the provider fails with a clear error; all other providers are independent of nexus.
- **google-agent-platform-openai**: Agent Platform's OpenAI-compatible endpoint for partner/open models (e.g. `openai/gpt-oss-120b-maas`); same project/location config, key sent as `x-goog-api-key`. `LOOM_EXTRA_BODY` (JSON object merged into OpenAI-compatible chat requests) and `LOOM_GENERATION_CONFIG` (merged into Gemini `generationConfig`) carry model-card sampling and thinking settings. HTTP resilience: `LOOM_HTTP_TIMEOUT` sets the per-request HTTP timeout (Go duration like `90s`, or bare seconds; default `600s`, since non-streamed reasoning responses can take minutes before headers arrive). Provider `ollama` has no HTTP timeout by default (local generations can take minutes before headers arrive); `LOOM_OLLAMA_TIMEOUT` or an explicit `LOOM_HTTP_TIMEOUT` sets one. Provider `openai` pointed at a loopback or private address (`OPENAI_BASE_URL` for sglang, vLLM, llama.cpp) has no default HTTP timeout either; an explicit `LOOM_HTTP_TIMEOUT` sets one. `LOOM_RETRY_MAX_WAIT` is the total wait budget for HTTP 429 responses that carry no `Retry-After` (same format; default `90s`; `0` falls back to the short 3-retry backoff). Without it, 429 retries wait 2, 4, 8, 16, 30, 30 s (each wait capped at 30 s, the last clipped to the budget); 5xx keeps the short 0.5/1/2 s backoff and a `Retry-After` header is honored as sent.

### Use from nexus.lite

[nexus.lite](https://github.com/choilab-jefferson/nexus.lite) is the intended orchestrator. Loom is invoked as a plain subprocess; no nexus.lite code is needed on the loom side:

```bash
loom run --task-file task.json --workspace . --provider auto --json   # check the exit code
loom capabilities --json                                             # feature discovery
```

## License

MIT, see [LICENSE](LICENSE).

## Hermetic tests

Packages that can touch Nexus state carry a `hermetic_test.go` `TestMain` that points `HOME` and `NEXUS_CONFIG_HOME` at a temp dir and unsets `NEXUS_SENSITIVITY`, `LOOM_NO_AGENTS_MD`. Today that is six packages: `pkg/compact`, `pkg/engine`, `pkg/filebus`, `pkg/policy`, `pkg/providers`, `pkg/tools`. `cmd/loom` and `pkg/trace` have none because their tests touch no Nexus state; add one when a new package starts reading Nexus env or files.
