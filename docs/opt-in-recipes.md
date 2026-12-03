# Opt-in recipes: what `--allow-cmd` can open

Loom runs no command by default. A user opens commands explicitly with `--allow-cmd "<prefix>"`
(repeatable; spec `constraints.allow_commands`). This page lists what that can additionally
unlock, with a copy-paste example per row and where each one stops. Every example below is
replayed by a unit test (`cmd/loom/optin_recipes_test.go`): a scripted mock provider issues the
calls against stub executables, so the allowed outcome and every stated refusal are checked
without a model or network.

## Rules these recipes rely on

- Policy checks **argv0 and the token prefix only**. `--allow-cmd "curl"` matches any
  `curl ...`; `--allow-cmd "claude -p"` matches `claude -p <anything>`.
- A bare argv0 matches only an executable found on `PATH` outside the workspace.
- Any argument that is exactly `-c` or `--eval`, or contains `$(` or a backtick, is refused for every
  command (`policy_violation_recovered`, kind `eval_flag`). Inline-code flags such as `-e`/`-p` are
  refused only for interpreters (`python*`, `perl*`, `ruby*`, `php*`, `lua*`, `node`, `nodejs`, `deno`, `bun`).
- `run_command` children get a scrubbed environment (`--pass-env`, below) and a 300 s clamp
  (`--max-cmd-timeout`); stdout and stderr are capped at 1 MiB per call (head and tail kept) and the
  model sees at most `--max-tool-result-bytes` (default 4096) of it. Use `job_start` for anything longer.
- The workspace and glob limits confine loom's file tools only, not what an opened command does.

## Recipes

| Opt-in | Copy-paste | Where it stops |
|---|---|---|
| Web fetch | `--allow-fetch example.org` | Enables the `fetch_url` tool for the named exact hosts only (host or host:port, port 443 unless given): https GET, redirects re-checked against the same list, private and reserved addresses refused unless named as an IP literal or `localhost`. Exits 2 under `--phi`. Prefer it to `--allow-cmd "curl"`, which has no host confinement and whose `-o` can write outside the workspace |
| Nested agent | `--allow-cmd "claude -p"` or `--allow-cmd "loom -p"` | `-p` is refused only for interpreters, so it is fine here. A prompt argument containing `$(` or a backtick is refused. The outer allowlist does not bound the inner agent: it runs under its own policy. 300 s clamp: start it with `job_start` |
| lite CLIs | `--allow-cmd "nexus-lite job" --allow-cmd "nexus-lite delegate" --allow-cmd "nexus-lite bus send"` | Prefix match only (`nexus-lite bus read` is refused by the example above). See the launcher caveat |
| pyexec | `--allow-cmd "nexus-lite pyexec"` and a `run_script` call with `interpreter: ["nexus-lite","pyexec"]` | The script path must stay in the workspace (`run_script` validates the whole argv before writing) |
| Build wrappers | `--open-wrapper make --allow-cmd "make test"` | `make`, `npm`, `npx`, `uvx` only, by exact name, never via `--allow-cmd` alone or a glob. `sh`, `bash`, `zsh`, `dash`, `fish`, `eval`, `exec`, `sudo`, `su` can never be opened |

### Web fetch

```sh
loom -p "fetch https://example.org/data.json and summarize it" --allow-fetch example.org
```

The model calls `fetch_url {"url": "https://example.org/data.json"}`. A URL whose host is not in the
`--allow-fetch` list, or that resolves to a private address, is returned as a recoverable refusal.
`--phi --allow-fetch` exits 2 at startup. `--allow-cmd "curl"` still works, but loom does not confine
its hosts or its output paths.

### Nested agent

```sh
loom -p "ask a second agent to review src/ and report" \
  --allow-cmd "claude -p" --pass-env ANTHROPIC_API_KEY
```

The child environment is scrubbed, so the API key reaches the nested agent only when named by its
exact name with `--pass-env` (a prefix such as `ANTHROPIC_*` never carries a secret-looking name;
loom prints a warning and traces `env_secret_passed`). Without it the nested call runs with the key
unset. For a run longer than the clamp the model should use `job_start` with the same argv
(`job_start` applies the same allowlist). Same pattern for `--allow-cmd "loom -p"`.

Note the layering: opening `claude -p` hands the model a second agent with its own tools and
permission model; the outer `--allow-cmd` list does not constrain it.

### lite CLIs

```sh
loom -p "start the training as a job, then tell main when it is done" \
  --allow-cmd "nexus-lite job" --allow-cmd "nexus-lite delegate" \
  --allow-cmd "nexus-lite bus send" --pass-env "NEXUS_*"
```

`--pass-env "NEXUS_*"` forwards the lite variables (for example `NEXUS_BUS_DIR`); names that look
like secrets (`*TOKEN*`, `*_API_KEY`, ...) are never matched by a prefix. Check the exact
subcommand shape with `nexus-lite job start -h`, `nexus-lite delegate -h` and `nexus-lite bus send -h`.

### pyexec

```sh
loom -p "compute the summary statistics with a python script" \
  --allow-cmd "nexus-lite pyexec"
```

The model calls `run_script {"path": ".loom/tmp/step.py", "content": "...", "interpreter": ["nexus-lite", "pyexec"]}`.
Loom writes the file, then runs `nexus-lite pyexec .loom/tmp/step.py` (persistent, restricted,
PHI-scanned kernel hosted by nexus-lite).

If the kernel needs the lite variables (for example `NEXUS_*`), add `--pass-env "NEXUS_*"`; the child
environment is scrubbed by default.

### Build wrappers

```sh
loom -p "make the tests pass" --open-wrapper make --allow-cmd "make test"
```

`make test` runs; `make deploy` is refused (no matching prefix); `npm test` stays refused because only
`make` was opened. An opened `make` or `npm` executes recipes or scripts that live in files the agent
can edit; see "Safety model" in the README.

## Launcher caveat

Policy checks argv0 and the prefix, not what a launcher then runs. After
`--allow-cmd "nexus-lite job"`, the call `nexus-lite job start x -- make test` is allowed and
runs `make test` unchecked, although `make` is closed when called directly. The same holds for
`nexus-lite delegate "<worker command>" ...` and for the `-- CMD` of any other launcher.
**Opening a launcher opens everything it can launch.** Open one only when the model is trusted with
that, or run loom inside an OS sandbox, which is the hard boundary.
