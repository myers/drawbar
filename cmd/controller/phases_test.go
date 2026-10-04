package main

import (
	"fmt"
	"strings"
	"testing"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"github.com/myers/drawbar/pkg/actions"
	"github.com/myers/drawbar/pkg/types"
	"github.com/myers/drawbar/pkg/workflow"
	"github.com/nektos/act/pkg/jobparser"
	"github.com/nektos/act/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func reports(specs []types.StepSpec) []int {
	var out []int
	for _, s := range specs {
		out = append(out, *s.Report)
	}
	return out
}

// zarn's shape: a run step, actions/checkout (main + post), another run
// step, plus an action with pre and post and a two-part composite.
func TestOrderStepPhases_PreFirstPostLastReversed(t *testing.T) {
	steps := []workflowStep{
		{ID: "step-0", Specs: []types.StepSpec{{Name: "install"}}},
		{ID: "step-1", If: "success()", Specs: []types.StepSpec{
			{Name: "actions/checkout@v4"},
			{Name: "Post actions/checkout@v4", Stage: types.StagePost, If: "always()"},
		}},
		{ID: "prep", Specs: []types.StepSpec{
			{Name: "Pre prep", Stage: types.StagePre, If: "always()"},
			{Name: "prep"},
			{Name: "Post prep", Stage: types.StagePost, If: "always()"},
		}},
		{ID: "step-3", Specs: []types.StepSpec{{Name: "part a"}, {Name: "part b"}}},
		{ID: "step-4", Specs: nil}, // expanded to nothing
		{ID: "step-5", Specs: []types.StepSpec{{Name: "test"}}},
	}

	ordered := orderStepPhases(steps)

	var names, ids, groups []string
	var partial []bool
	for _, s := range ordered {
		names = append(names, s.Name)
		ids = append(ids, s.ID)
		groups = append(groups, s.Group)
		partial = append(partial, s.Partial)
	}
	assert.Equal(t, []string{
		"Pre prep",
		"install", "actions/checkout@v4", "prep", "part a", "part b", "test",
		"Post prep", "Post actions/checkout@v4",
	}, names)
	assert.Equal(t, []string{
		"prep-pre",
		"step-0", "step-1", "prep", "step-3", "step-3-1", "step-5",
		"prep-post", "step-1-post",
	}, ids)
	assert.Equal(t, []string{
		"prep",
		"step-0", "step-1", "prep", "step-3", "step-3", "step-5",
		"prep", "step-1",
	}, groups)
	// Main specs report against their workflow step's index, so the empty
	// step-4 still holds index 4; pre and post report against none.
	assert.Equal(t, []int{-1, 0, 1, 2, 3, 3, 5, -1, -1}, reports(ordered))
	// Only "part a" has another part of its step after it.
	assert.Equal(t, []bool{false, false, false, false, true, false, false, false, false}, partial)
}

func TestOrderStepPhases_Conditions(t *testing.T) {
	steps := []workflowStep{
		{ID: "a", If: "github.ref == 'refs/heads/main'", Specs: []types.StepSpec{
			{Name: "Pre a", Stage: types.StagePre, If: "always()"},
			{Name: "a"},
			{Name: "a part 2"},
			{Name: "Post a", Stage: types.StagePost, If: "success()"},
		}},
		{ID: "b", Specs: []types.StepSpec{
			{Name: "Pre b", Stage: types.StagePre, If: "always()"},
			{Name: "b", If: "ignored"},
		}},
	}

	ordered := orderStepPhases(steps)

	byName := map[string]string{}
	for _, s := range ordered {
		byName[s.Name] = s.If
	}
	// The step's if: gates its pre and its first main spec; later parts
	// follow the leader; post keeps its action's post-if.
	assert.Equal(t, "github.ref == 'refs/heads/main'", byName["Pre a"])
	assert.Equal(t, "github.ref == 'refs/heads/main'", byName["a"])
	assert.Equal(t, "", byName["a part 2"])
	assert.Equal(t, "success()", byName["Post a"])
	assert.Equal(t, "always()", byName["Pre b"])
	assert.Equal(t, "", byName["b"])
}

// fakeActions stands in for the action cache: a node action with pre and
// post, a main-only node action, and a two-step composite.
func fakeActions(ref *actions.ActionRef) (*actions.ActionMeta, error) {
	runs := map[string]model.ActionRuns{
		"test/prepost": {Using: model.ActionRunsUsingNode20, Pre: "pre.js", Main: "main.js", Post: "post.js", PostIf: "always()"},
		"test/plain":   {Using: model.ActionRunsUsingNode20, Main: "main.js"},
		"test/composite": {Using: model.ActionRunsUsingComposite, Steps: []model.Step{
			{Name: "one", Run: "echo one"}, {Name: "two", Run: "echo two"},
		}},
	}
	r, ok := runs[ref.Org+"/"+ref.Repo]
	if !ok {
		return nil, fmt.Errorf("no fake action %s", ref.String())
	}
	return &actions.ActionMeta{Ref: ref, Dir: ref.ActionDir(), Action: &model.Action{Runs: r}}, nil
}

// Gitea numbers a task's steps from jobparser's view of the job payload
// (models/actions/task.go: one ActionTaskStep per workflowJob.Steps entry,
// Index = position). drawbar must report every step under that same index,
// whatever the step expands to, or Gitea shows one step's result under
// another's name.
func TestReportIndicesMatchGiteaSteps(t *testing.T) {
	content := []byte(`
name: fixture
on: push
jobs:
  build:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        os: [a, b]
    steps:
      - uses: test/prepost@v1
      - name: plain run
        run: echo hi
      - uses: test/composite@v1
      - id: gated
        if: ${{ false }}
        run: echo never
      - uses: ./local-action
      - uses: test/plain@v1
        with:
          x: y
      - run: echo last
  other:
    runs-on: ubuntu-latest
    steps:
      - run: echo only
`)
	singles, err := jobparser.Parse(content)
	require.NoError(t, err)
	require.Len(t, singles, 3, "build x2 (matrix) + other")

	for _, sw := range singles {
		payload, err := sw.Marshal()
		require.NoError(t, err)
		// Gitea's side: re-parse the payload, as ActionRunJob.ParseJob does.
		reparsed, err := jobparser.Parse(payload)
		require.NoError(t, err)
		jobID, giteaJob := reparsed[0].Job()

		t.Run(jobID, func(t *testing.T) {
			parsed, err := workflow.ParseTask(&runnerv1.Task{WorkflowPayload: payload})
			require.NoError(t, err)
			require.Len(t, parsed.Steps, len(giteaJob.Steps), "drawbar and Gitea count steps alike")
			for i := range giteaJob.Steps {
				assert.Equal(t, giteaJob.Steps[i].String(), parsed.Steps[i].String(), "step %d", i)
			}

			ws, _, err := expandWorkflowSteps(parsed.Steps, model.RunDefaults{}, fakeActions, nil)
			require.NoError(t, err)
			ordered := orderStepPhases(ws)

			// Every main spec reports under its own workflow step's index,
			// and every step that runs anything is reported exactly once
			// as finished (its last, non-Partial main spec).
			finished := map[int]int{}
			for _, s := range ordered {
				require.NotNil(t, s.Report, "spec %q", s.Name)
				if s.Stage != types.StageMain {
					assert.Equal(t, -1, *s.Report, "pre/post spec %q", s.Name)
					continue
				}
				require.GreaterOrEqual(t, *s.Report, 0)
				require.Less(t, *s.Report, len(giteaJob.Steps))
				assert.Equal(t, ws[*s.Report].ID, s.Group, "spec %q reports under its own step", s.Name)
				if !s.Partial {
					finished[*s.Report]++
				}
			}
			for i, w := range ws {
				if len(w.Specs) == 0 {
					continue
				}
				assert.Equal(t, 1, finished[i], "step %d (%s) finishes once", i, giteaJob.Steps[i].String())
			}
		})
	}
}

// A container step fails the whole expansion, so the job fails instead of
// passing a step that never ran (#16): uses: docker://, a runs.using: docker
// action, and a docker:// step nested in a composite action.
func TestExpandWorkflowSteps_RefusesContainerSteps(t *testing.T) {
	load := func(ref *actions.ActionRef) (*actions.ActionMeta, error) {
		if ref.Org+"/"+ref.Repo == "test/container" {
			return &actions.ActionMeta{Ref: ref, Dir: ref.ActionDir(), Action: &model.Action{Runs: model.ActionRuns{
				Using: model.ActionRunsUsingDocker, Image: "docker://scanner:1",
			}}}, nil
		}
		return fakeActions(ref)
	}
	for _, uses := range []string{"docker://alpine:3", "test/container@v1"} {
		steps := []*model.Step{{Run: "echo before"}, {Uses: uses}}
		_, _, err := expandWorkflowSteps(steps, model.RunDefaults{}, load, nil)
		require.Error(t, err, uses)
		assert.Contains(t, err.Error(), "does not support Docker container actions", uses)
	}
}

// A local action is neither skipped nor loaded by the controller: it
// becomes a main spec and a post spec the entrypoint resolves from the
// workspace (#20). An unparseable reference fails the job.
func TestExpandWorkflowSteps_LocalAction(t *testing.T) {
	steps := []*model.Step{
		{Uses: "actions/checkout@v4"},
		{Uses: "./.github/actions/hello", With: map[string]string{"who": "${{ github.sha }}"}},
	}
	ws, toFetch, err := expandWorkflowSteps(steps, model.RunDefaults{}, fakeCheckout, nil)
	require.NoError(t, err)
	require.Len(t, toFetch, 1, "only the remote action is fetched")
	require.Len(t, ws[1].Specs, 2)
	main, post := ws[1].Specs[0], ws[1].Specs[1]
	assert.Equal(t, ".github/actions/hello", main.LocalAction)
	assert.Equal(t, "${{ github.sha }}", main.With["who"], "with: stays raw for the entrypoint (#21)")
	assert.Equal(t, types.StageMain, main.Stage)
	assert.Equal(t, types.StagePost, post.Stage)
	assert.Equal(t, ".github/actions/hello", post.LocalAction)

	ordered := orderStepPhases(ws)
	assert.Equal(t, ".github/actions/hello", ordered[len(ordered)-2].LocalAction, "local post runs before checkout's post")

	for _, uses := range []string{"./../outside", "not-a-ref"} {
		_, _, err := expandWorkflowSteps([]*model.Step{{Uses: uses}}, model.RunDefaults{}, fakeCheckout, nil)
		assert.Error(t, err, uses)
	}
}

func fakeCheckout(ref *actions.ActionRef) (*actions.ActionMeta, error) {
	return &actions.ActionMeta{Ref: ref, Dir: ref.ActionDir(), Action: &model.Action{Runs: model.ActionRuns{
		Using: model.ActionRunsUsingNode20, Main: "main.js", Post: "post.js",
	}}}, nil
}

// Scripts, env: and with: reach the manifest with their expressions raw,
// for the entrypoint to evaluate as each step runs: evaluated here, a
// steps.* or GITHUB_ENV value is always empty (#21). A composite's frame is
// used by its workflow step's ID.
func TestExpandWorkflowSteps_ExpressionsStayRaw(t *testing.T) {
	wf, err := model.ReadWorkflow(strings.NewReader(`
on: push
jobs:
  j:
    runs-on: x
    steps:
      - id: a
        run: echo "x=1" >> "$GITHUB_OUTPUT"
      - run: echo ${{ steps.a.outputs.x }} ${{ github.sha }}
        env:
          V: ${{ steps.a.outputs.x }}
      - id: comp
        uses: test/composite@v1
        with:
          who: ${{ env.FOO }}
`))
	require.NoError(t, err)
	ws, _, err := expandWorkflowSteps(wf.GetJob("j").Steps, model.RunDefaults{}, fakeActions, nil)
	require.NoError(t, err)
	run := ws[1].Specs[0]
	assert.Equal(t, "echo ${{ steps.a.outputs.x }} ${{ github.sha }}", run.Script)
	assert.Equal(t, map[string]string{"V": "${{ steps.a.outputs.x }}"}, run.Env)

	require.Len(t, ws[2].Specs, 2)
	f := ws[2].Specs[0].Frame
	require.NotNil(t, f)
	assert.Equal(t, "comp", f.StepID)
	assert.Equal(t, "${{ env.FOO }}", f.Inputs["who"])
}

// defaults.run reach a workflow's run: steps, the step's own shell: and
// working-directory: winning; a remote composite's run: parts keep their
// own and never see the defaults (#23).
func TestExpandWorkflowSteps_RunDefaults(t *testing.T) {
	wf, err := model.ReadWorkflow(strings.NewReader(`
on: push
jobs:
  j:
    runs-on: x
    steps:
      - run: pwd
      - run: pwd
        shell: python
        working-directory: other/${{ github.sha }}
      - uses: test/composite@v1
`))
	require.NoError(t, err)
	load := func(ref *actions.ActionRef) (*actions.ActionMeta, error) {
		return &actions.ActionMeta{Ref: ref, Dir: ref.ActionDir(), Action: &model.Action{Runs: model.ActionRuns{
			Using: model.ActionRunsUsingComposite,
			Steps: []model.Step{
				{Run: "echo a", Shell: "sh", WorkingDirectory: "${{ inputs.dir }}"},
				{Run: "echo b"},
			},
		}}}, nil
	}
	ws, _, err := expandWorkflowSteps(wf.GetJob("j").Steps, model.RunDefaults{Shell: "bash", WorkingDirectory: "sub"}, load, nil)
	require.NoError(t, err)
	assert.Equal(t, "bash", ws[0].Specs[0].Shell)
	assert.Equal(t, "sub", ws[0].Specs[0].WorkingDirectory)
	assert.Equal(t, "python", ws[1].Specs[0].Shell)
	assert.Equal(t, "other/${{ github.sha }}", ws[1].Specs[0].WorkingDirectory, "raw, for the entrypoint")
	require.Len(t, ws[2].Specs, 2)
	assert.Equal(t, "sh", ws[2].Specs[0].Shell)
	assert.Equal(t, "${{ inputs.dir }}", ws[2].Specs[0].WorkingDirectory)
	assert.Equal(t, "", ws[2].Specs[1].Shell, "a composite part doesn't take defaults.run")
	assert.Equal(t, "", ws[2].Specs[1].WorkingDirectory)
}

// Every spec is shown under a name: a step's name:, else GitHub's
// fallback from its uses:, run: or id:, with its pre and post stages as
// "Pre <name>" and "Post <name>" (#25).
func TestExpandWorkflowSteps_DisplayNames(t *testing.T) {
	wf, err := model.ReadWorkflow(strings.NewReader(`
on: push
jobs:
  j:
    runs-on: x
    steps:
      - uses: test/prepost@v1
      - name: Plain
        uses: test/plain@v1
      - run: |

          echo ${{ secrets.X }} first
          echo second
      - uses: ./.github/actions/hello
      - name: Hello
        uses: ./.github/actions/hello
      - uses: test/composite@v1
`))
	require.NoError(t, err)
	ws, _, err := expandWorkflowSteps(wf.GetJob("j").Steps, model.RunDefaults{}, fakeActions, nil)
	require.NoError(t, err)
	var names []string
	for _, spec := range orderStepPhases(ws) {
		names = append(names, spec.Name)
	}
	assert.Equal(t, []string{
		"Pre Run test/prepost@v1",
		"Run test/prepost@v1",
		"Plain",
		"Run echo ${{ secrets.X }} first",
		"Run ./.github/actions/hello",
		"Hello",
		"one", "two",
		"Post Hello",
		"Post Run ./.github/actions/hello",
		"Post Run test/prepost@v1",
	}, names)
}

// A name: with expressions is marked for the entrypoint to evaluate, on
// every spec it names: an action's stages and a remote composite's parts
// by their own name:. A derived name is not (#35).
func TestExpandWorkflowSteps_NameExpr(t *testing.T) {
	wf, err := model.ReadWorkflow(strings.NewReader(`
on: push
jobs:
  j:
    runs-on: x
    steps:
      - name: Build for ${{ matrix.os }}
        run: make
      - run: echo ${{ matrix.os }}
      - name: Pre ${{ matrix.os }}
        uses: test/prepost@v1
      - name: Local ${{ matrix.os }}
        uses: ./.github/actions/hello
      - name: Comp ${{ matrix.os }}
        uses: test/composite@v1
`))
	require.NoError(t, err)
	ws, _, err := expandWorkflowSteps(wf.GetJob("j").Steps, model.RunDefaults{}, fakeActions, nil)
	require.NoError(t, err)
	got := map[string]bool{}
	for _, spec := range orderStepPhases(ws) {
		got[spec.Name] = spec.NameExpr
	}
	assert.Equal(t, map[string]bool{
		"Build for ${{ matrix.os }}":  true,
		"Run echo ${{ matrix.os }}":   false,
		"Pre Pre ${{ matrix.os }}":    true,
		"Pre ${{ matrix.os }}":        true,
		"Post Pre ${{ matrix.os }}":   true,
		"Local ${{ matrix.os }}":      true,
		"Post Local ${{ matrix.os }}": true,
		"one":                         false,
		"two":                         false,
	}, got)
}
