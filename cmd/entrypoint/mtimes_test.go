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
	old := map[string]time.Time{}
	for i, p := range []string{"a.txt", "sub/b.txt", "c.txt"} {
		old[p] = longAgo.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(filepath.Join(ws, p), old[p], old[p]); err != nil {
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

	res, err := restoreWorkspaceMtimes(ws, cache)
	if err != nil || !res.Done {
		t.Fatalf("restore: %+v err=%v", res, err)
	}
	if res.Restored != 2 || res.Tracked != 3 {
		t.Errorf("restored %d of %d, want 2 of 3", res.Restored, res.Tracked)
	}
	for _, p := range []string{"a.txt", "sub/b.txt"} {
		if got := mtime(t, filepath.Join(ws, p)); !got.Equal(old[p]) {
			t.Errorf("%s mtime = %v, want %v", p, got, old[p])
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
	res, err := restoreWorkspaceMtimes(ws, cache)
	if err != nil || res.Restored != 1 {
		t.Fatalf("restore: restored=%d err=%v, want 1 (a.txt only)", res.Restored, err)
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
	res, err := restoreWorkspaceMtimes(ws, cache)
	if err != nil || res.Restored != 0 {
		t.Fatalf("restore: restored=%d err=%v, want 0", res.Restored, err)
	}
}

func TestMtimes_WaitsForACheckout(t *testing.T) {
	ws, cache := t.TempDir(), t.TempDir()
	res, err := restoreWorkspaceMtimes(ws, cache)
	if err != nil || res.Done {
		t.Fatalf("restore on an empty workspace: %+v err=%v, want not done", res, err)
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
	res, err := restoreWorkspaceMtimes(ws, t.TempDir())
	if err != nil || !res.Done || res.Restored != 0 {
		t.Fatalf("restore with no record: %+v err=%v", res, err)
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
	res, err := restoreWorkspaceMtimes(ws, cache)
	if err == nil || !res.Done || res.Restored != 0 {
		t.Fatalf("restore with a bad record: %+v err=%v", res, err)
	}
}

func TestMtimes_TiesAreBrokenByPath(t *testing.T) {
	origin := newOrigin(t, map[string]string{"a": "a", "b": "b", "c": "c"})
	ws := filepath.Join(t.TempDir(), "workspace")
	checkout(t, origin, ws)
	// A coarse clock gives the whole checkout one mtime.
	for _, p := range []string{"a", "b", "c"} {
		if err := os.Chtimes(filepath.Join(ws, p), longAgo, longAgo); err != nil {
			t.Fatal(err)
		}
	}
	res, err := restoreWorkspaceMtimes(ws, t.TempDir())
	if err != nil || res.Retied != 2 {
		t.Fatalf("restore: %+v err=%v, want 2 moved", res, err)
	}
	for i, p := range []string{"a", "b", "c"} {
		want := longAgo.Add(time.Duration(i))
		if got := mtime(t, filepath.Join(ws, p)); !got.Equal(want) {
			t.Errorf("%s mtime = %v, want %v", p, got, want)
		}
	}

	// Recorded and restored, the untied mtimes stay put.
	cache := t.TempDir()
	if _, err := recordWorkspaceMtimes(ws, cache); err != nil {
		t.Fatal(err)
	}
	checkout(t, origin, ws)
	res, err = restoreWorkspaceMtimes(ws, cache)
	if err != nil || res.Restored != 3 || res.Retied != 0 {
		t.Fatalf("restore: %+v err=%v, want 3 restored, none moved", res, err)
	}
	if got := mtime(t, filepath.Join(ws, "c")); !got.Equal(longAgo.Add(2)) {
		t.Errorf("c mtime = %v, want %v", got, longAgo.Add(2))
	}
}

func TestMtimes_DirectoriesRestoredOnlyWithTheSameEntries(t *testing.T) {
	origin := newOrigin(t, map[string]string{"same/a": "a", "grown/b": "b"})
	ws := filepath.Join(t.TempDir(), "workspace")
	cache := t.TempDir()
	checkout(t, origin, ws)
	// The build writes an untracked file into grown/.
	mustWriteFile(t, filepath.Join(ws, "grown", "generated"), "g")
	for _, d := range []string{"same", "grown"} {
		if err := os.Chtimes(filepath.Join(ws, d), longAgo, longAgo); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := recordWorkspaceMtimes(ws, cache); err != nil {
		t.Fatal(err)
	}

	checkout(t, origin, ws)
	before := time.Now().Add(-time.Minute)
	res, err := restoreWorkspaceMtimes(ws, cache)
	if err != nil {
		t.Fatal(err)
	}
	if got := mtime(t, filepath.Join(ws, "same")); !got.Equal(longAgo) {
		t.Errorf("same/ mtime = %v, want %v", got, longAgo)
	}
	// grown/ lacks the generated file now, so whatever watched it must
	// see it as changed.
	if got := mtime(t, filepath.Join(ws, "grown")); got.Before(before) {
		t.Errorf("grown/ got an old mtime %v though its entries differ", got)
	}
	if res.Dirs < 1 {
		t.Errorf("restored %d directories, want same/ at least", res.Dirs)
	}
}

// TestMtimes_CargoKeepsUnchangedCratesFresh is the end-to-end reason for
// the feature: a fresh checkout over a restored target/ builds nothing
// but the crates whose sources changed. Each job checks out with one
// mtime for every file, as a coarse clock does.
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
	if _, err := exec.LookPath("cc"); err != nil {
		t.Skip("no cc to link build scripts")
	}
	pkg := func(name string) string {
		return "[package]\nname = \"" + name + "\"\nversion = \"0.1.0\"\nedition = \"2021\"\n"
	}
	origin := newOrigin(t, map[string]string{
		"Cargo.toml": "[workspace]\nmembers = [\"liba\", \"libb\", \"bs\", \"watch\", \"gen\"]\nresolver = \"2\"\n",
		".gitignore": "/target\n/gen/out/generated\n",
		// Plain crates, fingerprinted by rustc's dep-info.
		"liba/Cargo.toml": pkg("liba"),
		"liba/src/lib.rs": "pub fn a() -> u32 { 1 }\n",
		"libb/Cargo.toml": pkg("libb"),
		"libb/src/lib.rs": "pub fn b() -> u32 { 2 }\n",
		// A build script without rerun-if-changed: cargo fingerprints
		// the package's newest file and its path.
		"bs/Cargo.toml": pkg("bs"),
		"bs/build.rs":   "fn main() {}\n",
		"bs/src/lib.rs": "pub fn c() -> u32 { 3 }\n",
		"bs/src/x.rs":   "\n",
		"bs/src/y.rs":   "\n",
		"bs/README.md":  "bs\n",
		"bs/data/z.txt": "z\n",
		// rerun-if-changed on a directory: its own mtime counts.
		"watch/Cargo.toml":   pkg("watch"),
		"watch/build.rs":     "fn main() { println!(\"cargo:rerun-if-changed=data\"); }\n",
		"watch/src/lib.rs":   "pub fn d() -> u32 { 4 }\n",
		"watch/data/one.txt": "1\n",
		// A build script that writes an untracked file into the source
		// tree: the next checkout lacks it, so it must run again.
		"gen/Cargo.toml": pkg("gen"),
		"gen/build.rs": "fn main() {\n" +
			"    println!(\"cargo:rerun-if-changed=out\");\n" +
			"    std::fs::write(\"out/generated\", \"g\").unwrap();\n}\n",
		"gen/src/lib.rs": "pub fn e() -> u32 { 5 }\n",
		"gen/out/.keep":  "",
	})
	root := t.TempDir()
	ws := filepath.Join(root, "workspace")
	cache := filepath.Join(root, "cache")
	mustMkdir(t, cache)
	crates := []string{"liba", "libb", "bs", "watch", "gen"}

	// job checks out, restores, builds and records, and returns the
	// crates cargo compiled.
	job := func() map[string]bool {
		t.Helper()
		checkout(t, origin, ws)
		now := time.Now() // one for all: a tie on every file
		for _, p := range strings.Fields(gitT(t, ws, "ls-files")) {
			if err := os.Chtimes(filepath.Join(ws, p), now, now); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := restoreWorkspaceMtimes(ws, cache); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("cargo", "build", "-v", "--offline")
		cmd.Dir = ws
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+filepath.Join(cache, "target"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo build: %v\n%s", err, out)
		}
		if _, err := recordWorkspaceMtimes(ws, cache); err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, c := range crates {
			if strings.Contains(string(out), "Compiling "+c+" ") {
				got[c] = true
			} else if !strings.Contains(string(out), "Fresh "+c+" ") {
				t.Fatalf("%s neither Compiling nor Fresh:\n%s", c, out)
			}
		}
		if _, err := os.Stat(filepath.Join(ws, "gen", "out", "generated")); err != nil {
			t.Fatalf("gen's build script output is missing: %v", err)
		}
		return got
	}
	want := func(got map[string]bool, compiled ...string) {
		t.Helper()
		w := map[string]bool{}
		for _, c := range compiled {
			w[c] = true
		}
		for _, c := range crates {
			if got[c] != w[c] {
				t.Errorf("%s compiled=%v, want %v", c, got[c], w[c])
			}
		}
	}

	want(job(), crates...)
	// Same commit: only gen, whose build script's output isn't in the
	// checkout.
	want(job(), "gen")
	want(job(), "gen")
	// libb changed.
	commitFiles(t, origin, map[string]string{"libb/src/lib.rs": "pub fn b() -> u32 { 3 }\n"})
	want(job(), "libb", "gen")
}
