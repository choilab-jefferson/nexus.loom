package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func readTrim(t *testing.T, dir, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return strings.TrimSpace(string(raw))
}

func TestLiteJobLayout(t *testing.T) {
	root := filepath.Join(t.TempDir(), "jobs")
	t.Setenv("NEXUS_LITE_JOBS_ROOT", root)
	cfg := jobCfg(t, []string{"echo"})
	m := startJob(t, cfg, []string{"echo", "hello lite"}, false)
	if !liteIDRe.MatchString(m.JobID) {
		t.Fatalf("job id %q violates the spec name rule", m.JobID)
	}
	dir := filepath.Join(root, m.JobID)
	if m.RunDir != dir {
		t.Errorf("run_dir = %q, want %q", m.RunDir, dir)
	}
	w := runJob(t, "job_wait", map[string]any{"job_id": m.JobID, "timeout_s": 10}, cfg)
	if !strings.Contains(w.Output, `"status":"exited"`) || !strings.Contains(w.Output, `"exit_code":0`) || !strings.Contains(w.Output, "hello lite") {
		t.Errorf("wait output: %q", w.Output)
	}

	for _, f := range []string{"meta.json", "log", "pgid", "pidstart", "boot_id", "started", "pid", "launched", "ended", "rc"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("missing %s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.Workspace, ".loom", "jobs")); err == nil {
		t.Error("legacy .loom/jobs must not be created in lite mode")
	}

	var meta map[string]any
	if err := json.Unmarshal([]byte(readTrim(t, dir, "meta.json")), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["spec_version"] != float64(1) || meta["name"] != m.JobID {
		t.Errorf("meta spec_version/name: %v", meta)
	}
	if cmd, _ := meta["cmd"].([]any); len(cmd) != 2 || cmd[0] != "echo" || cmd[1] != "hello lite" {
		t.Errorf("meta cmd must be the argv array: %v", meta["cmd"])
	}
	wsReal, _ := filepath.EvalSymlinks(cfg.Workspace)
	if cwd, _ := meta["cwd"].(string); !filepath.IsAbs(cwd) || cwd != wsReal {
		t.Errorf("meta cwd %q, want %q", cwd, wsReal)
	}
	for _, k := range []string{"sentinel", "assert", "min_size"} {
		if v, ok := meta[k]; !ok || v != nil {
			t.Errorf("meta %s must be present and null, got %v (present=%v)", k, v, ok)
		}
	}
	if ek, ok := meta["env_keys"].([]any); !ok || len(ek) != 0 {
		t.Errorf("env_keys: %v", meta["env_keys"])
	}
	if _, ok := meta["notify"]; ok {
		t.Error("meta must not carry notify")
	}
	if c, _ := meta["created"].(float64); c < 1e9 {
		t.Errorf("created: %v", meta["created"])
	}
	if rid, _ := meta["run_id"].(string); len(rid) != 32 || strings.Trim(rid, "0123456789abcdef") != "" {
		t.Errorf("run_id: %q", rid)
	}

	if rc := readTrim(t, dir, "rc"); rc != "0" {
		t.Errorf("rc = %q", rc)
	}
	if got := readTrim(t, dir, "log"); got != "hello lite" {
		t.Errorf("log = %q", got)
	}
	pid, _ := strconv.Atoi(readTrim(t, dir, "pid"))
	if pid != m.PID || readTrim(t, dir, "pgid") != strconv.Itoa(pid) {
		t.Errorf("pid %d / pgid %q / reported %d", pid, readTrim(t, dir, "pgid"), m.PID)
	}
	// Write order: rc is the commit point, written after ended.
	rcSt, _ := os.Stat(filepath.Join(dir, "rc"))
	endSt, _ := os.Stat(filepath.Join(dir, "ended"))
	if rcSt.ModTime().Before(endSt.ModTime()) {
		t.Errorf("rc (%v) written before ended (%v)", rcSt.ModTime(), endSt.ModTime())
	}
	if st, _ := liteState(dir); st != liteOK {
		t.Errorf("spec state = %s, want OK", st)
	}
	st := runJob(t, "job_status", map[string]any{"job_id": m.JobID}, cfg)
	if !strings.Contains(st.Output, `"status":"exited"`) || !strings.Contains(st.Output, `"run_dir"`) {
		t.Errorf("status: %q", st.Output)
	}
	lg := runJob(t, "job_log", map[string]any{"job_id": m.JobID, "tail_n": 1}, cfg)
	if lg.Output != "hello lite" {
		t.Errorf("job_log: %q", lg.Output)
	}
	infos, err := ListJobs(cfg)
	if err != nil || len(infos) != 1 || infos[0].JobID != m.JobID || infos[0].ExitCode == nil || *infos[0].ExitCode != 0 {
		t.Errorf("ListJobs: %+v %v", infos, err)
	}
	if got := JobRunDir(cfg, m.JobID); got != dir {
		t.Errorf("JobRunDir = %q", got)
	}
}

func TestLiteJobFailureRC(t *testing.T) {
	t.Setenv("NEXUS_LITE_JOBS_ROOT", filepath.Join(t.TempDir(), "jobs"))
	cfg := jobCfg(t, []string{"ls"})
	m := startJob(t, cfg, []string{"ls", "/nonexistent-loom-lite-path"}, false)
	w := runJob(t, "job_wait", map[string]any{"job_id": m.JobID, "timeout_s": 10}, cfg)
	if !strings.Contains(w.Output, `"status":"exited"`) || strings.Contains(w.Output, `"exit_code":0`) {
		t.Errorf("wait: %q", w.Output)
	}
	if rc := readTrim(t, m.RunDir, "rc"); rc == "0" {
		t.Errorf("rc = %q for a failing command", rc)
	}
	if st, rc := liteState(m.RunDir); st != liteFail || rc == nil || *rc == 0 {
		t.Errorf("state %s rc %v", st, rc)
	}
}

func TestLiteJobKillSessionLeader(t *testing.T) {
	t.Setenv("NEXUS_LITE_JOBS_ROOT", filepath.Join(t.TempDir(), "jobs"))
	cfg := jobCfg(t, []string{"sleep"})
	m := startJob(t, cfg, []string{"sleep", "60"}, false)
	t.Cleanup(func() { _ = syscall.Kill(-m.PID, syscall.SIGKILL) })

	if pg, _ := syscall.Getpgid(m.PID); pg != m.PID {
		t.Errorf("pgid %d != pid %d", pg, m.PID)
	}
	if _, err := os.Stat(filepath.Join(m.RunDir, "rc")); err == nil {
		t.Error("rc must not exist while running")
	}
	if st, _ := liteState(m.RunDir); st != liteRunning {
		t.Errorf("spec state = %s, want RUNNING", st)
	}
	w := runJob(t, "job_wait", map[string]any{"job_id": m.JobID, "timeout_s": 1}, cfg)
	if !strings.Contains(w.Output, `"status":"running"`) || !strings.Contains(w.Output, `"timed_out":true`) {
		t.Errorf("wait should time out: %q", w.Output)
	}
	k := runJob(t, "job_kill", map[string]any{"job_id": m.JobID}, cfg)
	if !strings.Contains(k.Output, `"status":"killed"`) || !strings.Contains(k.Output, `"exit_code":-9`) {
		t.Errorf("kill: %q", k.Output)
	}
	if rc := readTrim(t, m.RunDir, "rc"); rc != "-9" {
		t.Errorf("rc = %q, want -9", rc)
	}
	if pidAlive(m.PID) {
		t.Error("process alive after job_kill")
	}
}

func TestLiteJobForeignStatusAndKill(t *testing.T) {
	t.Setenv("NEXUS_LITE_JOBS_ROOT", filepath.Join(t.TempDir(), "jobs"))
	cfg := jobCfg(t, []string{"sleep"})
	m := startJob(t, cfg, []string{"sleep", "60"}, true)
	jobMu.Lock()
	lj := jobLive[m.JobID]
	jobMu.Unlock()
	t.Cleanup(func() { // let the reaper finish writing before the temp dir is removed
		_ = syscall.Kill(-m.PID, syscall.SIGKILL)
		<-lj.done
	})

	// Simulate another loom invocation: status comes from the files alone (spec section 5).
	jobMu.Lock()
	delete(jobLive, m.JobID)
	jobMu.Unlock()
	st := runJob(t, "job_status", map[string]any{"job_id": m.JobID}, cfg)
	if !strings.Contains(st.Output, `"status":"running"`) || !strings.Contains(st.Output, `"detached":true`) {
		t.Errorf("foreign status: %q", st.Output)
	}
	// A recorded start time that does not match means pid reuse: GONE, never signalled.
	if err := os.WriteFile(filepath.Join(m.RunDir, "pidstart"), []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, _ := liteState(m.RunDir); s != liteGone {
		t.Errorf("pidstart mismatch must read GONE, got %s", s)
	}
	runJob(t, "job_kill", map[string]any{"job_id": m.JobID}, cfg)
	if !pidAlive(m.PID) {
		t.Error("a GONE (identity mismatch) record must not be signalled")
	}
}

func TestLiteJobForeignKillVerified(t *testing.T) {
	t.Setenv("NEXUS_LITE_JOBS_ROOT", filepath.Join(t.TempDir(), "jobs"))
	cfg := jobCfg(t, []string{"sleep"})
	m := startJob(t, cfg, []string{"sleep", "60"}, true)
	t.Cleanup(func() { _ = syscall.Kill(-m.PID, syscall.SIGKILL) })
	jobMu.Lock()
	lj := jobLive[m.JobID]
	delete(jobLive, m.JobID)
	jobMu.Unlock()
	k := runJob(t, "job_kill", map[string]any{"job_id": m.JobID}, cfg)
	if !strings.Contains(k.Output, `"status":"killed"`) {
		t.Errorf("kill: %q", k.Output)
	}
	select {
	case <-lj.done: // the original reaper still reaps it
	case <-time.After(3 * time.Second):
		t.Error("process not killed")
	}
}

func TestLiteJobsRootFlagBeatsEnvAndIDsStayInside(t *testing.T) {
	envRoot := filepath.Join(t.TempDir(), "env")
	flagRoot := filepath.Join(t.TempDir(), "flag")
	t.Setenv("NEXUS_LITE_JOBS_ROOT", envRoot)
	cfg := jobCfg(t, []string{"echo"})
	cfg.JobsRoot = flagRoot
	m := startJob(t, cfg, []string{"echo", "x"}, false)
	// Wait for the reaper to write rc before TempDir cleanup removes the run dir.
	runJob(t, "job_wait", map[string]any{"job_id": m.JobID, "timeout_s": 10}, cfg)
	if !strings.HasPrefix(m.RunDir, flagRoot+string(filepath.Separator)) {
		t.Errorf("run_dir %q not under the flag root", m.RunDir)
	}
	if _, err := os.Stat(envRoot); err == nil {
		t.Error("env root must stay untouched when the flag is set")
	}
	for _, id := range []string{"../x", "a/b", "..", ".hidden", "job-../../etc"} {
		if res := runJob(t, "job_status", map[string]any{"job_id": id}, cfg); !res.IsError {
			t.Errorf("job_id %q must be rejected", id)
		}
		if _, err := liteRunDir(flagRoot, id); err == nil {
			t.Errorf("liteRunDir accepted %q", id)
		}
	}
}

func TestLiteListJobsIgnoresForeignRuns(t *testing.T) {
	root := filepath.Join(t.TempDir(), "jobs")
	t.Setenv("NEXUS_LITE_JOBS_ROOT", root)
	cfg := jobCfg(t, []string{"echo"})
	if infos, err := ListJobs(cfg); err != nil || len(infos) != 0 {
		t.Fatalf("missing root: %v %v", infos, err)
	}
	if err := os.MkdirAll(filepath.Join(root, "train-run"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := startJob(t, cfg, []string{"echo", "x"}, false)
	runJob(t, "job_wait", map[string]any{"job_id": m.JobID, "timeout_s": 10}, cfg)
	infos, _ := ListJobs(cfg)
	if len(infos) != 1 || infos[0].JobID != m.JobID {
		t.Errorf("ListJobs must list only loom job ids: %+v", infos)
	}
}

func TestLegacyLayoutWithoutEnv(t *testing.T) {
	t.Setenv("NEXUS_LITE_JOBS_ROOT", "")
	cfg := jobCfg(t, []string{"echo"})
	m := startJob(t, cfg, []string{"echo", "old"}, false)
	runJob(t, "job_wait", map[string]any{"job_id": m.JobID, "timeout_s": 10}, cfg)
	base := filepath.Join(cfg.Workspace, ".loom", "jobs")
	for _, f := range []string{m.JobID + ".json", m.JobID + ".log"} {
		if _, err := os.Stat(filepath.Join(base, f)); err != nil {
			t.Errorf("legacy file %s missing: %v", f, err)
		}
	}
	if m.RunDir != "" {
		t.Errorf("legacy record must not carry run_dir: %q", m.RunDir)
	}
	if got := JobRunDir(cfg, m.JobID); got != JobRecordPath(m.JobID) {
		t.Errorf("JobRunDir legacy = %q", got)
	}
}

func TestProcStartSelf(t *testing.T) {
	s, err := procStart(os.Getpid())
	if err != nil || s == "" {
		t.Fatalf("procStart: %q %v", s, err)
	}
	if b, err := bootID(); err != nil || b == "" {
		t.Fatalf("bootID: %q %v", b, err)
	}
}
