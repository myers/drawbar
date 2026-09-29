package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myers/drawbar/pkg/types"
	"github.com/nektos/act/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runExprManifest runs m with real shells in a fresh workspace, where the
// steps append to out.txt, and returns out.txt, stderr, state.jsonl and
// whether the job passed.
func runExprManifest(t *testing.T, m types.Manifest, actions map[string]string) (out, stderr, state string, ok bool) {
	t.Helper()
	shim, ws := t.TempDir(), t.TempDir()
	for rel, content := range actions {
		p := filepath.Join(ws, rel, "action.yml")
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	for i := range m.Steps {
		m.Steps[i].WorkDir = ws
		if m.Steps[i].Shell == "" && m.Steps[i].LocalAction == "" {
			m.Steps[i].Shell = "sh"
		}
	}
	data, err := json.Marshal(m)
	require.NoError(t, err)
	manifest := filepath.Join(shim, "manifest.json")
	require.NoError(t, os.WriteFile(manifest, data, 0o644))

	r, w, err := os.Pipe()
	require.NoError(t, err)
	orig := os.Stderr
	os.Stderr = w
	var buf bytes.Buffer
	done := make(chan struct{})
	go func() { io.Copy(&buf, r); close(done) }()
	ok = runEntrypoint(manifest, shim)
	w.Close()
	os.Stderr = orig
	<-done

	o, _ := os.ReadFile(filepath.Join(ws, "out.txt"))
	s, _ := os.ReadFile(filepath.Join(shim, "state.jsonl"))
	return string(o), buf.String(), string(s), ok
}

func exprContext() *types.EvalContext {
	return &types.EvalContext{
		GitHub:  &model.GithubContext{Sha: "abc123", Repository: "o/r"},
		Env:     map[string]string{"JOBV": "job-${{ github.sha }}"},
		Secrets: map[string]string{"TOKEN": "s3cret-value"},
		Vars:    map[string]string{"V": "a-var"},
	}
}

const setA = `echo "x=from-a" >> "$GITHUB_OUTPUT"`

// Expressions over contexts only known as the job runs (steps.*, env.*
// set through GITHUB_ENV) are evaluated in the pod just before each step,
// as are static ones and secrets; one that doesn't evaluate fails its step
// (#21).
func TestRunEntrypoint_StepExpressions(t *testing.T) {
	cases := []struct {
		name    string
		steps   []types.ManifestStep
		actions map[string]string
		want    string
		fail    bool
		stderr  string
	}{
		{
			name: "steps output in run",
			steps: []types.ManifestStep{
				{ID: "a", Command: setA},
				{ID: "b", Command: `echo "run=${{ steps.a.outputs.x }}" >> out.txt`},
			},
			want: "run=from-a\n",
		},
		{
			name: "steps output in step env",
			steps: []types.ManifestStep{
				{ID: "a", Command: setA},
				{ID: "b", Command: `echo "env=$V ${{ env.V }}" >> out.txt`, Env: map[string]string{"V": "${{ steps.a.outputs.x }}"}},
			},
			want: "env=from-a from-a\n",
		},
		{
			name: "steps output in with of a local action",
			steps: []types.ManifestStep{
				{ID: "a", Command: setA},
				{ID: "b", LocalAction: "act", With: map[string]string{"who": "${{ steps.a.outputs.x }}"}},
			},
			actions: map[string]string{"act": `
name: act
inputs:
  who: {}
runs:
  using: composite
  steps:
    - shell: sh
      run: echo "with=${{ inputs.who }}" >> out.txt
`},
			want: "with=from-a\n",
		},
		{
			name: "env set through GITHUB_ENV",
			steps: []types.ManifestStep{
				{ID: "a", Command: `echo "FOO=bar" >> "$GITHUB_ENV"`},
				{ID: "b", Command: `echo "foo=${{ env.FOO }}" >> out.txt`},
				{ID: "c", If: "env.FOO == 'bar'", Command: `echo "if=yes" >> out.txt`},
			},
			want: "foo=bar\nif=yes\n",
		},
		{
			name: "static contexts and the job's env",
			steps: []types.ManifestStep{
				{ID: "a", Command: `echo "${{ github.sha }} ${{ vars.V }} ${{ env.JOBV }} $JOBV" >> out.txt`},
			},
			want: "abc123 a-var job-abc123 job-abc123\n",
		},
		{
			name: "hashFiles over the workspace",
			steps: []types.ManifestStep{
				{ID: "a", Command: `echo hi > f.lock`},
				{ID: "b", Command: `echo "hash=${{ hashFiles('*.lock') != '' }}" >> out.txt`},
			},
			want: "hash=true\n",
		},
		{
			name: "secret in run",
			steps: []types.ManifestStep{
				{ID: "a", Command: `echo "secret=${{ secrets.TOKEN }}" >> out.txt`},
			},
			want: "secret=s3cret-value\n",
		},
		{
			name: "expression error fails the step",
			steps: []types.ManifestStep{
				{ID: "a", Name: "bad", Command: `echo "${{ fromJSON('{') }}" >> out.txt`},
				{ID: "b", Command: `echo "after" >> out.txt`},
			},
			fail:   true,
			stderr: `error: step 0 (bad): evaluating expressions: run:`,
		},
		{
			name: "expression error in env fails the step",
			steps: []types.ManifestStep{
				{ID: "a", Name: "bad", Command: `echo "ran" >> out.txt`, Env: map[string]string{"X": "${{ nosuchfn() }}"}},
			},
			fail:   true,
			stderr: `evaluating expressions: env X:`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := types.Manifest{
				Steps:   tc.steps,
				BaseEnv: map[string]string{"JOBV": "job-${{ github.sha }}"},
				Context: exprContext(),
			}
			out, stderr, state, ok := runExprManifest(t, m, tc.actions)
			assert.Equal(t, !tc.fail, ok, stderr)
			assert.Equal(t, tc.want, out)
			assert.Contains(t, stderr, tc.stderr)
			assert.NotContains(t, state, "s3cret-value")
		})
	}
}

// The matrix, strategy and inputs contexts come from the manifest, and
// are seen by run:, env:, if: and the job's env:; inside a composite
// action, inputs is the action's own (#22).
func TestRunEntrypoint_MatrixStrategyInputs(t *testing.T) {
	ctx := exprContext()
	ctx.Matrix = map[string]any{"os": "linux", "n": 2, "cfg": map[string]any{"deep": "yes"}}
	ctx.Strategy = map[string]any{"fail-fast": false, "max-parallel": 2}
	ctx.Inputs = map[string]any{"who": "octo", "flag": true}
	m := types.Manifest{
		Steps: []types.ManifestStep{
			{ID: "a", Command: `echo "run=${{ matrix.os }} ${{ matrix.n }} ${{ matrix.cfg.deep }} ${{ inputs.who }} ${{ inputs.flag }} ${{ strategy.fail-fast }} ${{ strategy.max-parallel }}" >> out.txt`},
			{ID: "b", Command: `echo "env=$M $I $S $JOBM" >> out.txt`, Env: map[string]string{
				"M": "${{ matrix.os }}", "I": "${{ inputs.who }}", "S": "${{ strategy.max-parallel }}",
			}},
			{ID: "c", If: "matrix.os == 'linux' && inputs.flag && !strategy.fail-fast", Command: `echo "if=yes" >> out.txt`},
			{ID: "d", If: "matrix.os == 'windows'", Command: `echo "if=wrong" >> out.txt`},
			{ID: "e", LocalAction: "act", With: map[string]string{"who": "action-${{ inputs.who }}"}},
		},
		BaseEnv: map[string]string{"JOBM": "job-${{ matrix.os }}"},
		Context: ctx,
	}
	ctx.Env = map[string]string{"JOBM": "job-${{ matrix.os }}"}
	out, stderr, _, ok := runExprManifest(t, m, map[string]string{"act": `
name: act
inputs:
  who: {}
runs:
  using: composite
  steps:
    - shell: sh
      run: echo "action=${{ inputs.who }} ${{ matrix.os }}" >> out.txt
`})
	require.True(t, ok, stderr)
	assert.Equal(t, "run=linux 2 yes octo true false 2\nenv=linux octo 2 job-linux\nif=yes\naction=action-octo linux\n", out)
}

// A remote composite's parts are evaluated in its frame: its inputs (from
// the using step's with:, which can read earlier steps), its own parts'
// outputs, its if:s and the using step's env:; its outputs: become the
// using step's steps.<id>.outputs (#21).
func TestRunEntrypoint_CompositeFrame(t *testing.T) {
	m := types.Manifest{
		Context: exprContext(),
		Frames: map[string]types.ManifestFrame{
			"f0": {
				StepID:  "comp",
				Inputs:  map[string]string{"who": "${{ steps.a.outputs.x }}", "loud": "no"},
				Env:     map[string]string{"OUTER": "${{ steps.a.outputs.x }}"},
				Outputs: map[string]string{"y": "${{ steps.p1.outputs.y }}"},
			},
			"f1": {
				Parent: "f0", StepID: "nested", If: "inputs.loud == 'yes'",
				Inputs: map[string]string{},
			},
		},
		Steps: []types.ManifestStep{
			{ID: "a", Command: setA},
			{ID: "comp", Group: "comp", Frame: "f0", FrameStepID: "p1", Partial: true,
				Command: `echo "in=${{ inputs.who }} outer=$OUTER" >> out.txt; echo "y=Y-${{ inputs.who }}" >> "$GITHUB_OUTPUT"`},
			{ID: "comp-1", Group: "comp", Frame: "f0", FrameStepID: "__1", Partial: true, PartIf: "inputs.loud == 'yes'",
				Command: `echo "loud part ran" >> out.txt`},
			{ID: "comp-2", Group: "comp", Frame: "f1", FrameStepID: "__0", Partial: true,
				Command: `echo "nested ran" >> out.txt`},
			{ID: "comp-3", Group: "comp", Frame: "f0", FrameStepID: "__3",
				Command: `echo "sibling=${{ steps.p1.outputs.y }} job-scope=${{ steps.a.outputs.x }}" >> out.txt`},
			{ID: "after", Command: `echo "after=${{ steps.comp.outputs.y }} p1=${{ steps.p1.outputs.y }}" >> out.txt`},
		},
	}
	out, stderr, _, ok := runExprManifest(t, m, nil)
	require.True(t, ok, stderr)
	assert.Equal(t, strings.Join([]string{
		"in=from-a outer=from-a",
		"sibling=Y-from-a job-scope=",
		"after=Y-from-a p1=",
	}, "\n")+"\n", out)
	assert.Contains(t, stderr, "skipped (condition: inputs.loud == 'yes')")
}
