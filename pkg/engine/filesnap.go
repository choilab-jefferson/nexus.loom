package engine

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/choilab-jefferson/nexus.loom/pkg/policy"
)

const (
	// MaxFilesChanged caps the total entries across added+modified+deleted.
	MaxFilesChanged = 1000
	// MaxSnapshotEntries bounds the snapshot walk (and the baseline stored in checkpoints).
	MaxSnapshotEntries = 20000
)

// FileStat is the per-file fingerprint used to detect changes.
type FileStat struct {
	Size    int64  `json:"size"`
	MtimeNs int64  `json:"mtime_ns"`
	Mode    uint32 `json:"mode"`
}

// Snapshot is a bounded workspace listing keyed by slash-separated relative path.
type Snapshot struct {
	Files     map[string]FileStat `json:"files"`
	Truncated bool                `json:"truncated,omitempty"`
}

// FilesChanged is the workspace change manifest in TaskResult.
type FilesChanged struct {
	Added     []string `json:"added"`
	Modified  []string `json:"modified"`
	Deleted   []string `json:"deleted"`
	Truncated bool     `json:"truncated"`
}

func emptyFilesChanged() FilesChanged {
	return FilesChanged{Added: []string{}, Modified: []string{}, Deleted: []string{}}
}

// loomOwnedExcluder returns a predicate matching loom's own bookkeeping files for a trace path:
// the trace, <trace>.ckpt, <trace>.lock and checkpoint temp files (.ckpt-*) in the trace dir.
// Nil when tracePath is empty.
func loomOwnedExcluder(tracePath string) func(string) bool {
	if tracePath == "" {
		return nil
	}
	abs, err := filepath.Abs(tracePath)
	if err != nil {
		return nil
	}
	dir := resolveDir(filepath.Dir(abs))
	base := filepath.Base(abs)
	return func(p string) bool {
		if resolveDir(filepath.Dir(p)) != dir {
			return false
		}
		n := filepath.Base(p)
		return n == base || n == base+".ckpt" || n == base+".lock" || strings.HasPrefix(n, ".ckpt-")
	}
}

// scratchRel is the per-workspace scratch directory for throwaway helper scripts (workspace-relative, slash form).
const scratchRel = ".loom/tmp"

// scratchExcluder matches files under <workspace>/.loom/tmp (and a symlink or file named tmp there):
// scratch files are removed at run end and never reported in files_changed. Nil for an empty workspace.
func scratchExcluder(workspace string) func(string) bool {
	if workspace == "" {
		return nil
	}
	return func(p string) bool {
		rel, err := filepath.Rel(workspace, p)
		if err != nil {
			return false
		}
		rel = filepath.ToSlash(rel)
		return rel == scratchRel || strings.HasPrefix(rel, scratchRel+"/")
	}
}

// ownedExcluder combines loom's own trace/checkpoint files and the scratch dir.
func ownedExcluder(pol *policy.PolicyConfig, tracePath string) func(string) bool {
	owned := loomOwnedExcluder(tracePath)
	var scratch func(string) bool
	if pol != nil {
		scratch = scratchExcluder(pol.Workspace)
	}
	return func(p string) bool {
		return (owned != nil && owned(p)) || (scratch != nil && scratch(p))
	}
}

// scratchResumable reports whether a run ending with status may be continued by `loom resume` / `loom.resume`
// (paused, interrupted, budget-stopped): its scratch files are kept so the resumed run can still use them.
func scratchResumable(status string) bool {
	return status == "paused" || status == "interrupted" || status == "budget_exhausted"
}

// removeScratch deletes <workspace>/.loom/tmp, then .loom itself when that leaves it empty. It acts only when
// .loom and .loom/tmp are real directories (Lstat, never a symlink) under the symlink-resolved workspace, and
// os.RemoveAll does not follow symlinks inside, so nothing outside the workspace is ever touched. Best effort.
func removeScratch(workspace string) {
	if workspace == "" {
		return
	}
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return
	}
	ws, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return
	}
	loomDir := filepath.Join(ws, ".loom")
	tmp := filepath.Join(loomDir, "tmp")
	for _, d := range []string{loomDir, tmp} {
		fi, err := os.Lstat(d)
		if err != nil || !fi.IsDir() {
			return
		}
	}
	if os.RemoveAll(tmp) != nil {
		return
	}
	_ = os.Remove(loomDir) // succeeds only when empty (jobs/ etc. keep it)
}

func resolveDir(d string) string {
	if r, err := filepath.EvalSymlinks(d); err == nil {
		return r
	}
	return d
}

// TakeSnapshot walks root recording regular files and symlinks (links are recorded, never
// followed). .git is skipped, as is anything exclude (optional) matches (absolute path).
func TakeSnapshot(root string, exclude ...func(string) bool) *Snapshot {
	s := &Snapshot{Files: map[string]FileStat{}}
	if root == "" {
		return s
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" && p != root {
				return filepath.SkipDir
			}
			return nil
		}
		for _, ex := range exclude {
			if ex != nil && ex(p) {
				return nil
			}
		}
		if len(s.Files) >= MaxSnapshotEntries {
			s.Truncated = true
			return filepath.SkipAll
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil
		}
		s.Files[filepath.ToSlash(rel)] = FileStat{Size: info.Size(), MtimeNs: info.ModTime().UnixNano(), Mode: uint32(info.Mode())}
		return nil
	})
	return s
}

// DiffSnapshots computes the manifest between a baseline and the current snapshot.
func DiffSnapshots(base, cur *Snapshot) FilesChanged {
	fc := emptyFilesChanged()
	if base == nil || cur == nil {
		return fc
	}
	for p, st := range cur.Files {
		if b, ok := base.Files[p]; !ok {
			fc.Added = append(fc.Added, p)
		} else if b != st {
			fc.Modified = append(fc.Modified, p)
		}
	}
	for p := range base.Files {
		if _, ok := cur.Files[p]; !ok {
			fc.Deleted = append(fc.Deleted, p)
		}
	}
	sort.Strings(fc.Added)
	sort.Strings(fc.Modified)
	sort.Strings(fc.Deleted)
	fc.Truncated = base.Truncated || cur.Truncated
	budget := MaxFilesChanged
	for _, l := range []*[]string{&fc.Added, &fc.Modified, &fc.Deleted} {
		if len(*l) > budget {
			*l = (*l)[:budget]
			fc.Truncated = true
		}
		budget -= len(*l)
	}
	return fc
}
