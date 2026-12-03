package tools

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
)

// nexus-lite job-record layout (nexus-lite docs/specs/job-record.md, spec_version 1).
// Active when PolicyConfig.JobsRoot (--jobs-root) or $NEXUS_LITE_JOBS_ROOT is set: each
// job lives in <root>/<job_id>/ with meta.json, log, pid, pgid, pidstart, boot_id,
// started, launched, ended and rc, written in the order of spec section 6.1.
// Without either, the legacy .loom/jobs/<id>.{json,log} layout is used unchanged.

const (
	liteSpecVersion  = 1
	liteExecFailRC   = 127
	liteDetachedFile = "loom_detached" // private marker (readers ignore unknown files)
)

// liteIDRe is the job-name rule of the spec (section 2). Loom's own job ids
// (job-<12 hex>) always satisfy it; it is re-checked before any path is built.
var liteIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// liteRoot returns the absolute lite jobs root, or "" for the legacy layout.
// The root is user-set (flag or env), so it is deliberately not workspace-confined.
func liteRoot(cfg *policy.PolicyConfig) string {
	r := strings.TrimSpace(cfg.JobsRoot)
	if r == "" {
		r = strings.TrimSpace(os.Getenv("NEXUS_LITE_JOBS_ROOT"))
	}
	if r == "" {
		return ""
	}
	if abs, err := filepath.Abs(r); err == nil {
		r = abs
	}
	return r
}

// liteRunDir builds <root>/<id>, refusing any id that could leave the root.
func liteRunDir(root, id string) (string, error) {
	if !liteIDRe.MatchString(id) {
		return "", fmt.Errorf("invalid job_id %q", id)
	}
	return filepath.Join(root, id), nil
}

// JobRunDir is the run directory reported to supervisors: the absolute lite job
// dir in lite mode, else the workspace-relative legacy record path.
func JobRunDir(cfg *policy.PolicyConfig, id string) string {
	if root := liteRoot(cfg); root != "" {
		if d, err := liteRunDir(root, id); err == nil {
			return d
		}
	}
	return JobRecordPath(id)
}

func liteWriteAtomic(dir, name string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".tmp-"+name+"-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

func liteEpoch(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixNano())/1e9, 'f', 6, 64)
}

type liteMeta struct {
	SpecVersion int      `json:"spec_version"`
	Name        string   `json:"name"`
	Cmd         []string `json:"cmd"`
	Cwd         string   `json:"cwd"`
	Sentinel    *string  `json:"sentinel"`
	Assert      *string  `json:"assert"`
	MinSize     *int64   `json:"min_size"`
	EnvKeys     []string `json:"env_keys"`
	Created     float64  `json:"created"`
	RunID       string   `json:"run_id"`
}

// liteEnvKeys lists, sorted, the names of the caller-passed extra env (--pass-env)
// that are actually present in the child's environment. Never values.
func liteEnvKeys(env []string, pass []string) []string {
	keys := []string{}
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		for _, p := range pass {
			if p == name || (strings.HasSuffix(p, "*") && strings.HasPrefix(name, strings.TrimSuffix(p, "*"))) {
				keys = append(keys, name)
				break
			}
		}
	}
	sort.Strings(keys)
	return keys
}

// liteJobStart launches argv as a session leader and records it per spec 6.1.
func liteJobStart(root string, argv []string, resolved, wsReal string, detached bool, cfg *policy.PolicyConfig) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	id, err := newJobID()
	if err != nil {
		return "", err
	}
	runDir, err := liteRunDir(root, id)
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(runDir, 0o700); err != nil {
		return "", err
	}
	rid := make([]byte, 16)
	if _, err := rand.Read(rid); err != nil {
		return "", err
	}
	env := scrubSubprocessEnv(os.Environ(), cfg.PassEnv...)
	created := time.Now()
	meta := liteMeta{SpecVersion: liteSpecVersion, Name: id, Cmd: argv, Cwd: wsReal, EnvKeys: liteEnvKeys(env, cfg.PassEnv),
		Created: float64(created.UnixNano()) / 1e9, RunID: hex.EncodeToString(rid)}
	raw, err := json.Marshal(meta)
	if err != nil {
		return "", err
	}
	// 1. meta.json, 2. log
	if err := liteWriteAtomic(runDir, "meta.json", raw); err != nil {
		return "", err
	}
	logf, err := os.OpenFile(filepath.Join(runDir, "log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return "", err
	}
	defer logf.Close() // the child holds its own duplicate
	if detached {
		if err := liteWriteAtomic(runDir, liteDetachedFile, []byte("1\n")); err != nil {
			return "", err
		}
	}

	cmd := exec.Command(resolved, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Dir = wsReal
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // session leader: pgid == pid
	cmd.Stdout = logf
	cmd.Stderr = logf

	jobMu.Lock()
	defer jobMu.Unlock()
	if err := cmd.Start(); err != nil {
		// exec failed: rc instead of launched
		_ = liteWriteAtomic(runDir, "ended", []byte(liteEpoch(time.Now())+"\n"))
		_ = liteWriteAtomic(runDir, "rc", []byte(strconv.Itoa(liteExecFailRC)+"\n"))
		return "", fmt.Errorf("start %q: %w", argv[0], err)
	}
	pid := cmd.Process.Pid
	fail := func(err error) (string, error) {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
		_ = liteWriteAtomic(runDir, "ended", []byte(liteEpoch(time.Now())+"\n"))
		_ = liteWriteAtomic(runDir, "rc", []byte("-9\n"))
		return "", err
	}
	// 3. pgid, pidstart, boot_id, started; 4. pid; 5. launched
	pgid := pid
	if g, err := syscall.Getpgid(pid); err == nil {
		pgid = g
	}
	start, serr := procStart(pid)
	boot, berr := bootID()
	if serr != nil || berr != nil {
		return fail(fmt.Errorf("cannot record process identity: %v %v", serr, berr))
	}
	started := time.Now()
	for _, f := range []struct{ name, val string }{
		{"pgid", strconv.Itoa(pgid)}, {"pidstart", start}, {"boot_id", boot}, {"started", liteEpoch(started)},
		{"pid", strconv.Itoa(pid)}, {"launched", liteEpoch(time.Now())},
	} {
		if err := liteWriteAtomic(runDir, f.name, []byte(f.val+"\n")); err != nil {
			return fail(err)
		}
	}
	lj := &liveJob{cmd: cmd, detached: detached, dir: runDir, lite: true, done: make(chan struct{})}
	jobLive[id] = lj
	jobSeen = append(jobSeen, id)
	go liteReap(runDir, lj)
	m := &jobMeta{JobID: id, Argv: argv, PID: pid, Status: jobStatusRun, Detached: detached,
		Started: started.UTC().Format(time.RFC3339), RunDir: runDir}
	return jobJSON(m), nil
}

// liteReap waits for the child, then writes ended and, last, rc (negative for
// death by signal).
func liteReap(runDir string, lj *liveJob) {
	_ = lj.cmd.Wait()
	rc := lj.cmd.ProcessState.ExitCode()
	if ws, ok := lj.cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		rc = -int(ws.Signal())
	}
	jobMu.Lock()
	defer jobMu.Unlock()
	_ = liteWriteAtomic(runDir, "ended", []byte(liteEpoch(time.Now())+"\n"))
	_ = liteWriteAtomic(runDir, "rc", []byte(strconv.Itoa(rc)+"\n"))
	close(lj.done)
}

func liteRead(runDir, name string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(runDir, name))
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(raw)), true
}

func liteReadInt(runDir, name string) (int, bool) {
	s, ok := liteRead(runDir, name)
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

func liteReadTime(runDir, name string) (time.Time, bool) {
	s, ok := liteRead(runDir, name)
	if !ok {
		return time.Time{}, false
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return time.Unix(0, int64(f*1e9)), true
	}
	if t, err := time.Parse("2006-01-02T15:04:05Z", s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// Spec section 5 states.
const (
	liteRunning   = "RUNNING"
	liteOK        = "OK"
	liteFail      = "FAIL"
	liteGone      = "GONE"
	liteSkip      = "SKIP"
	liteUnknown   = "UNKNOWN"
	liteAmbiguous = "AMBIGUOUS"
)

func liteBootMatch(rec, cur string) bool {
	if rec == cur {
		return true
	}
	a, e1 := strconv.ParseInt(rec, 10, 64)
	b, e2 := strconv.ParseInt(cur, 10, 64)
	return e1 == nil && e2 == nil && a-b <= 120 && b-a <= 120
}

func liteStateOnce(runDir string) (string, *int) {
	if _, ok := liteRead(runDir, "skipped"); ok {
		return liteSkip, nil
	}
	if rc, ok := liteReadInt(runDir, "rc"); ok {
		if a, _ := liteRead(runDir, "assert"); strings.HasPrefix(a, "FAIL") {
			return liteFail, &rc
		}
		if rc == 0 {
			return liteOK, &rc
		}
		return liteFail, &rc
	}
	pid, ok := liteReadInt(runDir, "pid")
	if !ok || pid <= 0 {
		return liteUnknown, nil
	}
	if !pidAlive(pid) || procZombie(pid) {
		return liteGone, nil
	}
	curStart, err1 := procStart(pid)
	curBoot, err2 := bootID()
	if err1 != nil || err2 != nil {
		return liteAmbiguous, nil
	}
	recStart, _ := liteRead(runDir, "pidstart")
	recBoot, _ := liteRead(runDir, "boot_id")
	if recStart != curStart || !liteBootMatch(recBoot, curBoot) {
		return liteGone, nil
	}
	return liteRunning, nil
}

// liteState derives the state by spec section 5, including the re-read rule.
func liteState(runDir string) (string, *int) {
	st, rc := liteStateOnce(runDir)
	if st == liteGone || st == liteAmbiguous {
		if _, ok := liteReadInt(runDir, "rc"); ok {
			return liteStateOnce(runDir)
		}
	}
	return st, rc
}

// liteLoadLocked builds loom's job view from the record. Caller holds jobMu.
// The state result is the spec state (a job this process still supervises is RUNNING
// until its reaper has written rc).
func liteLoadLocked(root, id string) (*jobMeta, string, error) {
	runDir, err := liteRunDir(root, id)
	if err != nil {
		return nil, "", err
	}
	if fi, err := os.Stat(runDir); err != nil || !fi.IsDir() {
		return nil, "", fmt.Errorf("unknown job_id %q", id)
	}
	m := &jobMeta{JobID: id, RunDir: runDir}
	if raw, err := os.ReadFile(filepath.Join(runDir, "meta.json")); err == nil {
		var lm struct {
			Cmd json.RawMessage `json:"cmd"`
		}
		if json.Unmarshal(raw, &lm) == nil {
			if json.Unmarshal(lm.Cmd, &m.Argv) != nil {
				var s string
				if json.Unmarshal(lm.Cmd, &s) == nil {
					m.Argv = []string{s}
				}
			}
		}
	}
	m.PID, _ = liteReadInt(runDir, "pid")
	_, m.Detached = liteRead(runDir, liteDetachedFile)
	if t, ok := liteReadTime(runDir, "started"); ok {
		m.Started = t.UTC().Format(time.RFC3339)
	}
	if t, ok := liteReadTime(runDir, "ended"); ok {
		m.Ended = t.UTC().Format(time.RFC3339)
	}

	state, rc := liteState(runDir)
	if lj, ok := jobLive[id]; ok && lj.lite {
		select {
		case <-lj.done:
		default:
			state, rc = liteRunning, nil
		}
	}
	switch state {
	case liteRunning, liteUnknown, liteAmbiguous: // non-terminal, never read as success
		m.Status = jobStatusRun
		m.Ended = ""
	case liteOK, liteFail:
		m.Status, m.ExitCode = jobStatusExited, rc
		if rc != nil && *rc < 0 {
			m.Status = jobStatusKilled
		}
	default: // GONE, SKIP: terminal, exit code unknown
		m.Status = jobStatusExited
		if m.Ended == "" {
			if fi, err := os.Stat(filepath.Join(runDir, "log")); err == nil {
				m.Ended = fi.ModTime().UTC().Format(time.RFC3339)
			}
		}
	}
	return m, state, nil
}

func liteLoad(root, id string) (*jobMeta, error) {
	jobMu.Lock()
	defer jobMu.Unlock()
	m, _, err := liteLoadLocked(root, id)
	return m, err
}

func liteJobKill(root, id string) (string, error) {
	jobMu.Lock()
	m, state, err := liteLoadLocked(root, id)
	if err != nil {
		jobMu.Unlock()
		return "", err
	}
	lj := jobLive[id]
	if state == liteRunning && m.PID > 0 {
		runDir, _ := liteRunDir(root, id)
		pgid, ok := liteReadInt(runDir, "pgid")
		if ok && pgid == m.PID {
			_ = syscall.Kill(-pgid, syscall.SIGKILL) // whole session/group
		} else {
			_ = syscall.Kill(m.PID, syscall.SIGKILL)
		}
		if lj == nil || !lj.lite {
			// Foreign job: nobody here writes its rc; report what we did.
			m.Status = jobStatusKilled
			m.Ended = time.Now().UTC().Format(time.RFC3339)
		}
	}
	jobMu.Unlock()
	if lj != nil && lj.lite {
		select {
		case <-lj.done:
		case <-time.After(jobKillGrace):
		}
		return jobJSON(mustLiteLoad(root, id, m)), nil
	}
	return jobJSON(m), nil
}

func mustLiteLoad(root, id string, fallback *jobMeta) *jobMeta {
	if m, err := liteLoad(root, id); err == nil {
		return m
	}
	return fallback
}

func liteListJobs(root string) ([]JobInfo, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []JobInfo
	for _, e := range entries {
		if !e.IsDir() || !jobIDRe.MatchString(e.Name()) { // only loom's own jobs, not other tools' runs in a shared root
			continue
		}
		m, err := liteLoad(root, e.Name())
		if err != nil {
			continue
		}
		out = append(out, JobInfo{JobID: m.JobID, Status: m.Status, ExitCode: m.ExitCode, Started: m.Started, Ended: m.Ended})
	}
	return out, nil
}
