package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myers/drawbar/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A step's working-directory (the controller has already chosen it over
// the job's and the workflow's defaults.run) is relative to the workspace
// unless absolute, may hold expressions, which are evaluated in the pod in
// the step's own scope, and fails the step when it doesn't exist (#23).
func TestRunEntrypoint_WorkingDirectory(t *testing.T) {
	abs := t.TempDir()
	m := types.Manifest{
		Context: exprContext(),
		Frames: map[string]types.ManifestFrame{
			"f0": {StepID: "comp", Inputs: map[string]string{"dir": "sub/deeper"}},
		},
		Steps: []types.ManifestStep{
			{ID: "mk", Command: "mkdir -p sub/deeper sub/x-abc123"},
			{ID: "rel", WorkingDirectory: "sub", Command: `basename "$PWD" >> ../out.txt`},
			{ID: "expr", WorkingDirectory: "sub/x-${{ github.sha }}", Command: `basename "$PWD" >> ../../out.txt`},
			{ID: "abs", WorkingDirectory: abs, Command: `pwd > here.txt`},
			{ID: "comp", Group: "comp", Frame: "f0", FrameStepID: "p", WorkingDirectory: "${{ inputs.dir }}",
				Command: `basename "$PWD" >> ../../out.txt`},
			{ID: "none", Command: `test -d sub && echo top >> out.txt`},
			{ID: "missing", WorkingDirectory: "nope", Command: `echo ran >> ../out.txt`},
		},
	}
	out, stderr, _, ok := runExprManifest(t, m, nil)
	assert.False(t, ok, "a missing working-directory fails the step")
	assert.Equal(t, "sub\nx-abc123\ndeeper\ntop\n", out)
	here, err := os.ReadFile(filepath.Join(abs, "here.txt"))
	require.NoError(t, err)
	assert.Equal(t, abs+"\n", string(here))
	assert.Contains(t, stderr, "working-directory")
	assert.Contains(t, stderr, "nope")
	assert.Contains(t, stderr, "does not exist")
}

// A working-directory that doesn't evaluate fails its step.
func TestRunEntrypoint_WorkingDirectoryBadExpression(t *testing.T) {
	m := types.Manifest{Steps: []types.ManifestStep{
		{ID: "a", WorkingDirectory: "${{ nosuch( }}", Command: `echo ran >> out.txt`},
	}}
	out, stderr, _, ok := runExprManifest(t, m, nil)
	assert.False(t, ok)
	assert.Empty(t, out)
	assert.Contains(t, stderr, "working-directory")
}

// stubRun replaces runCommand for the test and records each command.
func stubRun(t *testing.T) *[]*exec.Cmd {
	t.Helper()
	var c []*exec.Cmd
	orig := runCommand
	runCommand = func(cmd *exec.Cmd) error { c = append(c, cmd); return nil }
	t.Cleanup(func() { runCommand = orig })
	return &c
}

// The built-in shells run as GitHub runs them; a shell that sets nothing
// keeps drawbar's `sh -e` (#23).
func TestShellCommand_BuiltIn(t *testing.T) {
	cases := []struct {
		shell string
		want  []string
	}{
		{"", []string{"/bin/sh", "-e", "-c", "echo hi"}},
		{"sh", []string{"/bin/sh", "-e", "-c", "echo hi"}},
		{"bash", []string{"/bin/bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", "echo hi"}},
		{"python", []string{"python3", "-c", "echo hi"}},
	}
	for _, c := range cases {
		t.Run(c.shell, func(t *testing.T) {
			cmds := stubRun(t)
			code := executeStep(context.Background(), StepDef{Command: "echo hi", Shell: c.shell}, map[string]string{})
			assert.Equal(t, 0, code)
			require.Len(t, *cmds, 1)
			assert.Equal(t, c.want, (*cmds)[0].Args)
		})
	}
}

// A custom shell is a `command [options] {0}` template: {0} is a file
// holding the script, removed when the step ends; without {0} the file is
// the last argument. pwsh runs a .ps1 file, as on GitHub (#23).
func TestShellCommand_Templates(t *testing.T) {
	tmp := t.TempDir()
	cases := []struct {
		shell string
		check func(t *testing.T, args []string)
	}{
		{"perl -w {0}", func(t *testing.T, args []string) {
			require.Len(t, args, 3)
			assert.Equal(t, []string{"perl", "-w"}, args[:2])
			assert.True(t, strings.HasPrefix(args[2], tmp+"/"), args[2])
		}},
		{"node", func(t *testing.T, args []string) {
			require.Len(t, args, 2)
			assert.Equal(t, "node", args[0])
			assert.True(t, strings.HasPrefix(args[1], tmp+"/"), args[1])
		}},
		{`bash -c "source {0}" x`, func(t *testing.T, args []string) {
			require.Len(t, args, 4)
			assert.Equal(t, []string{"bash", "-c"}, args[:2])
			assert.True(t, strings.HasPrefix(args[2], "source "+tmp+"/"), args[2])
			assert.Equal(t, "x", args[3])
		}},
		{"pwsh", func(t *testing.T, args []string) {
			require.Len(t, args, 3)
			assert.Equal(t, []string{"pwsh", "-command"}, args[:2])
			assert.True(t, strings.HasPrefix(args[2], ". '"+tmp+"/"), args[2])
			assert.True(t, strings.HasSuffix(args[2], ".ps1'"), args[2])
		}},
	}
	for _, c := range cases {
		t.Run(c.shell, func(t *testing.T) {
			var seen string
			orig := runCommand
			runCommand = func(cmd *exec.Cmd) error {
				entries, _ := os.ReadDir(tmp)
				require.Len(t, entries, 1, "the script file exists while the step runs")
				data, err := os.ReadFile(filepath.Join(tmp, entries[0].Name()))
				require.NoError(t, err)
				seen = string(data)
				c.check(t, cmd.Args)
				return nil
			}
			t.Cleanup(func() { runCommand = orig })
			code := executeStep(context.Background(), StepDef{Command: "print 1", Shell: c.shell},
				map[string]string{"RUNNER_TEMP": tmp})
			assert.Equal(t, 0, code)
			assert.Equal(t, "print 1", seen)
			entries, _ := os.ReadDir(tmp)
			assert.Empty(t, entries, "the script file is removed after the step")
		})
	}
}

// Windows-only shells, and an unparseable template, fail the step.
func TestShellCommand_Refused(t *testing.T) {
	for _, shell := range []string{"cmd", "powershell", `bash -c "unterminated {0}`} {
		t.Run(shell, func(t *testing.T) {
			cmds := stubRun(t)
			code := executeStep(context.Background(), StepDef{Command: "x", Shell: shell},
				map[string]string{"RUNNER_TEMP": t.TempDir()})
			assert.Equal(t, 1, code)
			assert.Empty(t, *cmds)
		})
	}
}

// Real shells: a custom template's options apply (nounset here), and a
// python step runs Python.
func TestRunEntrypoint_Shells(t *testing.T) {
	steps := []types.ManifestStep{
		{ID: "custom", Shell: "sh -e {0}", Command: `test -f "$0" && echo "custom=file" >> out.txt`},
		{ID: "nounset", Shell: "sh -u {0}", ContinueOnError: true, Command: `echo "unset=$NO_SUCH_VAR_23" >> out.txt`},
	}
	want := "custom=file\n"
	if _, err := exec.LookPath("python3"); err == nil {
		steps = append(steps, types.ManifestStep{ID: "py", Shell: "python",
			Command: "open('out.txt', 'a').write('py=%d\\n' % (6 * 7))"})
		want += "py=42\n"
	}
	m := types.Manifest{Steps: steps}
	out, stderr, _, ok := runExprManifest(t, m, nil)
	require.True(t, ok, stderr)
	assert.Equal(t, want, out)
}

// A local composite's run: part takes its own working-directory, relative
// to the workspace; a missing one fails the part (#23).
func TestRunEntrypoint_LocalCompositeWorkingDirectory(t *testing.T) {
	m := types.Manifest{Steps: []types.ManifestStep{
		{ID: "mk", Command: "mkdir -p sub"},
		{ID: "act", LocalAction: "act", With: map[string]string{"dir": "sub"}},
	}}
	out, stderr, _, ok := runExprManifest(t, m, map[string]string{"act": `
name: act
inputs:
  dir: {}
runs:
  using: composite
  steps:
    - shell: sh
      working-directory: ${{ inputs.dir }}
      run: basename "$PWD" >> ../out.txt
    - shell: sh
      working-directory: nope
      run: echo ran >> ../out.txt
`})
	assert.False(t, ok)
	assert.Equal(t, "sub\n", out)
	assert.Contains(t, stderr, "working-directory")
	assert.Contains(t, stderr, "does not exist")
}
