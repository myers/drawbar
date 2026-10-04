package main

import (
	"fmt"

	"github.com/myers/drawbar/pkg/expressions"
	"github.com/myers/drawbar/pkg/types"
	"github.com/nektos/act/pkg/exprparser"
	"github.com/nektos/act/pkg/model"
)

// exprState evaluates the ${{ }} expressions of a job's steps in the pod,
// just before each step runs (#21). The controller sends scripts, env: and
// with: raw, because only here are steps.*, job.* and the env: that earlier
// steps set through GITHUB_ENV known. The static contexts (github, secrets,
// vars, needs) come from the manifest, which is a Secret (#7).
//
// A remote composite action's parts are evaluated in the composite's own
// scope, its frame: its inputs, its parts' results as steps.*, and the using
// step's env:. The composite's outputs: become the using step's outputs.
type exprState struct {
	base     *exprparser.EvaluationEnvironment // static contexts; Job is shared
	jobSteps map[string]*model.StepResult      // steps.* of the job's scope
	jobEnv   map[string]string                 // the job's env:, evaluated
	workDir  string                            // where hashFiles() looks

	frames      map[string]types.ManifestFrame
	frameSteps  map[string]map[string]*model.StepResult
	frameFailed map[string]bool
	frameRuns   map[string]bool // a frame's if:, once decided
}

// newExprState builds the evaluation state from the manifest's context and
// evaluates the job's env:, which can use the static contexts only.
func newExprState(ctx *types.EvalContext, frames map[string]types.ManifestFrame) (*exprState, error) {
	if ctx == nil {
		ctx = &types.EvalContext{}
	}
	if ctx.GitHub == nil {
		ctx.GitHub = &model.GithubContext{}
	}
	base := ctx.BuildEvalEnv()
	x := &exprState{
		base:        base,
		jobSteps:    base.Steps,
		frames:      frames,
		frameSteps:  map[string]map[string]*model.StepResult{},
		frameFailed: map[string]bool{},
		frameRuns:   map[string]bool{},
		workDir:     workspaceRoot,
	}
	jobEnv, err := x.evaluator(map[string]string{}, x.jobSteps, nil).InterpolateMapStrict(ctx.Env)
	if err != nil {
		return nil, fmt.Errorf("evaluating the job's env: %w", err)
	}
	x.jobEnv = copyMap(jobEnv)
	return x, nil
}

// evaluator returns an evaluator over the static contexts with the given
// env, steps and inputs contexts; nil inputs means the job's own (a
// workflow_dispatch's). It shares the job context, so a job status set
// through one is seen by all.
func (x *exprState) evaluator(env map[string]string, steps map[string]*model.StepResult, inputs map[string]string) *expressions.Evaluator {
	ee := *x.base
	ee.Env = env
	ee.Steps = steps
	if inputs != nil {
		ee.Inputs = make(map[string]any, len(inputs))
		for k, v := range inputs {
			ee.Inputs[k] = v
		}
	}
	return expressions.NewEvaluatorIn(&ee, x.workDir)
}

// scope is what an expression in one frame sees.
type scope struct {
	env      map[string]string // the env context
	frameEnv map[string]string // what the frames add to the step's env
	steps    map[string]*model.StepResult
	inputs   map[string]string
}

func (x *exprState) eval(s scope) *expressions.Evaluator {
	return x.evaluator(s.env, s.steps, s.inputs)
}

// scope returns the scope of frame ("" for the job's) given the job's env
// context. A frame's inputs and env: are evaluated in its parent's scope.
func (x *exprState) scope(frame string, jobEnv map[string]string) (scope, error) {
	if frame == "" {
		return scope{env: jobEnv, frameEnv: map[string]string{}, steps: x.jobSteps}, nil
	}
	def, ok := x.frames[frame]
	if !ok {
		return scope{}, fmt.Errorf("unknown composite frame %q", frame)
	}
	parent, err := x.scope(def.Parent, jobEnv)
	if err != nil {
		return scope{}, err
	}
	pev := x.eval(parent)
	inputs, err := pev.InterpolateMapStrict(def.Inputs)
	if err != nil {
		return scope{}, fmt.Errorf("composite input %w", err)
	}
	env, err := pev.InterpolateMapStrict(def.Env)
	if err != nil {
		return scope{}, fmt.Errorf("composite env %w", err)
	}
	s := scope{
		env:      mergeMaps(parent.env, env),
		frameEnv: mergeMaps(parent.frameEnv, env),
		steps:    x.frameSteps[frame],
		inputs:   copyMap(inputs),
	}
	if s.steps == nil {
		s.steps = map[string]*model.StepResult{}
		x.frameSteps[frame] = s.steps
	}
	return s, nil
}

// frameRunning reports whether frame and every frame around it run: a
// nested composite's if:, evaluated in its parent's scope when its first
// part comes up. When one doesn't, it also returns that if:.
func (x *exprState) frameRunning(frame string, jobEnv map[string]string) (bool, string, error) {
	if frame == "" {
		return true, "", nil
	}
	def, ok := x.frames[frame]
	if !ok {
		return false, "", fmt.Errorf("unknown composite frame %q", frame)
	}
	if ok, cond, err := x.frameRunning(def.Parent, jobEnv); !ok || err != nil {
		return ok, cond, err
	}
	runs, decided := x.frameRuns[frame]
	if !decided {
		runs = true
		if def.If != "" {
			parent, err := x.scope(def.Parent, jobEnv)
			if err != nil {
				return false, "", err
			}
			if runs, err = x.eval(parent).EvalCondition(def.If); err != nil {
				return false, "", err
			}
		}
		x.frameRuns[frame] = runs
	}
	return runs, def.If, nil
}

// stepInputs is a step's command, env: and with: with their expressions
// evaluated, and the env the frames around it add.
type stepInputs struct {
	command  string
	env      map[string]string // frames' env: and the step's own
	with     map[string]string
	workDir  string // the step's working-directory, absolute; "" for the workspace
	partSkip bool   // the part's own if: (or its frame's) is false
	skipIf   string // that if:
}

// prepare evaluates step's expressions just before it runs. jobEnv is the
// env context of the job's scope: the job's env: and what earlier steps
// wrote to GITHUB_ENV.
func (x *exprState) prepare(step StepDef, jobEnv map[string]string) (stepInputs, error) {
	var in stepInputs
	if step.WorkDir != "" {
		x.workDir = step.WorkDir
	}
	s, err := x.scope(step.Frame, jobEnv)
	if err != nil {
		return in, err
	}
	if step.Stage == types.StageMain {
		runs, cond, err := x.frameRunning(step.Frame, jobEnv)
		if err != nil {
			return in, fmt.Errorf("if: %w", err)
		}
		if runs && step.PartIf != "" {
			cond = step.PartIf
			if runs, err = x.eval(s).EvalCondition(step.PartIf); err != nil {
				return in, fmt.Errorf("if: %w", err)
			}
		}
		if !runs {
			in.partSkip, in.skipIf = true, cond
			return in, nil
		}
	}
	env, err := x.eval(s).InterpolateMapStrict(step.Env)
	if err != nil {
		return in, fmt.Errorf("env %w", err)
	}
	// The step's own env: is in the env context of its script and with:.
	s.env = mergeMaps(s.env, env)
	ev := x.eval(s)
	if len(step.Args) == 0 {
		if in.command, err = ev.InterpolateStrict(step.Command); err != nil {
			return in, fmt.Errorf("run: %w", err)
		}
	}
	if in.with, err = ev.InterpolateMapStrict(step.With); err != nil {
		return in, fmt.Errorf("with %w", err)
	}
	if step.WorkingDirectory != "" {
		wd, err := ev.InterpolateStrict(step.WorkingDirectory)
		if err != nil {
			return in, fmt.Errorf("working-directory: %w", err)
		}
		in.workDir = resolveWorkDir(step.WorkDir, wd)
	}
	in.env = mergeMaps(s.frameEnv, env)
	return in, nil
}

// name evaluates a step's name: in its scope: its frame's, with the step's
// own env: in the env context, as for its script (#35).
func (x *exprState) name(step StepDef, jobEnv map[string]string) (string, error) {
	s, err := x.scope(step.Frame, jobEnv)
	if err != nil {
		return "", err
	}
	env, err := x.eval(s).InterpolateMapStrict(step.Env)
	if err != nil {
		return "", fmt.Errorf("env %w", err)
	}
	s.env = mergeMaps(s.env, env)
	return x.eval(s).InterpolateStrict(step.Name)
}

// condition evaluates a step's if: in the job's scope.
func (x *exprState) condition(expr string, jobEnv map[string]string) (bool, error) {
	return x.evaluator(jobEnv, x.jobSteps, nil).EvalCondition(expr)
}

// setJobStatus sets job.status, which success() and failure() read.
func (x *exprState) setJobStatus(status string) {
	x.evaluator(nil, x.jobSteps, nil).SetJobStatus(status)
}

// record stores a finished step's result: in the job's scope under its ID,
// or, for a composite's part, in the composite's scope under its part ID,
// after which each enclosing composite's outputs are re-evaluated into the
// scope around it. It returns an error for outputs: that don't evaluate.
func (x *exprState) record(step StepDef, exitCode int, outputs map[string]string, jobEnv map[string]string) error {
	outcome := "success"
	if exitCode != 0 {
		outcome = "failure"
	}
	if step.Frame == "" {
		x.evaluator(nil, x.jobSteps, nil).SetStepResult(step.ID, outcome, step.ContinueOnError, outputs)
		return nil
	}
	if step.Stage != types.StageMain {
		return nil
	}
	s, err := x.scope(step.Frame, jobEnv)
	if err != nil {
		return err
	}
	x.evaluator(nil, s.steps, nil).SetStepResult(step.FrameStepID, outcome, step.ContinueOnError, outputs)
	failed := exitCode != 0 && !step.ContinueOnError
	for frame := step.Frame; frame != ""; frame = x.frames[frame].Parent {
		def := x.frames[frame]
		if failed {
			x.frameFailed[frame] = true
		}
		s, err := x.scope(frame, jobEnv)
		if err != nil {
			return err
		}
		outs, err := x.eval(s).InterpolateMapStrict(def.Outputs)
		if err != nil {
			return fmt.Errorf("composite output %w", err)
		}
		outcome := "success"
		if x.frameFailed[frame] {
			outcome = "failure"
		}
		parentSteps := x.jobSteps
		if def.Parent != "" {
			ps, err := x.scope(def.Parent, jobEnv)
			if err != nil {
				return err
			}
			parentSteps = ps.steps
		}
		x.evaluator(nil, parentSteps, nil).SetStepResult(def.StepID, outcome, step.ContinueOnError, copyMap(outs))
	}
	return nil
}

// mergeMaps returns a new map of a's entries overlaid with b's.
func mergeMaps(a, b map[string]string) map[string]string {
	out := make(map[string]string, len(a)+len(b))
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}
