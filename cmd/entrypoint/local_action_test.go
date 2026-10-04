package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myers/drawbar/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runLocalManifest writes an action into a fresh workspace, runs steps
// against it and returns the shim dir, the workspace and stderr.
func runLocalManifest(t *testing.T, actionYml map[string]string, steps []types.ManifestStep) (shim, ws, stderr string, ok bool) {
	t.Helper()
	shim, ws = t.TempDir(), t.TempDir()
	for rel, content := range actionYml {
		p := filepath.Join(ws, rel, "action.yml")
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	for i := range steps {
		steps[i].WorkDir = ws
	}
	data, err := json.Marshal(types.Manifest{Steps: steps})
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
	return shim, ws, buf.String(), ok
}

const helloComposite = `
name: hello
inputs:
  who:
    default: world
outputs:
  greeting:
    value: ${{ steps.say.outputs.greeting }}
runs:
  using: composite
  steps:
    - id: say
      shell: sh
      run: |
        echo "hello ${{ inputs.who }}" > marker.txt
        echo "greeting=hi ${{ inputs.who }}" >> "$GITHUB_OUTPUT"
        echo "FROM_ACTION=yes" >> "$GITHUB_ENV"
    - shell: sh
      run: echo "second part sees $FROM_ACTION" >> marker.txt
    - if: failure()
      shell: sh
      run: echo "must not run" >> marker.txt
`

// A local composite action runs from the workspace: inputs (default and
// with:), step outputs mapped to the action's outputs, and GITHUB_ENV
// reaching both its later parts and the job's later steps (#20).
func TestRunEntrypoint_LocalCompositeAction(t *testing.T) {
	shim, ws, stderr, ok := runLocalManifest(t,
		map[string]string{".github/actions/hello": helloComposite},
		[]types.ManifestStep{
			{ID: "hello", Name: "hello", LocalAction: ".github/actions/hello", With: map[string]string{"Who": "drawbar"}},
			{ID: "after", Name: "after", Command: `echo "job sees $FROM_ACTION" >> marker.txt`},
			{ID: "hello-post", Name: "Post hello", Stage: types.StagePost, Group: "hello", If: "always()", LocalAction: ".github/actions/hello"},
		})
	require.True(t, ok, stderr)

	marker, err := os.ReadFile(filepath.Join(ws, "marker.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hello drawbar\nsecond part sees yes\njob sees yes\n", string(marker))

	var results map[string]StepResult
	data, err := os.ReadFile(filepath.Join(shim, "results.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &results))
	assert.Equal(t, "hi drawbar", results["hello"].Outputs["greeting"])

	parts, _ := filepath.Glob(filepath.Join(shim, "part-*"))
	assert.Empty(t, parts, "composite part files are cleaned up")
}

// A failing part fails the step, and later parts with the default if: are
// skipped.
func TestRunEntrypoint_LocalCompositeFailure(t *testing.T) {
	_, ws, _, ok := runLocalManifest(t,
		map[string]string{"act": `
runs:
  using: composite
  steps:
    - shell: sh
      run: exit 3
    - shell: sh
      run: echo ran > after.txt
`},
		[]types.ManifestStep{{ID: "s", Name: "s", LocalAction: "act"}})
	assert.False(t, ok)
	_, err := os.Stat(filepath.Join(ws, "after.txt"))
	assert.True(t, os.IsNotExist(err))
}

// The failures that must not pass silently: no checkout (no action.yml), a
// container action, and a remote action nested in a local one.
func TestRunEntrypoint_LocalActionRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		yml  string
		want string
	}{
		"missing":   {"", "no action.yml or action.yaml"},
		"docker":    {"runs:\n  using: docker\n  image: Dockerfile\n", "does not support Docker container actions"},
		"remote":    {"runs:\n  using: composite\n  steps:\n    - uses: actions/checkout@v4\n", "can only use other local actions"},
		"recursive": {"runs:\n  using: composite\n  steps:\n    - uses: ./act\n", "nested more than"},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{}
			if tc.yml != "" {
				files["act"] = tc.yml
			}
			_, _, stderr, ok := runLocalManifest(t, files, []types.ManifestStep{
				{ID: "s", Name: "s", Group: "s", LocalAction: "act"},
				{ID: "s-post", Name: "Post s", Stage: types.StagePost, Group: "s", If: "always()", LocalAction: "act"},
			})
			assert.False(t, ok)
			assert.Equal(t, 1, strings.Count(stderr, tc.want), "reported once, not again by the post step:\n%s", stderr)
		})
	}
}

// A node action runs its main with INPUT_* from the workspace copy, and
// its post in the post spec.
func TestRunEntrypoint_LocalNodeAction(t *testing.T) {
	var calls []*exec.Cmd
	orig := runCommand
	runCommand = func(cmd *exec.Cmd) error { calls = append(calls, cmd); return nil }
	defer func() { runCommand = orig }()

	_, ws, stderr, ok := runLocalManifest(t,
		map[string]string{"js": "inputs:\n  my input:\n    default: d\nruns:\n  using: node20\n  main: dist/main.js\n  post: dist/post.js\n"},
		[]types.ManifestStep{
			{ID: "s", Name: "s", Group: "s", LocalAction: "js", With: map[string]string{"other": "o"}},
			{ID: "s-post", Name: "Post s", Stage: types.StagePost, Group: "s", If: "always()", LocalAction: "js"},
		})
	require.True(t, ok, stderr)
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"node", filepath.Join(ws, "js/dist/main.js")}, calls[0].Args)
	env := envSliceToMap(calls[0].Env)
	assert.Equal(t, "d", env["INPUT_MY_INPUT"])
	assert.Equal(t, "o", env["INPUT_OTHER"])
	assert.Equal(t, filepath.Join(ws, "js"), env["GITHUB_ACTION_PATH"])
	assert.Equal(t, []string{"node", filepath.Join(ws, "js/dist/post.js")}, calls[1].Args)
}

// Without a scheduled post spec (a local action nested in a composite), a
// post: script fails the step rather than never running.
func TestRunEntrypoint_LocalNodePostUnscheduled(t *testing.T) {
	orig := runCommand
	runCommand = func(cmd *exec.Cmd) error { return nil }
	defer func() { runCommand = orig }()

	_, _, stderr, ok := runLocalManifest(t,
		map[string]string{"js": "runs:\n  using: node20\n  main: main.js\n  post: post.js\n"},
		[]types.ManifestStep{{ID: "s", Name: "s", Group: "s", LocalAction: "js"}})
	assert.False(t, ok)
	assert.True(t, strings.Contains(stderr, "post: script"), stderr)
}

// A local composite's unnamed parts are logged under GitHub's fallback
// names, never an empty one; a manifest step without a name is logged by
// its number alone (#25).
func TestRunEntrypoint_UnnamedPartsAndSteps(t *testing.T) {
	_, _, stderr, ok := runLocalManifest(t,
		map[string]string{"act": `
runs:
  using: composite
  steps:
    - if: failure()
      shell: sh
      run: |

        echo skipped ${{ inputs.x }}
        echo more
    - id: later
      if: failure()
      shell: sh
      run: "  "
`},
		[]types.ManifestStep{
			{ID: "s", Name: "Run ./act", LocalAction: "act"},
			{ID: "t", If: "false", Command: "true"},
		})
	require.True(t, ok, stderr)
	assert.Contains(t, stderr, "./act: step Run echo skipped ${{ inputs.x }} skipped")
	assert.Contains(t, stderr, "./act: step later skipped")
	assert.Contains(t, stderr, "Step 1 skipped (condition: false)")
	assert.NotContains(t, stderr, "()")
}
