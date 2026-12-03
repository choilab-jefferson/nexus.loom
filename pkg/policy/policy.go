package policy

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	ExitOK         = 0
	ExitTaskFail   = 1
	ExitHarnessErr = 2
	ExitEscalate   = 3
	// ExitBudget: token/deadline/tool-call budget exhausted (distinct from task failure).
	ExitBudget = 4
	// ExitInterrupted: SIGINT/SIGTERM (128+SIGINT).
	ExitInterrupted = 130
)

// ViolationError represents an Invariant I4 or harness policy violation (Exit Code 2).
type ViolationError struct {
	Reason string
	// Kind classifies the violation. The zero value (KindFatal) ends the run
	// with ExitHarnessErr; other kinds are recoverable tool errors.
	Kind ViolationKind
}

// ViolationKind is the typed class of a ViolationError.
type ViolationKind int

const (
	// KindFatal: PHI refusal, deny patterns, a path escape in PHI mode, etc. Always exit 2 (I4).
	KindFatal ViolationKind = iota
	// KindAllowlist: command not on the allow_commands list. Recoverable.
	KindAllowlist
	// KindEvalFlag: shell/wrapper executable or inline-code/eval flag. Recoverable.
	KindEvalFlag
	// KindPathNotAllowed: in-workspace path outside ReadAllow/WriteAllow. Recoverable.
	KindPathNotAllowed
	// KindPathEscape: a file-tool path outside the workspace root, or a write through a symlink. Recoverable: the
	// model gets an error and the run continues; the attempt is traced (policy_violation_recovered) so the host can
	// record and audit it. The OS sandbox around loom stays the hard boundary. Fatal only in PHI mode.
	KindPathEscape
	// KindMalformed: a malformed command call (missing or empty argv, empty argv[0]). Recoverable: the model gets a
	// tool error stating the expected shape and the run continues.
	KindMalformed
)

// String returns the trace/contract name of the kind.
func (k ViolationKind) String() string {
	switch k {
	case KindAllowlist:
		return "allowlist"
	case KindEvalFlag:
		return "eval_flag"
	case KindPathNotAllowed:
		return "path_not_allowed"
	case KindPathEscape:
		return "path_escape"
	case KindMalformed:
		return "malformed"
	default:
		return "fatal"
	}
}

// Recoverable reports whether the violation is returned to the model as a tool error.
func (k ViolationKind) Recoverable() bool {
	return k == KindAllowlist || k == KindEvalFlag || k == KindPathNotAllowed || k == KindPathEscape || k == KindMalformed
}

// escapeKind: a path escape is recoverable except in PHI mode, where it ends the run (a PHI-flagged task keeps the
// strict boundary).
func escapeKind(cfg *PolicyConfig) ViolationKind {
	if cfg != nil && cfg.PHIMode {
		return KindFatal
	}
	return KindPathEscape
}

// ViolationKindOf returns the Kind of err if it is or wraps a *ViolationError.
func ViolationKindOf(err error) (ViolationKind, bool) {
	var v *ViolationError
	if errors.As(err, &v) {
		return v.Kind, true
	}
	return KindFatal, false
}

func (e *ViolationError) Error() string {
	return fmt.Sprintf("policy violation: %s", e.Reason)
}

func (e *ViolationError) ExitCode() int {
	return ExitHarnessErr
}

// IsViolation reports whether err is or wraps a *ViolationError.
func IsViolation(err error) bool {
	var v *ViolationError
	return errors.As(err, &v)
}

// PolicyConfig defines the capability and workspace scope for a Loom leaf run (Invariant I4).
type PolicyConfig struct {
	Workspace     string
	ReadAllow     []string
	WriteAllow    []string
	DenyGlobs     []string
	AllowCommands [][]string
	// OpenWrappers lists the user-opened wrappers (subset of OpenableWrappers, exact names).
	// An opened wrapper still has to match an AllowCommands prefix.
	OpenWrappers []string
	// ReadonlyCommands enables the run_readonly tool for these executables
	// ("git", "glab"); empty (default) leaves the tool disabled.
	ReadonlyCommands []string
	// ReadonlyGitCommonDirs lists absolute git common dirs outside the
	// workspace that run_readonly may use (the project's own repo, for a
	// workspace that is a linked worktree). Empty: common dir must be inside.
	ReadonlyGitCommonDirs []string
	// ReadonlyGlabGroups lists the groups allowed as the first segment of a
	// three-segment glab -R value.
	ReadonlyGlabGroups []string
	// FetchDomains enables the fetch_url tool for these canonical host:port entries (see
	// NormalizeFetchEntry); empty (default) leaves the tool disabled. Set by the user only.
	FetchDomains []string
	// PassEnv extends the run_command env allowlist: exact names or PREFIX* patterns.
	PassEnv []string
	// JobsRoot, when non-empty, stores job_* state in the nexus-lite job-record layout under this
	// directory instead of <workspace>/.loom/jobs. Set by the user (--jobs-root), never by the model;
	// empty falls back to $NEXUS_LITE_JOBS_ROOT. It is not workspace-confined.
	JobsRoot       string
	MaxReadLines   int
	MaxOutputBytes int
	PHIMode        bool
	// MaxCmdTimeoutSec is the upper clamp for run_command timeout_s (0 = 300).
	MaxCmdTimeoutSec int
	// Seen records what this run read and wrote (stale-write guard of write_file). nil = no guard.
	Seen *SeenFiles
}

// Bounds for constraints.max_tool_result_bytes (per-result cap fed back to the model).
const (
	// DefaultToolResultBytes caps each tool result fed back to the model. 4096 measured
	// -12.5% USD per solved task vs 16384 at equal pass rate (bench 67).
	DefaultToolResultBytes = 4096
	MinToolResultBytes     = 256
	MaxToolResultBytes     = 1 << 18
)

// ClampToolResultBytes returns n clamped to [MinToolResultBytes, MaxToolResultBytes].
func ClampToolResultBytes(n int) int {
	if n < MinToolResultBytes {
		return MinToolResultBytes
	}
	if n > MaxToolResultBytes {
		return MaxToolResultBytes
	}
	return n
}

// DefaultPolicyConfig returns a baseline policy rooted at workspace.
func DefaultPolicyConfig(workspace string) *PolicyConfig {
	return &PolicyConfig{
		Workspace:        workspace,
		ReadAllow:        []string{"**"},
		WriteAllow:       []string{"**"},
		DenyGlobs:        []string{".git", ".git/**", "**/.git/**", ".env", ".env*", "**/.env*"},
		AllowCommands:    nil,
		MaxReadLines:     400,
		MaxOutputBytes:   DefaultToolResultBytes,
		PHIMode:          false,
		MaxCmdTimeoutSec: 300,
		Seen:             NewSeenFiles(),
	}
}

// closedWrappers can never be opened: shells and eval/exec run arbitrary code outside the
// argv policy, and sudo/su change identity, so opening them would void every other rule.
var closedWrappers = map[string]bool{
	"sh":   true,
	"bash": true,
	"zsh":  true,
	"dash": true,
	"fish": true,
	"eval": true,
	"exec": true,
	"sudo": true,
	"su":   true,
}

// openableWrappers are build/launcher executables refused by default; only the user can open
// one, by exact name (--open-wrapper / constraints.open_wrappers), never via --allow-cmd or globs.
var openableWrappers = map[string]bool{
	"make": true,
	"npm":  true,
	"npx":  true,
	"uvx":  true,
}

// ClosedWrappers returns the always-closed wrapper names, sorted.
func ClosedWrappers() []string { return sortedKeys(closedWrappers) }

// OpenableWrappers returns the wrapper names a user may open, sorted.
func OpenableWrappers() []string { return sortedKeys(openableWrappers) }

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ValidateOpenWrappers rejects any name that is not an exact user-openable wrapper.
func ValidateOpenWrappers(names []string) error {
	for _, n := range names {
		switch {
		case closedWrappers[n]:
			return fmt.Errorf("open-wrapper %q: always closed (shells, eval, exec, sudo and su can never be opened); openable names: %s", n, strings.Join(OpenableWrappers(), ", "))
		case !openableWrappers[n]:
			return fmt.Errorf("open-wrapper %q: unknown wrapper (exact names only, no globs); openable names: %s", n, strings.Join(OpenableWrappers(), ", "))
		}
	}
	return nil
}

// IntersectOpenWrappers keeps the names present in both lists (task order); no layer widens another.
func IntersectOpenWrappers(a, b []string) []string {
	out := []string{}
	for _, n := range a {
		if containsName(b, n) && !containsName(out, n) {
			out = append(out, n)
		}
	}
	return out
}

func containsName(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// EffectiveOpenWrappers applies the global and agent layers (operator-set via
// LOOM_GLOBAL_OPEN_WRAPPERS / LOOM_AGENT_OPEN_WRAPPERS, comma-separated) to the task list,
// like EffectiveAllowCommands. An unset layer does not restrict.
func EffectiveOpenWrappers(task []string) []string {
	layer := func(env string) []string {
		v := strings.TrimSpace(os.Getenv(env))
		if v == "" {
			return task
		}
		out := []string{}
		for _, e := range strings.Split(v, ",") {
			if e = strings.TrimSpace(e); e != "" {
				out = append(out, e)
			}
		}
		return out
	}
	return IntersectOpenWrappers(IntersectOpenWrappers(layer("LOOM_GLOBAL_OPEN_WRAPPERS"), layer("LOOM_AGENT_OPEN_WRAPPERS")), task)
}

// IntersectAllowCommands computes effective_allowlist = global ∩ agent ∩ task.
// For any two prefix rules A and B, if A is a token-prefix of B, the narrower rule B
// is retained. No layer can widen permissions beyond any other layer.
func IntersectAllowCommands(global, agent, task [][]string) [][]string {
	ab := intersectTwo(global, agent)
	return intersectTwo(ab, task)
}

func intersectTwo(a, b [][]string) [][]string {
	if len(a) == 0 || len(b) == 0 {
		return [][]string{}
	}
	var out [][]string
	seen := make(map[string]bool)
	for _, pa := range a {
		if len(pa) == 0 {
			continue
		}
		for _, pb := range b {
			if len(pb) == 0 {
				continue
			}
			var narrower []string
			if isTokenPrefix(pa, pb) {
				narrower = cloneSlice(pb)
			} else if isTokenPrefix(pb, pa) {
				narrower = cloneSlice(pa)
			}
			if narrower != nil {
				key := strings.Join(narrower, "\x00")
				if !seen[key] {
					seen[key] = true
					out = append(out, narrower)
				}
			}
		}
	}
	return out
}

func isTokenPrefix(prefix, full []string) bool {
	if len(prefix) > len(full) {
		return false
	}
	for i := range prefix {
		if i == 0 {
			if !matchArgv0(prefix[0], full[0]) {
				return false
			}
			continue
		}
		if prefix[i] != full[i] {
			return false
		}
	}
	return true
}

func matchArgv0(allowed, candidate string) bool {
	if allowed == candidate {
		return true
	}
	// If allowed is a bare command name (no slash), match exact basename of candidate.
	if !strings.ContainsRune(allowed, '/') && !strings.ContainsRune(allowed, filepath.Separator) {
		return filepath.Base(candidate) == allowed
	}
	return false
}

func cloneSlice(s []string) []string {
	c := make([]string, len(s))
	copy(c, s)
	return c
}

// ResolveScopedPath resolves target inside workspace, evaluating symlinks on existing
// path components, and checks DenyGlobs and ReadAllow/WriteAllow.
func ResolveScopedPath(workspace, target string, write bool, cfg *PolicyConfig) (string, error) {
	if strings.TrimSpace(workspace) == "" {
		return "", &ViolationError{Reason: "workspace root is empty"}
	}
	if strings.TrimSpace(target) == "" {
		// Model-caused argument error: recoverable tool error, not a policy violation.
		return "", fmt.Errorf("target path is empty")
	}

	wsAbs, err := filepath.Abs(workspace)
	if err != nil {
		return "", &ViolationError{Reason: fmt.Sprintf("invalid workspace path: %v", err)}
	}
	wsReal, err := evalSymlinksWalk(wsAbs)
	if err != nil {
		return "", &ViolationError{Reason: fmt.Sprintf("cannot resolve workspace symlinks: %v", err)}
	}

	var candidate string
	if filepath.IsAbs(target) {
		candidate = filepath.Clean(target)
	} else {
		candidate = filepath.Join(wsReal, target)
	}

	if write {
		if fi, lerr := os.Lstat(candidate); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return "", &ViolationError{Reason: fmt.Sprintf("refusing to write through symlink %q", target), Kind: escapeKind(cfg)}
		}
	}

	resolved, err := evalSymlinksWalk(candidate)
	if err != nil {
		// Unresolvable model-supplied path (ENOTDIR, dangling symlink): recoverable.
		return "", fmt.Errorf("cannot resolve target path %q: %v", target, err)
	}

	rel, err := filepath.Rel(wsReal, resolved)
	if err != nil {
		return "", &ViolationError{Reason: fmt.Sprintf("cannot compute relative path: %v", err)}
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == ".." || strings.HasPrefix(relSlash, "../") || filepath.IsAbs(rel) {
		return "", &ViolationError{Reason: fmt.Sprintf("path %q escapes workspace root (file tools reach only the workspace; read outside data with a script)", target), Kind: escapeKind(cfg)}
	}

	var denyGlobs []string
	var allowGlobs []string
	if cfg != nil {
		denyGlobs = cfg.DenyGlobs
		if write {
			allowGlobs = cfg.WriteAllow
		} else {
			allowGlobs = cfg.ReadAllow
		}
	} else {
		denyGlobs = []string{".git", ".git/**", "**/.git/**", ".env", ".env*", "**/.env*"}
	}

	if relSlash != "." {
		for _, g := range denyGlobs {
			if matchGlob(g, relSlash) {
				return "", &ViolationError{Reason: fmt.Sprintf("path %q matches deny pattern %q", relSlash, g)}
			}
		}
		if len(allowGlobs) > 0 {
			matched := false
			for _, g := range allowGlobs {
				if matchGlob(g, relSlash) {
					matched = true
					break
				}
			}
			if !matched {
				mode := "read"
				if write {
					mode = "write"
				}
				return "", &ViolationError{Reason: fmt.Sprintf("path %q not permitted for %s by allowlist", relSlash, mode), Kind: KindPathNotAllowed}
			}
		}
	}

	return resolved, nil
}

// evalSymlinksWalk resolves symlinks for p even if the leaf or intermediate directories do not yet exist.
func evalSymlinksWalk(p string) (string, error) {
	clean := filepath.Clean(p)
	resolved, err := filepath.EvalSymlinks(clean)
	if err == nil {
		return filepath.Clean(resolved), nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	// A path that fails to resolve yet exists under Lstat is a dangling symlink;
	// joining its name onto the parent would hide where it really points.
	if fi, lerr := os.Lstat(clean); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("dangling symlink %q", clean)
	}
	parent := filepath.Dir(clean)
	if parent == clean {
		return clean, nil
	}
	resolvedParent, err := evalSymlinksWalk(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(clean)), nil
}

// matchGlob matches a slash-normalized relative path against a glob pattern supporting "**".
func matchGlob(pattern, relSlash string) bool {
	pattern = strings.TrimSpace(filepath.ToSlash(pattern))
	relSlash = strings.TrimPrefix(filepath.ToSlash(relSlash), "./")
	if pattern == "" {
		return false
	}
	if pattern == "**" || pattern == "**/*" {
		return true
	}

	// Check component-level deny rules such as ".git/**" or "**/.git/**" or ".env*"
	parts := strings.Split(relSlash, "/")
	if pattern == ".git/**" || pattern == "**/.git/**" || pattern == ".git" {
		for _, part := range parts {
			if part == ".git" {
				return true
			}
		}
	}
	if pattern == ".env*" || pattern == "**/.env*" {
		for _, part := range parts {
			if part == ".env" || strings.HasPrefix(part, ".env.") || strings.HasPrefix(part, ".env_") || strings.HasPrefix(part, ".env-") {
				return true
			}
			if ok, _ := path.Match(".env*", part); ok {
				return true
			}
		}
	}

	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "/**")
		prefix = strings.TrimPrefix(prefix, "**/")
		if relSlash == prefix || strings.HasPrefix(relSlash, prefix+"/") {
			return true
		}
	}

	if strings.HasPrefix(pattern, "**/") {
		sub := strings.TrimPrefix(pattern, "**/")
		if ok, _ := path.Match(sub, relSlash); ok {
			return true
		}
		if ok, _ := path.Match(sub, path.Base(relSlash)); ok {
			return true
		}
		for i := range parts {
			tail := strings.Join(parts[i:], "/")
			if ok, _ := path.Match(sub, tail); ok {
				return true
			}
		}
	}

	if ok, _ := path.Match(pattern, relSlash); ok {
		return true
	}
	return false
}

// ValidateCommandArgv validates an argv vector against Loom v5.1 §9 rules.
// evalHint tells the model what to do instead of inline code or a shell: models otherwise try another shell trick.
const evalHint = "write the code to a file in the workspace (e.g. scripts/step.py) with write_file and run that file " +
	"(e.g. python3 scripts/step.py); inline code, shells and command substitution are never run; " +
	"one script can loop over many steps, so one turn per step is not needed"

// argvShapeHint tells the model the expected command shape after a malformed call.
const argvShapeHint = `run_command needs argv: ["python3", "scripts/x.py"]`

func ValidateCommandArgv(argv []string, cfg *PolicyConfig) error {
	if len(argv) == 0 {
		return &ViolationError{Reason: "empty command argv; " + argvShapeHint, Kind: KindMalformed}
	}
	bin := strings.TrimSpace(argv[0])
	if bin == "" {
		return &ViolationError{Reason: "empty executable in argv[0]; " + argvShapeHint, Kind: KindMalformed}
	}
	base := filepath.Base(bin)
	if closedWrappers[base] {
		return &ViolationError{Reason: fmt.Sprintf("forbidden shell or wrapper executable %q; %s", base, evalHint), Kind: KindEvalFlag}
	}
	if openableWrappers[base] && (cfg == nil || !containsName(cfg.OpenWrappers, base)) {
		return &ViolationError{Reason: fmt.Sprintf("wrapper executable %q is closed by default; the user can open it with --open-wrapper %s (plus an --allow-cmd prefix); %s", base, base, evalHint), Kind: KindEvalFlag}
	}
	interp := interpreterBase(base)
	for _, arg := range argv[1:] {
		if interp && interpreterEvalFlags[arg] {
			return &ViolationError{Reason: fmt.Sprintf("forbidden interpreter inline-code flag %q for %q; %s", arg, base, evalHint), Kind: KindEvalFlag}
		}
		if arg == "-c" || arg == "--eval" || strings.Contains(arg, "$(") || strings.Contains(arg, "`") {
			return &ViolationError{Reason: fmt.Sprintf("forbidden shell evaluation argument %q; %s", arg, evalHint), Kind: KindEvalFlag}
		}
	}
	if cfg == nil || len(cfg.AllowCommands) == 0 {
		return &ViolationError{Reason: fmt.Sprintf("command %v rejected: allow_commands is empty (grant commands with -allow-cmd \"<prefix>\", e.g. -allow-cmd \"go test\", or task.json constraints.allow_commands)", argv), Kind: KindAllowlist}
	}
	resolved, rerr := ResolveArgv0(bin, cfg.Workspace)
	if rerr != nil {
		return &ViolationError{Reason: fmt.Sprintf("cannot resolve executable %q: %v", bin, rerr), Kind: KindAllowlist}
	}
	for _, allowed := range cfg.AllowCommands {
		if len(allowed) == 0 || !isTokenPrefixArgs(allowed, argv) {
			continue
		}
		if argv0Allowed(allowed[0], bin, resolved, cfg.Workspace) {
			return nil
		}
	}
	return &ViolationError{Reason: fmt.Sprintf("command %v does not match any allow_commands entry (allowed prefixes: %s)", argv, formatAllowed(cfg.AllowCommands)), Kind: KindAllowlist}
}

func formatAllowed(list [][]string) string {
	parts := make([]string, 0, len(list))
	for _, a := range list {
		parts = append(parts, strconv.Quote(strings.Join(a, " ")))
	}
	return strings.Join(parts, ", ")
}

var (
	tokenFileMu sync.RWMutex
	tokenFile   map[string]string
)

// LoadTokenFile reads key=value pairs (optional "export " prefix, "#" comments,
// matching quotes stripped) from path and makes them the key fallback behind
// the process environment. It is the only file loom reads keys from, and only
// when the user passes --token-file; an unreadable file is an error.
func LoadTokenFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("token file: %w", err)
	}
	out := make(map[string]string)
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 {
			if (v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'') {
				v = v[1 : len(v)-1]
			}
		}
		if k != "" && v != "" {
			out[k] = v
		}
	}
	tokenFileMu.Lock()
	tokenFile = out
	tokenFileMu.Unlock()
	return nil
}

// ResetTokenFile drops any loaded token file (tests).
func ResetTokenFile() {
	tokenFileMu.Lock()
	tokenFile = nil
	tokenFileMu.Unlock()
}

// ResolveAPIKey returns the first non-empty candidate: the process environment
// first, then the file given with --token-file (LoadTokenFile). Without that
// flag nothing is read from disk.
func ResolveAPIKey(envAndStoreKeys ...string) string {
	for _, k := range envAndStoreKeys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	tokenFileMu.RLock()
	defer tokenFileMu.RUnlock()
	for _, k := range envAndStoreKeys {
		if v := strings.TrimSpace(tokenFile[k]); v != "" {
			return v
		}
	}
	return ""
}

var interpreterEvalFlags = map[string]bool{
	"-e": true, "-E": true, "-p": true, "-r": true, "--eval": true, "--print": true, "--command": true,
}

func interpreterBase(base string) bool {
	switch {
	case strings.HasPrefix(base, "python"), strings.HasPrefix(base, "perl"), strings.HasPrefix(base, "ruby"),
		strings.HasPrefix(base, "php"), strings.HasPrefix(base, "lua"):
		return true
	}
	return base == "node" || base == "nodejs" || base == "deno" || base == "bun"
}

// ResolveArgv0 resolves the executable to an absolute path. Bare names are
// searched on PATH via exec.LookPath; names containing a slash are resolved
// relative to workspace.
func ResolveArgv0(argv0, workspace string) (string, error) {
	if strings.ContainsRune(argv0, '/') {
		p := argv0
		if !filepath.IsAbs(p) {
			p = filepath.Join(workspace, p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return "", err
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		return abs, nil
	}
	p, err := exec.LookPath(argv0)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	return abs, nil
}

func insideDir(path, dir string) bool {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// argv0Allowed: a bare allowlist name matches only a bare argv0 found on PATH
// outside the workspace; a path entry must resolve to the same file.
func argv0Allowed(allowed, bin, resolved, workspace string) bool {
	if !strings.ContainsRune(allowed, '/') {
		if bin != allowed {
			return false
		}
		return !insideDir(resolved, workspace)
	}
	want, err := ResolveArgv0(allowed, workspace)
	return err == nil && want == resolved
}

func isTokenPrefixArgs(prefix, full []string) bool {
	if len(prefix) > len(full) {
		return false
	}
	for i := 1; i < len(prefix); i++ {
		if prefix[i] != full[i] {
			return false
		}
	}
	return true
}

// EffectiveAllowCommands applies the global and agent layers (operator-set via
// LOOM_GLOBAL_ALLOW_COMMANDS / LOOM_AGENT_ALLOW_COMMANDS; entries separated by
// ';', tokens by spaces) to the task list. An unset layer does not restrict.
func EffectiveAllowCommands(task [][]string) [][]string {
	layer := func(env string) [][]string {
		v := strings.TrimSpace(os.Getenv(env))
		if v == "" {
			return task
		}
		out := [][]string{}
		for _, e := range strings.Split(v, ";") {
			if f := strings.Fields(e); len(f) > 0 {
				out = append(out, f)
			}
		}
		return out
	}
	return IntersectAllowCommands(layer("LOOM_GLOBAL_ALLOW_COMMANDS"), layer("LOOM_AGENT_ALLOW_COMMANDS"), task)
}
