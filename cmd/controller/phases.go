package main

import (
	"fmt"
	"strings"

	"github.com/myers/drawbar/pkg/actions"
	"github.com/myers/drawbar/pkg/types"
	"github.com/nektos/act/pkg/model"
)

// workflowStep is one step of the workflow file after action expansion.
type workflowStep struct {
	ID    string // the step's id:, or the auto ID step-<index>
	If    string // the step's raw if: expression
	Specs []types.StepSpec
}

// actionLoader loads a uses: action; the controller passes the action cache.
type actionLoader func(ref *actions.ActionRef) (*actions.ActionMeta, error)

// expandWorkflowSteps expands each workflow step into the specs that run it:
// one for a run: step, one per stage (and per composite part) for a uses:
// step. It returns exactly one workflowStep per workflow step, in order, even
// for a step that expands to nothing, because a workflowStep's position is
// the forge's step index. It also returns every action to fetch, nested ones
// included.
//
// A run: step's shell: and working-directory: default to defaults.run, the
// job's over the workflow's (#23); an action's parts never take them.
func expandWorkflowSteps(steps []*model.Step, defaults model.RunDefaults, load actionLoader, ectx *actions.ExpandCtx) ([]workflowStep, []*actions.ActionMeta, error) {
	var toFetch []*actions.ActionMeta
	out := make([]workflowStep, len(steps))
	for workflowIdx, step := range steps {
		// Auto IDs use the workflow step index so composite-action
		// expansions (one workflow step → many specs) don't shift later
		// steps' IDs.
		stepID := step.ID
		if stepID == "" {
			stepID = fmt.Sprintf("step-%d", workflowIdx)
		}
		// if: is passed through raw for runtime evaluation by the
		// entrypoint (supports failure()/always()/steps.*).
		out[workflowIdx] = workflowStep{ID: stepID, If: step.If.Value}
		// Named from the raw template (#25); a name: with expressions is
		// evaluated in the pod, which masks the secrets in it (#35).
		name := types.StepDisplayName(step.Name, step.Uses, step.Run, step.ID, workflowIdx+1)
		nameExpr := types.NameHasExpr(step.Name)

		timeout := parseTimeoutMinutes(step.TimeoutMinutes)
		continueOnError := strings.EqualFold(step.RawContinueOnError, "true")

		// Script, env: and with: go to the pod with their ${{ }}
		// expressions raw: the entrypoint evaluates them just before the
		// step runs, when steps.*, env.* (GITHUB_ENV) and job.* are known.
		// The controller evaluating them saw none of those (#21).
		if step.Run != "" {
			shell, workDir := step.Shell, step.WorkingDirectory
			if shell == "" {
				shell = defaults.Shell
			}
			if workDir == "" {
				workDir = defaults.WorkingDirectory
			}
			out[workflowIdx].Specs = []types.StepSpec{{
				Name:             name,
				NameExpr:         nameExpr,
				Shell:            shell,
				WorkingDirectory: workDir,
				Script:           step.Run,
				Env:              step.GetEnv(),
				ContinueOnError:  continueOnError,
				TimeoutMinutes:   timeout,
			}}
			continue
		}
		if step.Uses == "" {
			continue
		}

		// A container step fails the job rather than being skipped: a
		// skipped scanner would report green without running (#16).
		if err := actions.RefuseContainerStep(step.Uses); err != nil {
			return nil, nil, err
		}

		// A local action lives in the job's checkout, which only exists in
		// the pod once an earlier step has made it: the entrypoint reads
		// its action.yml when the step runs (#20).
		if dir, ok, err := actions.LocalActionPath(step.Uses); ok || err != nil {
			if err != nil {
				return nil, nil, err
			}
			with, env := step.With, step.GetEnv()
			out[workflowIdx].Specs = []types.StepSpec{{
				Name:            name,
				NameExpr:        nameExpr,
				LocalAction:     dir,
				With:            with,
				Env:             env,
				ContinueOnError: continueOnError,
				TimeoutMinutes:  timeout,
			}, {
				// The action's post: script, if it turns out to have one;
				// the entrypoint applies its post-if.
				Name:        "Post " + name,
				NameExpr:    nameExpr,
				Stage:       types.StagePost,
				If:          "always()",
				LocalAction: dir,
				With:        with,
				Env:         env,
			}}
			continue
		}

		// Generic action (node, composite, go, sh). An unparseable
		// reference fails the job rather than being skipped.
		ref, err := actions.ParseActionRef(step.Uses)
		if err != nil {
			return nil, nil, fmt.Errorf("step uses %s: %w", step.Uses, err)
		}
		meta, err := load(ref)
		if err != nil {
			return nil, nil, fmt.Errorf("loading action %s: %w", ref.String(), err)
		}

		// with:, env: and the action's input defaults (e.g.
		// actions/checkout's token: ${{ github.token }}) stay raw too.
		actionSpecs, err := meta.ToStepSpecs(step.With, step.GetEnv(), ectx)
		if err != nil {
			return nil, nil, fmt.Errorf("building action %s: %w", ref.String(), err)
		}
		for _, as := range actionSpecs {
			// The outermost composite frame is used by this workflow step.
			if f := as.Frame; f != nil {
				for f.Parent != nil {
					f = f.Parent
				}
				f.StepID = stepID
			}
			out[workflowIdx].Specs = append(out[workflowIdx].Specs, types.StepSpec{
				Name:     specName(as, name),
				NameExpr: as.Frame != nil && as.NameExpr || as.Frame == nil && nameExpr,
				Stage:    as.Stage,
				Shell:    as.Shell,
				// A composite's run: part's own working-directory.
				WorkingDirectory: as.WorkingDirectory,
				Script:           as.Script,
				Args:             as.Args,
				// A local action nested in a composite.
				LocalAction:     as.LocalAction,
				With:            as.With,
				Env:             as.Env,
				ActionDir:       meta.Dir,
				If:              as.If,
				ContinueOnError: continueOnError,
				TimeoutMinutes:  timeout,
				Frame:           as.Frame,
				FrameStepID:     as.FrameStepID,
				PartIf:          as.PartIf,
			})
		}
		toFetch = append(toFetch, meta)
		if ectx != nil {
			toFetch = append(toFetch, ectx.Nested...)
			ectx.Nested = nil // reset for next action
		}
	}
	return out, toFetch, nil
}

// specName is the name an action's spec is shown under: a stage of the
// action itself takes the workflow step's name, and a composite's part
// keeps the part's own.
func specName(as types.StepSpec, stepName string) string {
	if as.Frame != nil {
		return as.Name
	}
	return types.StageDisplayName(as.Stage, stepName)
}

// orderStepPhases takes one workflowStep per workflow step, in workflow order,
// and flattens them into run order: every pre spec, then every main spec,
// then every post spec with the workflow steps reversed, as act does.
//
// Gitea's step list is the workflow's steps and nothing else (act_runner's
// reporter is the reference), so each spec is stamped with the forge step it
// reports against: main specs get their workflow step's index, and pre and
// post specs get -1, so their output falls into Gitea's "Set up job" and
// "Complete job". Every main spec but a step's last is Partial.
//
// Each spec's Group is the workflow step's ID. The first main spec carries
// that ID itself and the step's if:; the entrypoint skips the rest of the
// group when it didn't run.
func orderStepPhases(steps []workflowStep) []types.StepSpec {
	var pre, main, post []types.StepSpec
	var postGroups [][]types.StepSpec

	for idx, ws := range steps {
		var nPre, nMain, nPost int
		var groupPost []types.StepSpec
		lastMain := -1
		for _, spec := range ws.Specs {
			spec.Group = ws.ID
			switch spec.Stage {
			case types.StagePre:
				spec.ID = numberedID(ws.ID+"-pre", nPre)
				spec.Report = reportIndex(-1)
				if ws.If != "" {
					spec.If = ws.If
				}
				nPre++
				pre = append(pre, spec)
			case types.StagePost:
				spec.ID = numberedID(ws.ID+"-post", nPost)
				spec.Report = reportIndex(-1)
				nPost++
				groupPost = append(groupPost, spec)
			default:
				spec.ID = numberedID(ws.ID, nMain)
				spec.Report = reportIndex(idx)
				spec.Partial = true
				spec.If = ""
				if nMain == 0 {
					spec.If = ws.If
				}
				nMain++
				main = append(main, spec)
				lastMain = len(main) - 1
			}
		}
		if lastMain >= 0 {
			main[lastMain].Partial = false
		}
		postGroups = append(postGroups, groupPost)
	}
	for i := len(postGroups) - 1; i >= 0; i-- {
		post = append(post, postGroups[i]...)
	}

	ordered := make([]types.StepSpec, 0, len(pre)+len(main)+len(post))
	ordered = append(ordered, pre...)
	ordered = append(ordered, main...)
	ordered = append(ordered, post...)
	return ordered
}

func reportIndex(i int) *int { return &i }

// numberedID returns base for the first spec of a kind and base-<n> after.
func numberedID(base string, n int) string {
	if n == 0 {
		return base
	}
	return fmt.Sprintf("%s-%d", base, n)
}
