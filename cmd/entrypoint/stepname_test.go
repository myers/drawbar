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

const (
	nameSecret = "s3cr3t-dummy-value"
	nameToken  = "ghs_job-token-value"
)

// runNameManifest runs m in a fresh workspace holding actionYml and returns
// state.jsonl's event names, state.jsonl itself and the job log.
func runNameManifest(t *testing.T, actionYml map[string]string, m types.Manifest) (names []string, state, log string, ok bool) {
	t.Helper()
	shim, ws := t.TempDir(), t.TempDir()
	for rel, content := range actionYml {
		p := filepath.Join(ws, rel, "action.yml")
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	for i := range m.Steps {
		m.Steps[i].WorkDir = ws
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

	raw, err := os.ReadFile(filepath.Join(shim, "state.jsonl"))
	require.NoError(t, err)
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var ev types.StateEvent
		require.NoError(t, json.Unmarshal([]byte(line), &ev))
		names = append(names, ev.Event+" "+ev.Name)
	}
	return names, string(raw), buf.String(), ok
}

func nameContext() *types.EvalContext {
	return &types.EvalContext{
		GitHub:  &model.GithubContext{Actor: "alice", Token: nameToken},
		Matrix:  map[string]any{"os": "linux"},
		Secrets: map[string]string{"DUMMY": nameSecret, "SHORT": "ab"},
	}
}

// A step's name: is evaluated in the pod before its first event, in its
// own scope (a composite part's in the composite's), with steps.* of the
// steps before it. Secrets in it are masked, in state.jsonl and the job log
// alike; one that doesn't evaluate is shown raw with a warning, and a
// derived "Run <script>" name is never evaluated (#35).
func TestRunEntrypoint_EvaluatesStepNames(t *testing.T) {
	names, state, log, ok := runNameManifest(t, nil, types.Manifest{
		Context: nameContext(),
		Frames:  map[string]types.ManifestFrame{"f": {StepID: "comp", Inputs: map[string]string{"who": "${{ matrix.os }}-in"}}},
		Steps: []types.ManifestStep{
			{ID: "a", Name: "Build for ${{ matrix.os }}", NameExpr: true, Command: `echo x=42 >> "$GITHUB_OUTPUT"`},
			{ID: "b", Name: "Step for ${{ github.actor }} got ${{ steps.a.outputs.x }}", NameExpr: true, Command: "exit 3", ContinueOnError: true},
			{ID: "c", Name: "Secret ${{ secrets.DUMMY }} ${{ github.token }} ${{ secrets.SHORT }}", NameExpr: true, Command: "exit 2", ContinueOnError: true},
			{ID: "d", Name: "Env ${{ env.WHO }}", NameExpr: true, Env: map[string]string{"WHO": "${{ secrets.DUMMY }}x"}, Command: "exit 5", ContinueOnError: true},
			{ID: "e", Name: "Bad ${{ fromJSON('{') }}", NameExpr: true, If: "false", Command: "true"},
			{ID: "g", Name: "Run echo ${{ matrix.os }}", If: "false", Command: "true"},
			{ID: "p", Name: "Part for ${{ inputs.who }}", NameExpr: true, Frame: "f", FrameStepID: "p", Command: "exit 4", ContinueOnError: true},
		},
	})
	require.True(t, ok, log)
	assert.Equal(t, []string{
		"start Build for linux", "end Build for linux",
		"start Step for alice got 42", "end Step for alice got 42",
		"start Secret *** *** ab", "end Secret *** *** ab",
		"start Env ***x", "end Env ***x",
		"skip Bad ${{ fromJSON('{') }}",
		"skip Run echo ${{ matrix.os }}",
		"start Part for linux-in", "end Part for linux-in",
	}, names)
	assert.Contains(t, log, "Step 1 (Step for alice got 42) failed with exit code 3")
	assert.Contains(t, log, "Step 2 (Secret *** *** ab) failed with exit code 2")
	assert.Contains(t, log, "Step 6 (Part for linux-in) failed with exit code 4")
	assert.Contains(t, log, "warning: step 4 (Bad ${{ fromJSON('{') }}): evaluating its name:")
	assert.Contains(t, log, "Step 4 (Bad ${{ fromJSON('{') }}) skipped")
	assert.Contains(t, log, "Step 5 (Run echo ${{ matrix.os }}) skipped")
	for _, secret := range []string{nameSecret, nameToken} {
		assert.NotContains(t, state, secret)
		assert.NotContains(t, log, secret)
	}
}

// A local composite's part names are evaluated in the action's scope, its
// inputs included, with the job's secrets masked (#35).
func TestRunEntrypoint_EvaluatesLocalPartNames(t *testing.T) {
	_, state, log, ok := runNameManifest(t, map[string]string{"act": `
inputs:
  who:
    default: world
runs:
  using: composite
  steps:
    - name: Greet ${{ inputs.who }} as ${{ secrets.DUMMY }}
      if: failure()
      shell: sh
      run: echo never
    - name: Broken ${{ fromJSON('{') }}
      if: failure()
      shell: sh
      run: echo never
`}, types.Manifest{
		Context: nameContext(),
		Steps:   []types.ManifestStep{{ID: "s", Name: "Use ${{ matrix.os }}", NameExpr: true, LocalAction: "act"}},
	})
	require.True(t, ok, log)
	assert.Contains(t, state, `"name":"Use linux"`)
	assert.Contains(t, log, "./act: step Greet world as *** skipped")
	assert.Contains(t, log, "warning: local action ./act, step 2: evaluating its name:")
	assert.Contains(t, log, "./act: step Broken ${{ fromJSON('{') }} skipped")
	assert.NotContains(t, log, nameSecret)
}

func TestSecretMask(t *testing.T) {
	m := newSecretMask(&types.EvalContext{
		GitHub:  &model.GithubContext{Token: "tok-1234"},
		Secrets: map[string]string{"A": "abcd", "B": "abcdef-long", "C": "one-line\r\ntwo-line", "D": "xy"},
	})
	assert.Equal(t, "*** *** *** *** *** xy", m.mask("abcdef-long abcd tok-1234 one-line two-line xy"))
	assert.Nil(t, newSecretMask(nil))
	assert.Nil(t, newSecretMask(&types.EvalContext{Secrets: map[string]string{"A": "abc"}}))
	assert.Equal(t, "abc", (*secretMask)(nil).mask("abc"))
}
