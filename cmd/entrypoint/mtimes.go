package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Workspace mtimes (#38).
//
// A restored snapshot cache brings back build outputs (e.g. target/) but
// not the sources: actions/checkout writes every tracked file fresh, so
// each one is newer than the outputs built from it last time. Tools that
// judge staleness by mtime (cargo for path dependencies, make, ...) then
// rebuild everything the workspace owns.
//
// At the end of a job the entrypoint records, in the cache, each tracked
// file's blob id and mtime. After the next job's checkout it gives every
// file whose blob id still matches the mtime it had then. Files whose
// content changed keep their checkout mtime, so they are newer than the
// outputs and get rebuilt. Setting mtimes to commit times instead would
// be wrong under a prefix restore-key: a commit dated before the cached
// build would make its changed files look older than the stale outputs.

// mtimesRecordPath is where the record lives under the cache root. The
// cache is snapshotted with the job's outputs, so the record always
// describes the sources those outputs were built from.
const mtimesRecordPath = ".drawbar/workspace-mtimes.json"

type mtimesRecord struct {
	Version int                    `json:"version"`
	Files   map[string]mtimesEntry `json:"files"`
}

type mtimesEntry struct {
	Blob    string `json:"blob"`
	MtimeNs int64  `json:"mtime_ns"`
}

// runGit runs git in the workspace and returns its stdout. Tests can
// override it.
var runGit = func(workspace string, args ...string) ([]byte, error) {
	full := append([]string{"-C", workspace, "-c", "safe.directory=" + workspace}, args...)
	cmd := exec.Command("git", full...)
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errBuf.String()))
	}
	return out, nil
}

// isGitWorkspace reports whether a checkout sits at the workspace root.
func isGitWorkspace(workspace string) bool {
	_, err := os.Lstat(filepath.Join(workspace, ".git"))
	return err == nil
}

// cleanTrackedBlobs lists the regular files of HEAD's tree whose working
// copy matches HEAD, by path, with their blob ids. Symlinks and
// submodules are left out, and so is every path the worktree changed.
func cleanTrackedBlobs(workspace string) (map[string]string, error) {
	// Refresh the index's stat data first, so diff-index doesn't report
	// files whose mtime alone changed. Failure just means more of them
	// look changed.
	_, _ = runGit(workspace, "update-index", "-q", "--refresh")

	tree, err := runGit(workspace, "ls-tree", "-r", "-z", "--full-tree", "HEAD")
	if err != nil {
		return nil, err
	}
	dirtyOut, err := runGit(workspace, "diff-index", "--name-only", "-z", "HEAD")
	if err != nil {
		return nil, err
	}
	dirty := make(map[string]bool)
	for _, p := range strings.Split(string(dirtyOut), "\x00") {
		if p != "" {
			dirty[p] = true
		}
	}

	blobs := make(map[string]string)
	for _, rec := range strings.Split(string(tree), "\x00") {
		// "<mode> SP <type> SP <object> TAB <path>"
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 || fields[1] != "blob" {
			continue
		}
		if fields[0] != "100644" && fields[0] != "100755" {
			continue
		}
		if dirty[path] {
			continue
		}
		blobs[path] = fields[2]
	}
	return blobs, nil
}

// recordWorkspaceMtimes writes the mtimes of the workspace's clean
// tracked files into the cache. A workspace that isn't a git checkout
// records nothing.
func recordWorkspaceMtimes(workspace, cache string) (int, error) {
	if !isGitWorkspace(workspace) {
		return 0, nil
	}
	blobs, err := cleanTrackedBlobs(workspace)
	if err != nil {
		return 0, err
	}
	rec := mtimesRecord{Version: 1, Files: make(map[string]mtimesEntry, len(blobs))}
	for path, blob := range blobs {
		info, err := os.Lstat(filepath.Join(workspace, path))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		rec.Files[path] = mtimesEntry{Blob: blob, MtimeNs: info.ModTime().UnixNano()}
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return 0, fmt.Errorf("encoding mtimes: %w", err)
	}

	dst := filepath.Join(cache, mtimesRecordPath)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, fmt.Errorf("creating record dir: %w", err)
	}
	tmp := dst + ".tmp"
	f, err := openNoFollowForWrite(tmp, 0o644)
	if err != nil {
		return 0, fmt.Errorf("writing record: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return 0, fmt.Errorf("writing record: %w", err)
	}
	if err := f.Close(); err != nil {
		return 0, fmt.Errorf("writing record: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return 0, fmt.Errorf("renaming record: %w", err)
	}
	return len(rec.Files), nil
}

// restoreWorkspaceMtimes gives each clean tracked file whose blob id
// matches the cache's record the mtime recorded with it. It returns
// done=false while the workspace holds no checkout yet, so the caller
// tries again at the next step; any other outcome is final.
func restoreWorkspaceMtimes(workspace, cache string) (done bool, restored, tracked int, err error) {
	if !isGitWorkspace(workspace) {
		return false, 0, 0, nil
	}
	data, err := os.ReadFile(filepath.Join(cache, mtimesRecordPath))
	if errors.Is(err, fs.ErrNotExist) {
		return true, 0, 0, nil
	}
	if err != nil {
		return true, 0, 0, fmt.Errorf("reading record: %w", err)
	}
	var rec mtimesRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return true, 0, 0, fmt.Errorf("decoding record: %w", err)
	}
	if rec.Version != 1 {
		return true, 0, 0, fmt.Errorf("record version %d unsupported", rec.Version)
	}

	blobs, err := cleanTrackedBlobs(workspace)
	if err != nil {
		return true, 0, 0, err
	}
	for path, blob := range blobs {
		e, ok := rec.Files[path]
		if !ok || e.Blob != blob {
			continue
		}
		full := filepath.Join(workspace, path)
		info, err := os.Lstat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		t := time.Unix(0, e.MtimeNs)
		if err := os.Chtimes(full, t, t); err != nil {
			continue
		}
		restored++
	}
	// Bring the index's stat data up to date with the new mtimes, so
	// the next git status needn't rehash every file.
	_, _ = runGit(workspace, "update-index", "-q", "--refresh")
	return true, restored, len(blobs), nil
}

// restoreMtimesLogged runs restoreWorkspaceMtimes on the job's workspace
// and cache and says in the job log what it did. It returns whether the
// restore is settled (see restoreWorkspaceMtimes).
func restoreMtimesLogged() bool {
	start := time.Now()
	done, restored, tracked, err := restoreWorkspaceMtimes(workspaceRoot, cacheMirrorRoot)
	switch {
	case err != nil:
		fmt.Fprintf(stderr(), "drawbar: not restoring workspace mtimes: %v\n", err)
	case done && tracked > 0:
		fmt.Fprintf(stderr(), "drawbar: restored the cached mtimes of %d of %d tracked files (%s)\n",
			restored, tracked, time.Since(start).Round(time.Millisecond))
	}
	return done
}

// recordMtimesLogged runs recordWorkspaceMtimes on the job's workspace
// and cache, and says in the job log what it did.
func recordMtimesLogged() {
	start := time.Now()
	n, err := recordWorkspaceMtimes(workspaceRoot, cacheMirrorRoot)
	switch {
	case err != nil:
		fmt.Fprintf(stderr(), "drawbar: not recording workspace mtimes: %v\n", err)
	case n > 0:
		fmt.Fprintf(stderr(), "drawbar: recorded the mtimes of %d tracked files in the cache (%s)\n",
			n, time.Since(start).Round(time.Millisecond))
	}
}
