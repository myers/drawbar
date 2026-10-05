package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// git runs git in dir for a test, failing it on error.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// newOrigin makes a repository holding files, committed, and returns it.
func newOrigin(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	gitT(t, dir, "init", "-q", "-b", "main")
	commitFiles(t, dir, files)
	return dir
}

func commitFiles(t *testing.T, repo string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		mustMkdir(t, filepath.Dir(filepath.Join(repo, p)))
		mustWriteFile(t, filepath.Join(repo, p), c)
	}
	gitT(t, repo, "add", ".")
	gitT(t, repo, "commit", "-q", "-m", "c")
}

// checkout clones origin into workspace the way a fresh job does: a new
// directory, every file written now.
func checkout(t *testing.T, origin, workspace string) {
	t.Helper()
	if err := os.RemoveAll(workspace); err != nil {
		t.Fatal(err)
	}
	gitT(t, filepath.Dir(workspace), "clone", "-q", "--depth=1", "file://"+origin, workspace)
}

func mtime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

var longAgo = time.Date(2020, 1, 2, 3, 4, 5, 6, time.UTC)

func TestMtimes_UnchangedFilesGetRecordedMtime(t *testing.T) {
	origin := newOrigin(t, map[string]string{"a.txt": "a", "sub/b.txt": "b", "c.txt": "c"})
	ws := filepath.Join(t.TempDir(), "workspace")
	cache := t.TempDir()

	// Job 1: checkout, then pretend the files are old, and record.
	checkout(t, origin, ws)
	for _, p := range []string{"a.txt", "sub/b.txt", "c.txt"} {
		if err := os.Chtimes(filepath.Join(ws, p), longAgo, longAgo); err != nil {
			t.Fatal(err)
		}
	}
	n, err := recordWorkspaceMtimes(ws, cache)
	if err != nil || n != 3 {
		t.Fatalf("record: n=%d err=%v", n, err)
	}

	// A new commit changes c.txt; job 2 checks it out fresh.
	commitFiles(t, origin, map[string]string{"c.txt": "c2"})
	checkout(t, origin, ws)
	before := time.Now().Add(-time.Minute)

	done, restored, tracked, err := restoreWorkspaceMtimes(ws, cache)
	if err != nil || !done {
		t.Fatalf("restore: done=%v err=%v", done, err)
	}
	if restored != 2 || tracked != 3 {
		t.Errorf("restored %d of %d, want 2 of 3", restored, tracked)
	}
	for _, p := range []string{"a.txt", "sub/b.txt"} {
		if got := mtime(t, filepath.Join(ws, p)); !got.Equal(longAgo) {
			t.Errorf("%s mtime = %v, want %v", p, got, longAgo)
		}
	}
	if got := mtime(t, filepath.Join(ws, "c.txt")); got.Before(before) {
		t.Errorf("changed c.txt got an old mtime %v; it must stay newer than the cached outputs", got)
	}
}

func TestMtimes_DirtyFilesAreNotRecorded(t *testing.T) {
	origin := newOrigin(t, map[string]string{"a.txt": "a", "b.txt": "b"})
	ws := filepath.Join(t.TempDir(), "workspace")
	cache := t.TempDir()
	checkout(t, origin, ws)
	// A step edits b.txt; the outputs may be built from the edit, which the
	// next checkout won't have.
	mustWriteFile(t, filepath.Join(ws, "b.txt"), "edited")

	if n, err := recordWorkspaceMtimes(ws, cache); err != nil || n != 1 {
		t.Fatalf("record: n=%d err=%v, want 1", n, err)
	}
	checkout(t, origin, ws)
	_, restored, _, err := restoreWorkspaceMtimes(ws, cache)
	if err != nil || restored != 1 {
		t.Fatalf("restore: restored=%d err=%v, want 1 (a.txt only)", restored, err)
	}
}

func TestMtimes_DirtyFilesAreNotRestored(t *testing.T) {
	origin := newOrigin(t, map[string]string{"a.txt": "a"})
	ws := filepath.Join(t.TempDir(), "workspace")
	cache := t.TempDir()
	checkout(t, origin, ws)
	if _, err := recordWorkspaceMtimes(ws, cache); err != nil {
		t.Fatal(err)
	}
	checkout(t, origin, ws)
	mustWriteFile(t, filepath.Join(ws, "a.txt"), "edited before the restore")
	_, restored, _, err := restoreWorkspaceMtimes(ws, cache)
	if err != nil || restored != 0 {
		t.Fatalf("restore: restored=%d err=%v, want 0", restored, err)
	}
}

func TestMtimes_WaitsForACheckout(t *testing.T) {
	ws, cache := t.TempDir(), t.TempDir()
	done, _, _, err := restoreWorkspaceMtimes(ws, cache)
	if err != nil || done {
		t.Fatalf("restore on an empty workspace: done=%v err=%v, want not done", done, err)
	}
	if n, err := recordWorkspaceMtimes(ws, cache); err != nil || n != 0 {
		t.Fatalf("record on an empty workspace: n=%d err=%v", n, err)
	}
	if _, err := os.Stat(filepath.Join(cache, mtimesRecordPath)); err == nil {
		t.Error("record written for a workspace with no checkout")
	}
}

func TestMtimes_NoRecordIsANoOp(t *testing.T) {
	origin := newOrigin(t, map[string]string{"a.txt": "a"})
	ws := filepath.Join(t.TempDir(), "workspace")
	checkout(t, origin, ws)
	before := mtime(t, filepath.Join(ws, "a.txt"))
	done, restored, _, err := restoreWorkspaceMtimes(ws, t.TempDir())
	if err != nil || !done || restored != 0 {
		t.Fatalf("restore with no record: done=%v restored=%d err=%v", done, restored, err)
	}
	if got := mtime(t, filepath.Join(ws, "a.txt")); !got.Equal(before) {
		t.Errorf("mtime changed without a record: %v -> %v", before, got)
	}
}

func TestMtimes_BadRecordIsReportedAndSettled(t *testing.T) {
	origin := newOrigin(t, map[string]string{"a.txt": "a"})
	ws := filepath.Join(t.TempDir(), "workspace")
	cache := t.TempDir()
	checkout(t, origin, ws)
	mustMkdir(t, filepath.Join(cache, ".drawbar"))
	mustWriteFile(t, filepath.Join(cache, mtimesRecordPath), "{not json")
	done, restored, _, err := restoreWorkspaceMtimes(ws, cache)
	if err == nil || !done || restored != 0 {
		t.Fatalf("restore with a bad record: done=%v restored=%d err=%v", done, restored, err)
	}
}

// TestMtimes_CargoKeepsUnchangedCratesFresh is the end-to-end reason for
// the feature: a fresh checkout over a restored target/ builds nothing
// but the crates whose sources changed.
func TestMtimes_CargoKeepsUnchangedCratesFresh(t *testing.T) {
	if testing.Short() {
		t.Skip("builds with cargo")
	}
	// Where the builds run, not here: a toolchain manager's shim may only
	// resolve cargo inside some directories.
	probe := exec.Command("cargo", "--version")
	probe.Dir = t.TempDir()
	if err := probe.Run(); err != nil {
		t.Skip("cargo not available")
	}
	origin := newOrigin(t, map[string]string{
		"Cargo.toml":      "[workspace]\nmembers = [\"liba\", \"libb\"]\nresolver = \"2\"\n",
		"liba/Cargo.toml": "[package]\nname = \"liba\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"liba/src/lib.rs": "pub fn a() -> u32 { 1 }\n",
		"libb/Cargo.toml": "[package]\nname = \"libb\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"libb/src/lib.rs": "pub fn b() -> u32 { 2 }\n",
		".gitignore":      "/target\n",
	})
	root := t.TempDir()
	ws := filepath.Join(root, "workspace")
	cache := filepath.Join(root, "cache")
	mustMkdir(t, cache)

	build := func() string {
		t.Helper()
		cmd := exec.Command("cargo", "build", "-v", "--offline")
		cmd.Dir = ws
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+filepath.Join(cache, "target"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo build: %v\n%s", err, out)
		}
		return string(out)
	}
	compiled := func(out, crate string) bool { return strings.Contains(out, "Compiling "+crate+" ") }
	fresh := func(out, crate string) bool { return strings.Contains(out, "Fresh "+crate+" ") }

	// Job 1: cold build, then record.
	checkout(t, origin, ws)
	out := build()
	if !compiled(out, "liba") || !compiled(out, "libb") {
		t.Fatalf("cold build compiled neither crate:\n%s", out)
	}
	if _, err := recordWorkspaceMtimes(ws, cache); err != nil {
		t.Fatal(err)
	}

	// Without the restore, a fresh checkout recompiles everything: this is
	// the bug.
	checkout(t, origin, ws)
	out = build()
	if !compiled(out, "liba") || !compiled(out, "libb") {
		t.Fatalf("expected a fresh checkout to recompile both crates:\n%s", out)
	}
	if _, err := recordWorkspaceMtimes(ws, cache); err != nil {
		t.Fatal(err)
	}

	// Job 2, same commit: nothing recompiles.
	checkout(t, origin, ws)
	if _, _, _, err := restoreWorkspaceMtimes(ws, cache); err != nil {
		t.Fatal(err)
	}
	out = build()
	if !fresh(out, "liba") || !fresh(out, "libb") {
		t.Fatalf("expected both crates Fresh after the restore:\n%s", out)
	}
	if _, err := recordWorkspaceMtimes(ws, cache); err != nil {
		t.Fatal(err)
	}

	// Job 3, libb changed: only libb recompiles.
	commitFiles(t, origin, map[string]string{"libb/src/lib.rs": "pub fn b() -> u32 { 3 }\n"})
	checkout(t, origin, ws)
	if _, _, _, err := restoreWorkspaceMtimes(ws, cache); err != nil {
		t.Fatal(err)
	}
	out = build()
	if !fresh(out, "liba") || !compiled(out, "libb") {
		t.Fatalf("expected liba Fresh and libb recompiled:\n%s", out)
	}
}
