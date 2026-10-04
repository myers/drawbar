package actions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myers/drawbar/pkg/types"
	"github.com/nektos/act/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- validatePath ---

func TestValidatePath(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{"empty", "", false},
		{"simple", "dist/index.js", false},
		{"nested", "src/main/index.js", false},
		{"dotslash", "./index.js", false},
		{"traversal", "../index.js", true},
		{"mid_traversal", "foo/../bar", true},
		{"double_traversal", "../../etc/passwd", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validatePath("test", tt.value)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// --- NewActionCache ---

func TestNewActionCache(t *testing.T) {
	t.Run("explicit_dir", func(t *testing.T) {
		c := NewActionCache("/my/cache")
		assert.Equal(t, "/my/cache", c.Dir())
	})
	t.Run("empty_fallback", func(t *testing.T) {
		c := NewActionCache("")
		assert.Equal(t, os.TempDir(), c.Dir())
	})
}

// --- readActionYml ---

func TestReadActionYml(t *testing.T) {
	t.Run("action_yml", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "action.yml"), `
name: test
runs:
  using: node20
  main: index.js
`)
		action, err := readActionYml(dir)
		require.NoError(t, err)
		assert.Equal(t, "test", action.Name)
		assert.Equal(t, model.ActionRunsUsing("node20"), action.Runs.Using)
	})

	t.Run("action_yaml", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "action.yaml"), `
name: yaml-test
runs:
  using: composite
  steps: []
`)
		action, err := readActionYml(dir)
		require.NoError(t, err)
		assert.Equal(t, "yaml-test", action.Name)
	})

	t.Run("missing", func(t *testing.T) {
		dir := t.TempDir()
		_, err := readActionYml(dir)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "no action.yml or action.yaml")
	})
}

// --- buildActionEnv ---

func TestBuildActionEnv(t *testing.T) {
	meta := &ActionMeta{
		Ref: &ActionRef{Org: "actions", Repo: "cache", Ref: "v4"},
		Dir: "actions-cache-v4",
		Action: &model.Action{
			Inputs: map[string]model.Input{
				"path":       {Default: "."},
				"my-key":     {Default: "default-key"},
				"no-default": {},
			},
			Runs: model.ActionRuns{
				Env: map[string]string{"ACTION_ENV": "from-action"},
			},
		},
	}

	stepWith := map[string]string{"path": "/workspace/src"}
	stepEnv := map[string]string{"MY_VAR": "hello"}

	env := buildActionEnv(meta, stepWith, stepEnv)

	// Step env is included.
	assert.Equal(t, "hello", env["MY_VAR"])
	// Action runs.env is included.
	assert.Equal(t, "from-action", env["ACTION_ENV"])
	// Input defaults set as INPUT_ vars, hyphens preserved (matches GitHub Actions behavior).
	assert.Equal(t, "default-key", env["INPUT_MY-KEY"])
	// stepWith overrides input defaults.
	assert.Equal(t, "/workspace/src", env["INPUT_PATH"])
	// Inputs without defaults are not set.
	_, hasNoDefault := env["INPUT_NO-DEFAULT"]
	assert.False(t, hasNoDefault)
	// GITHUB_ACTION_PATH is set.
	assert.Equal(t, "/actions/actions-cache-v4", env["GITHUB_ACTION_PATH"])
}

// --- ToStepSpecs ---

func testMeta(runs model.ActionRuns) *ActionMeta {
	return &ActionMeta{
		Ref:    &ActionRef{Org: "test", Repo: "action", Ref: "v1"},
		Dir:    "test-action-v1",
		Action: &model.Action{Runs: runs},
	}
}

func TestToStepSpecs_Node_MainOnly(t *testing.T) {
	m := testMeta(model.ActionRuns{
		Using: model.ActionRunsUsingNode20,
		Main:  "dist/index.js",
	})
	specs, err := m.ToStepSpecs(nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, specs, 1)
	// Node actions use direct exec (Args) to preserve hyphenated env var names.
	require.Len(t, specs[0].Args, 2)
	assert.Equal(t, "node", specs[0].Args[0])
	assert.Contains(t, specs[0].Args[1], "/actions/test-action-v1/dist/index.js")
}

func TestToStepSpecs_Node_PreMainPost(t *testing.T) {
	m := testMeta(model.ActionRuns{
		Using: model.ActionRunsUsingNode20,
		Pre:   "setup.js",
		Main:  "index.js",
		Post:  "cleanup.js",
	})
	specs, err := m.ToStepSpecs(nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, specs, 3)
	assert.Contains(t, specs[0].Name, "Pre")
	assert.Contains(t, specs[0].Args[1], "setup.js")
	assert.Contains(t, specs[1].Args[1], "index.js")
	assert.Contains(t, specs[2].Name, "Post")
	assert.Contains(t, specs[2].Args[1], "cleanup.js")
	assert.Equal(t, []string{types.StagePre, types.StageMain, types.StagePost},
		[]string{specs[0].Stage, specs[1].Stage, specs[2].Stage})
	assert.Equal(t, "always()", specs[2].If, "post-if defaults to always()")
}

func TestToStepSpecs_Node_NoMain(t *testing.T) {
	m := testMeta(model.ActionRuns{
		Using: model.ActionRunsUsingNode20,
		Main:  "",
	})
	_, err := m.ToStepSpecs(nil, nil, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no main entry point")
}

// A container action must fail the job, never become an empty step that
// passes without running (#16).
func TestToStepSpecs_Docker_Refused(t *testing.T) {
	for _, runs := range []model.ActionRuns{
		{Using: model.ActionRunsUsingDocker, Image: "docker://alpine:3.18"},
		{Using: model.ActionRunsUsingDocker, Image: "Dockerfile"},
		{Using: model.ActionRunsUsingDocker, Image: "docker://myimage:latest", Entrypoint: "/entrypoint.sh", Args: []string{"--flag"}},
	} {
		specs, err := testMeta(runs).ToStepSpecs(nil, nil, nil)
		require.Error(t, err, runs.Image)
		assert.Contains(t, err.Error(), "does not support Docker container actions")
		assert.Empty(t, specs)
	}
}

func TestToStepSpecs_Go(t *testing.T) {
	m := testMeta(model.ActionRuns{Using: model.ActionRunsUsingGo})
	specs, err := m.ToStepSpecs(nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, specs, 1)
	assert.Contains(t, specs[0].Script, "go run .")
}

func TestToStepSpecs_Unsupported(t *testing.T) {
	m := testMeta(model.ActionRuns{Using: "unknown"})
	_, err := m.ToStepSpecs(nil, nil, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported action type")
}

// A composite's parts share one frame: the using step's env:, the inputs
// (with: over defaults, keyed lower case) and the outputs:, all raw for the
// entrypoint to evaluate in the composite's scope, as are each part's id
// and if: (#21).
func TestToStepSpecs_Composite(t *testing.T) {
	action, err := ReadAction(strings.NewReader(`
name: c
inputs:
  Who:
    default: world
  loud:
    default: "no"
outputs:
  x:
    value: ${{ steps.greet.outputs.x }}
runs:
  using: composite
  steps:
    - id: greet
      name: Greet
      run: echo hello ${{ inputs.who }}
      env:
        PART: ${{ inputs.who }}
    - name: Farewell
      if: inputs.loud == 'yes'
      run: echo ${{ steps.greet.outputs.x }}
`))
	require.NoError(t, err)
	m := &ActionMeta{Ref: &ActionRef{Org: "o", Repo: "c", Ref: "v1"}, Dir: "o-c-v1", Action: action}
	stepEnv := map[string]string{"FOO": "${{ steps.prev.outputs.y }}"}
	specs, err := m.ToStepSpecs(map[string]string{"LOUD": "${{ env.L }}"}, stepEnv, nil)
	require.NoError(t, err)
	require.Len(t, specs, 2)
	assert.Equal(t, "Greet", specs[0].Name)
	assert.Equal(t, "echo hello ${{ inputs.who }}", specs[0].Script)
	assert.Equal(t, map[string]string{"PART": "${{ inputs.who }}"}, specs[0].Env, "the step's env: is on the frame, not the part")
	assert.Equal(t, "greet", specs[0].FrameStepID)
	assert.Equal(t, "__1", specs[1].FrameStepID)
	assert.Equal(t, "inputs.loud == 'yes'", specs[1].PartIf)

	f := specs[0].Frame
	require.NotNil(t, f)
	assert.Same(t, f, specs[1].Frame)
	assert.Nil(t, f.Parent)
	assert.Equal(t, stepEnv, f.Env)
	assert.Equal(t, map[string]string{"who": "world", "loud": "${{ env.L }}"}, f.Inputs)
	assert.Equal(t, map[string]string{"x": "${{ steps.greet.outputs.x }}"}, f.Outputs)
}

// --- actionPath ---

func TestActionPath(t *testing.T) {
	t.Run("no_subpath", func(t *testing.T) {
		m := &ActionMeta{Ref: &ActionRef{}, Dir: "actions-cache-v4"}
		assert.Equal(t, "actions-cache-v4", m.actionPath())
	})
	t.Run("with_subpath", func(t *testing.T) {
		m := &ActionMeta{Ref: &ActionRef{Path: "sub/dir"}, Dir: "my-action-v1"}
		assert.Equal(t, "my-action-v1/sub/dir", m.actionPath())
	})
}

// --- magic actions (e.g. drawbar/cache) ---

func TestLoadAction_MagicAction_NoClone(t *testing.T) {
	// Use a cache rooted at a non-existent path; if LoadAction tried to clone
	// it would either create the dir or error. Magic short-circuit must avoid both.
	cache := NewActionCache("/nonexistent/should/never/be/created")
	ref := &ActionRef{Org: "drawbar", Repo: "cache", Ref: "v1"}

	meta, err := cache.LoadAction(ref, "https://github.com", "")
	require.NoError(t, err)
	require.NotNil(t, meta)
	assert.True(t, meta.Magic)
	assert.Equal(t, ref, meta.Ref)
	assert.Equal(t, ref.ActionDir(), meta.Dir)

	// Cache dir must not have been created.
	_, statErr := os.Stat("/nonexistent/should/never/be/created")
	assert.True(t, os.IsNotExist(statErr))
}

func TestLoadAction_MagicAction_AnyVersion(t *testing.T) {
	cache := NewActionCache(t.TempDir())
	for _, version := range []string{"v1", "v2", "main", "abc123"} {
		t.Run(version, func(t *testing.T) {
			ref := &ActionRef{Org: "drawbar", Repo: "cache", Ref: version}
			meta, err := cache.LoadAction(ref, "https://github.com", "")
			require.NoError(t, err)
			assert.True(t, meta.Magic)
		})
	}
}

func TestToStepSpecs_Magic_EmitsNoopStepWithInputEnv(t *testing.T) {
	ref := &ActionRef{Org: "drawbar", Repo: "cache", Ref: "v1"}
	meta := loadMagicAction(ref)

	stepWith := map[string]string{
		"key":          "rust-abc123",
		"path":         "target\n~/.cargo",
		"restore-keys": "rust-\n",
	}
	specs, err := meta.ToStepSpecs(stepWith, nil, nil)
	require.NoError(t, err)
	require.Len(t, specs, 1)

	spec := specs[0]
	assert.Equal(t, "drawbar/cache@v1", spec.Name)
	assert.Equal(t, ":", spec.Script)
	assert.Equal(t, "sh", spec.Shell)
	// extractCacheInfo (cmd/controller/main.go) reads these env vars.
	assert.Equal(t, "rust-abc123", spec.Env["INPUT_KEY"])
	assert.Equal(t, "target\n~/.cargo", spec.Env["INPUT_PATH"])
	assert.Equal(t, "rust-\n", spec.Env["INPUT_RESTORE-KEYS"])
}

// helpers

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func TestToStepSpecs_CompositeRefusesNestedContainerStep(t *testing.T) {
	m := testMeta(model.ActionRuns{
		Using: model.ActionRunsUsingComposite,
		Steps: []model.Step{{Run: "echo hi"}, {Uses: "docker://alpine:3"}},
	})
	_, err := m.ToStepSpecs(nil, nil, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not support Docker container actions")
}

// A local action nested in a composite resolves against the job's
// workspace in the pod, so it becomes a LocalAction spec (#20).
func TestToStepSpecs_CompositeNestedLocalAction(t *testing.T) {
	m := testMeta(model.ActionRuns{
		Using: model.ActionRunsUsingComposite,
		Steps: []model.Step{{Run: "echo hi"}, {Uses: "./.github/actions/hello", With: map[string]string{"who": "x"}}},
	})
	specs, err := m.ToStepSpecs(nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, specs, 2)
	assert.Equal(t, ".github/actions/hello", specs[1].LocalAction)
	assert.Equal(t, "x", specs[1].With["who"])
}

func TestLocalActionPath(t *testing.T) {
	for uses, want := range map[string]string{
		"./.github/actions/hello": ".github/actions/hello",
		"./":                      ".",
		"./a/../b":                "b",
	} {
		dir, ok, err := LocalActionPath(uses)
		require.NoError(t, err, uses)
		assert.True(t, ok, uses)
		assert.Equal(t, want, dir, uses)
	}
	_, ok, err := LocalActionPath("./../elsewhere")
	assert.True(t, ok)
	assert.Error(t, err)
	_, ok, _ = LocalActionPath("actions/checkout@v4")
	assert.False(t, ok)
}

// A composite's unnamed parts get GitHub's fallback names, never an empty
// one (#25).
func TestToStepSpecs_CompositeUnnamedParts(t *testing.T) {
	action, err := ReadAction(strings.NewReader(`
runs:
  using: composite
  steps:
    - shell: sh
      run: |

        echo first ${{ inputs.x }}
        echo second
    - id: prep
      shell: sh
      run: "  "
    - uses: ./.github/actions/hello
    - name: Named
      shell: sh
      run: echo named
`))
	require.NoError(t, err)
	m := &ActionMeta{Ref: &ActionRef{Org: "o", Repo: "c", Ref: "v1"}, Dir: "o-c-v1", Action: action}
	specs, err := m.ToStepSpecs(nil, nil, nil)
	require.NoError(t, err)
	var names []string
	for _, s := range specs {
		names = append(names, s.Name)
	}
	assert.Equal(t, []string{
		"Run echo first ${{ inputs.x }}",
		"prep",
		"Run ./.github/actions/hello",
		"Named",
	}, names)
}

// A composite part's name: with expressions is marked for the entrypoint to
// evaluate in the composite's scope; a derived name is not (#35).
func TestToStepSpecs_CompositePartNameExpr(t *testing.T) {
	action, err := ReadAction(strings.NewReader(`
runs:
  using: composite
  steps:
    - name: Part for ${{ inputs.x }}
      shell: sh
      run: echo one
    - shell: sh
      run: echo ${{ inputs.x }}
    - name: Local ${{ inputs.x }}
      uses: ./.github/actions/hello
`))
	require.NoError(t, err)
	m := &ActionMeta{Ref: &ActionRef{Org: "o", Repo: "c", Ref: "v1"}, Dir: "o-c-v1", Action: action}
	specs, err := m.ToStepSpecs(nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, specs, 3)
	assert.True(t, specs[0].NameExpr)
	assert.False(t, specs[1].NameExpr)
	assert.True(t, specs[2].NameExpr)
	assert.NotNil(t, specs[0].Frame)
}
