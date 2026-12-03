# Loom v0.1 — Technical Specification for the Nexus Local & Direct-API Leaf Execution Harness

> Status: Implemented in Go 1.22+ (`nexus.loom`, zero external module dependencies).
> Scope: Single-binary in-process leaf execution harness (`cmd/loom`, `pkg/{policy,compact,tools,providers,engine,trace}`). No resident `loomd` daemon.

---

## 1. Design Philosophy & Scope

Loom v0.1 is the Nexus in-house, zero-dependency Go leaf execution harness designed to run bounded coding tasks inside an isolated workspace or git worktree.

1. **Single Static Go Binary (`CGO_ENABLED=0`)**: Eliminates Python/Node CLI boot overhead and external MCP subprocess cold start by embedding first-order filesystem, search, and command execution tools directly in-process.
2. **No Resident Sidecar (`loomd` Omitted)**: All tools execute in-process with sub-millisecond startup. Model KV-cache residency is delegated to the serving engine (`keep_alive: -1` on Ollama; ephemeral prompt caching on Anthropic) paired with strict prefix immutability (Invariant I2).
3. **Dual Model Transport + Nexus Token Store Integration**: Supports local open-weight models via Ollama alongside direct HTTP API clients (`openai`, `anthropic`/`anthropic-api`, `gemini`/`gemini-api`, `google-agent-platform`/`vertex`, `typesafe`/`jev`) and a deterministic `mock` replay provider. Call-time API keys are resolved from the environment, then from a file given with `--token-file`, and scrubbed from all child processes spawned via `run_command`. Under `PHIMode`, cloud and non-local endpoints are hard-blocked at the policy layer.
4. **Automatic `AGENTS.md` Prefix Freezing (`pkg/engine`)**: Automatically discovers `AGENTS.md` (walking up from worktrees/submodules) to populate `PrefixHeader.RepoSummary` (Invariant I2). Context is host-managed: the host passes it via the prompt, `task_slice.context_files`, or `--context-in`/`--context-out`; loom reads no Nexus STM.

---

## 2. Core Engine Invariants (I1–I4)

| Invariant | Name | Rule & Enforcement |
|---|---|---|
| **I1** | Bounded Single-Agent Leaf Loop & `StopReason` Normalization | Loom is strictly a leaf executor (`max_turns` bounded, no recursive sub-agent dispatch tool). Provider stop strings are normalized to 5 canonical kinds (`end_turn`, `tool_use`, `max_tokens`, `error`, `unknown`). If `len(ToolCalls) > 0`, `StopToolUse` is forced regardless of raw vendor `finish_reason`. `StopUnknown` retries once, then exits `2` if persistent. |
| **I2** | Prefix Immutability | `PrefixHeader` (`SystemPrompt` + canonical sorted `ToolSchemasJSON` + `RepoSummary` from `AGENTS.md`) is frozen at run start. Its SHA-256 digest (`PrefixHash()`) is verified before every turn and logged in JSONL traces (`frozen_prefix_hash`, `rendered_prefix_hash`). Volatile state such as host-supplied context is placed in the initial user turn, never the system prefix. Any mid-run mutation exits `2`. |
| **I3** | Prefix-Preserving Pre-Send Compaction | Before every `Provider.Chat` call, `CompactMessages` estimates total context tokens (`max(1, len(s)/4)`). When tokens exceed `maxContextTokens`, older `tool` messages outside the `keepRecent` window are deterministically folded into `[loom:folded turn=N sha256=... bytes=... lines=... preview=...]` while preserving `PrefixHeader`, the initial user task prompt, and salient test/linter error lines (`FAIL`, `ERROR`, `AssertionError`, `panic`). Optional `--compaction summarize` adds one extra model call (same frozen prefix) whose reply is appended as one user message; failure falls back to folding. |
| **I4** | Capability Intersection & Workspace Confinement | Every file operation resolves symlinks (`ResolveScopedPath` via `filepath.EvalSymlinks` walk) and blocks paths escaping `Workspace` or matching `DenyGlobs` (`.git/**`, `.env*`). Command execution (`run_command`) forbids shell wrappers (`sh`, `bash`, `zsh`, `dash`, `fish`, `eval`, `exec`, `sudo`, `su`: never openable) and refuses `make`, `npm`, `npx`, `uvx` unless the user names them with `--open-wrapper` (they still need an allowlisted prefix), passes only an allowlisted child environment (everything else dropped), resolves argv[0] via `exec.LookPath` and rejects workspace binaries, bounds timeout (300s) and output (1 MiB), kills the process group; background jobs (`job_start`) share the same argv policy and env scrub but have no timeout: non-detached jobs are killed (process group) when the run exits, while `detach=true` jobs deliberately outlive the run (opt-in exception to "run ends => nothing running"); `run_command` is NOT a sandbox (child keeps the user's filesystem/network access), and validates `argv` token prefixes against `IntersectAllowCommands(global, agent, task)` (global/agent layers from `LOOM_GLOBAL_ALLOW_COMMANDS` / `LOOM_AGENT_ALLOW_COMMANDS`, `;`-separated). PHI cloud refusal, deny-glob matches and (in PHI mode only) path escapes or symlink writes return `*policy.ViolationError` (Kind `fatal`) and exit immediately with code `2`; outside PHI mode a path escape or symlink write is Kind `path_escape` and recoverable, as are `path_not_allowed` and command-policy violations (allowlist mismatch, shell wrapper, interpreter eval flag, malformed argv): returned to the model as a tool error (trace `policy_violation_recovered`, counted toward `--max-consecutive-tool-errors` when set; default `0` = unlimited). |

---

## 3. Package Layout

```text
loom/
├── go.mod                      # module github.com/choilab-jefferson/nexus.loom (Go 1.22+, zero external dependencies)
├── Makefile                    # build, test, clean targets
├── .gitlab-ci.yml              # GitLab CI lint (gofmt/go vet) and test/build pipeline
├── cmd/loom/main.go            # CLI entrypoint (run, -p, capabilities)
└── pkg/
    ├── policy/                 # Invariant I4: symlink scope, allow_commands intersection, argv validation, --token-file reader
    │   ├── policy.go
    │   └── policy_test.go
    ├── compact/                # Invariants I2 & I3: PrefixHeader SHA-256 + pre-send token folding
    │   ├── compact.go
    │   └── compact_test.go
    ├── tools/                  # §4 Built-in tools + canonical sorted JSON schemas + subprocess env scrubbing
    │   ├── tools.go
    │   └── tools_test.go
    ├── providers/              # §5 Ollama, OpenAI, Anthropic, Gemini, GoogleAgentPlatform, TypeSafe, and ScriptedMock providers
    │   ├── providers.go
    │   └── providers_test.go
    ├── trace/                  # §8 JSONL event stream writer
    │   └── trace.go
    └── engine/                 # Bounded leaf execution loop + task.json parser
        ├── engine.go
        └── engine_test.go
```

---

## 4. Built-in Tools & Subprocess Secret Scrubbing (`pkg/tools`)

All tool schemas are deterministically sorted by name in `CanonicalToolSchemasJSON()` so `PrefixHeader.PrefixHash()` never varies across invocations.

| Tool | Parameters | Behavior & Policy Gate |
|---|---|---|
| `read_file` | `path`, `start_line`, `end_line` | Resolves path via `ResolveScopedPath(..., write=false)`, enforces `MaxReadLines` (default 400) and `MaxOutputBytes` (default 4 KiB). |
| `list_dir` | `path` | Lists directory entries inside workspace, omitting `.git` and `.env*`. |
| `search` | `pattern`, `path`, `max_matches` | Pure Go `regexp` walk confined to workspace, skipping `.git`, `.worktrees`, `node_modules`, denied globs, and binary files. |
| `edit_file` | `path`, `edits: [{target, replacement}]` (legacy top-level `target`/`replacement` accepted) | Resolves path via `ResolveScopedPath(..., write=true)`; under the file's write lock reads the file as it is now and replaces every block's unique `target` (exact, else whitespace/typography-tolerant), all blocks or none; keeps BOM and line endings; returns a unified diff. See contract.md "Write tools". |
| `write_file` | `path`, `content` | Resolves path via `ResolveScopedPath(..., write=true)`, creates parent directories inside workspace, and writes `content`; an existing file only when this run read it and it has not changed since. See contract.md "Write tools". |
| `run_command` | `argv []string`, `timeout_s int`, `then_read`, `then_read_stdout_last_line` | `timeout_s` is clamped to `max_cmd_timeout_sec` / `--max-cmd-timeout` / `LOOM_MAX_CMD_TIMEOUT` (default 300). Validates `argv` via `policy.ValidateCommandArgv` and executes `exec.CommandContext` with `Dir = Workspace` and no shell (`shell=false`). Scrubs call-time API keys (`NEXUS_ANTHROPIC_API_KEY`, `NEXUS_GEMINI_API_KEY`, `NEXUS_GOOGLE_AGENT_API_KEY`, `TYPESAFE_API_KEY`, etc.) from `cmd.Env`. No token is injected implicitly (not for `ikb` either); a child gets one only via `--pass-env NAME`. |
| `run_script` | `path`, `content`, `interpreter []string`, `args []string`, `timeout_s int`, `then_read`, `then_read_stdout_last_line` | Writes `content` via the `write_file` path, then runs `interpreter + [path] + args` via the `run_command` path (argv validated before the write). See contract.md "run_script and then_read". |
| `job_start` | `argv []string`, `detach bool` | Starts an allowlisted argv in the background (same `ValidateCommandArgv`, argv0 resolution and env scrub as `run_command`; no shell; own process group). Output goes to `.loom/jobs/<id>.log`, record to `.loom/jobs/<id>.json`. Returns the record with `job_id`. Non-detached jobs are killed when the run exits; `detach=true` survives it. |
| `job_status` | `job_id` | Returns `status` (`running`/`exited`/`killed`), `exit_code`, `pid`, `detached`. |
| `job_log` | `job_id`, `tail_n int` | Last `tail_n` log lines (default 50). |
| `job_wait` | `job_id`, `timeout_s int` | Blocks until exit or `timeout_s` (default 30, clamped like `run_command`); returns record + log tail. |
| `job_kill` | `job_id` | SIGKILL to the job's process group; status `killed`. |
| `escalate` | `reason`, `minimal_context`, `attempted []string` | Terminates the run with Exit Code `3` and emits a structured `escalation_required` JSON payload on stdout. |

---

## 5. Model Providers & Nexus Token Store (`pkg/providers`)

### 5.1 Key Resolution (environment, optional `--token-file`)

`policy.LoadTokenFile(path)` (flag `--token-file PATH`) loads a `KEY=VALUE` file; it is the only key file loom reads, and nothing is loaded without the flag. `ResolveAPIKey(keys...)` checks `os.Getenv` first (standard name, then the `NEXUS_*` alias) and falls back to that file. A key present only in `~/.config/nexus/tokens.env` is not found (exit 2, hint names `--token-file`). All HTTP errors are passed through `RedactSecret(msg, secret)` to scrub raw keys and `AIza...` / `sk-...` tokens.

### 5.2 Provider Implementations

Model ids are never validated against a built-in list. A 404 (or a 400 naming an unknown/unsupported model) from the provider becomes `ModelNotFoundError`: exit 2, status `model_not_found`, no retry. `loom models --provider P` lists served ids (Gemini `GET /v1beta/models`, OpenAI-compatible `GET /v1/models`, Anthropic `GET /v1/models`, Ollama `GET /api/tags`). Defaults: see docs/contract.md "Models".


1. **`OllamaProvider` (`ollama`)**: Calls `POST /api/chat` with `stream: false`, `keep_alive: -1`, and fixed `options.num_ctx: 32768`. Under `PHIMode`, verifies the endpoint resolves to loopback or RFC1918 private IP (`IsLocalEndpoint`).
2. **`OpenAIProvider` (`openai`)**: Calls `POST /v1/chat/completions` using `ResolveAPIKey("NEXUS_OPENAI_API_KEY", "OPENAI_API_KEY", "LOOM_API_KEY")`. Refused under `PHIMode` unless pointed at a local loopback/private endpoint.
3. **`AnthropicProvider` (`anthropic`, `anthropic-api`)**: Resolves `NEXUS_ANTHROPIC_API_KEY` / `ANTHROPIC_API_KEY` (default model `"claude-sonnet-5-5"`). Calls `POST https://api.anthropic.com/v1/messages` with `cache_control: {"type": "ephemeral"}` on the frozen system block and tool schema list, and full multi-turn `tool_use` / `tool_result` content block serialization. Always refused under `PHIMode`.
4. **`GeminiProvider` (`gemini`, `gemini-api`)**: Resolves `NEXUS_GEMINI_API_KEY` / `GEMINI_API_KEY` and sends `"x-goog-api-key"` in the HTTP header to `POST /v1beta/models/{model}:generateContent` (default `"gemini-3.8-flash"`). Preserves `ThoughtSignature` on `functionCall` parts across multi-turn tool invocations, serializes tool results as `functionResponse`, and skips `thought: true` reasoning parts when extracting text output. Always refused under `PHIMode`.
5. **`GoogleAgentPlatformProvider` (`google-agent-platform`, `vertex`)**: Resolves `NEXUS_GOOGLE_AGENT_API_KEY` from the environment (or `--token-file`) and reads `project` and `location` (default `"global"`) from `$NEXUS_GAP_CREDIT_CONFIG` or `~/.config/nexus/google-agent-platform-credit.json` (or `NEXUS_GCP_PROJECT` / `NEXUS_GCP_LOCATION`). Calls `https://{host}/v1/projects/{project}/locations/{location}/publishers/google/models/{model}:generateContent` with `"x-goog-api-key"` header (default model `"gemini-3.8-flash"`). Always refused under `PHIMode`.
6. **`TypeSafeProvider` (`typesafe`, `jev`)**: Resolves `TYPESAFE_API_KEY` and calls `POST https://api.typesafe.ai/v1/systemone` with `model: "jev-latest"`, `state: {"context": ...}`, and `questions: {"q1": {"type": "noul", "instructions": ...}}`. Always refused under `PHIMode`.
7. **`ScriptedMockProvider` (`mock`)**: Deterministic in-memory replay transport recording per-turn `PrefixHash` and message history for unit tests and unattended CI verification.

---

## 6. `AGENTS.md` Autoload (`pkg/engine`)

1. **`DiscoverAgentsMD(workspace)`**: Walks up from `workspace` to the enclosing git root (covering `.worktrees/worker-*` and git submodules) to read `AGENTS.md` (capped at 12,000 bytes). Unless `--no-agents-md` or `LOOM_NO_AGENTS_MD=1` is set, this content is placed in `PrefixHeader.RepoSummary` so project rules are part of the immutable cached prefix.
2. **Host-managed context**: loom does not read Nexus STM or project IDs (it does read `AGENTS.md`, the optional `--token-file` and `NEXUS_SENSITIVITY`; see sections 1, 5 and 6). Continuity context comes from the host via the prompt, `task_slice.context_files`, or `--context-in`/`--context-out`.

---

## 7. CLI Contract & Exit Codes (`cmd/loom`)

> The machine-readable contract (versioned JSON schemas, trace events, exit codes) is in [../contract.md](../contract.md).

```bash
# Task-file execution mode
loom run --agent <name> --task-file <task.json> --workspace <dir> \
  [--provider ollama|openai|anthropic|anthropic-api|gemini|gemini-api|google-agent-platform|typesafe|mock] \
  [--model <m>] [--trace <jsonl>] [--phi] [--no-agents-md] [--non-interactive] [--no-daemon] [--json] \
  [--allow-cmd "pytest"] [--pass-env NAME[,PREFIX*]] [--max-output-tokens N] [--max-cmd-timeout S]
# run: --allow-cmd is UNIONed with task.json constraints.allow_commands, then intersected with global/agent layers

# Single-shot prompt mode
loom -p "<instruction>" [--workspace <dir>] \
  [--provider ollama|openai|anthropic|anthropic-api|gemini|gemini-api|google-agent-platform|typesafe|mock] \
  [--model <m>] [--max-turns 8] [--max-context-tokens 28000] \
  [--allow-cmd "pytest"] [--pass-env NAME[,PREFIX*]] [--max-output-tokens N] [--max-cmd-timeout S] \
  [--trace <jsonl>] [--phi] [--no-agents-md] [--json]

# Capability negotiation
loom capabilities --json
```

| Code | Constant | Meaning | Output Contract |
|---|---|---|---|
| `0` | `ExitOK` | Task completed within turn budget | Final assistant output on stdout (or `TaskResult` JSON with `--json`) |
| `1` | `ExitTaskFail` | Retryable task failure, provider error, or `max_turns` exhausted | Diagnostic error on stderr (or `TaskResult` JSON with `--json`) |
| `2` | `ExitHarnessErr` | Fatal harness invariant error or fatal `*policy.ViolationError` (deny glob, PHI refusal, path escape in PHI mode) | Violation reason on stderr |
| `3` | `ExitEscalate` | Model invoked `escalate` tool (`escalation_required`) | Structured `EscalationPayload` JSON on stdout |
