package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/myers/drawbar/pkg/expressions"
	"github.com/myers/drawbar/pkg/types"
	"github.com/nektos/act/pkg/exprparser"
	"github.com/nektos/act/pkg/model"
)

// maxLocalActionDepth bounds local actions nested in local composite
// actions, so one that uses itself fails instead of recursing forever.
const maxLocalActionDepth = 10

// localAction runs one local action (`uses: ./path`, #20). The controller
// never sees the job's checkout, so the action is read from the workspace
// when its step runs, which is after actions/checkout.
type localAction struct {
	root   string             // the workspace the action path is relative to
	jobCtx *types.EvalContext // for expressions; nil in some tests
	// postScheduled is true when the controller put a post spec for this
	// step in the manifest, so a node action's post: will run.
	postScheduled bool
}

// runLocalActionStep runs a manifest step that has LocalAction set, as
// its main or its post stage, and returns its exit code.
func runLocalActionStep(ctx context.Context, step StepDef, env map[string]string, jobCtx *types.EvalContext, postScheduled bool) int {
	root := step.WorkDir
	if root == "" {
		root = workspaceRoot
	}
	la := &localAction{root: root, jobCtx: jobCtx, postScheduled: postScheduled}
	if err := la.run(ctx, step.LocalAction, step.Stage, step.With, env, 0); err != nil {
		var exit exitError
		if asExit(err, &exit) {
			return exit.code
		}
		fmt.Fprintf(stderr(), "error: %v\n", err)
		return 1
	}
	return 0
}

// exitError carries a failed command's exit code out of run, as opposed to
// an error drawbar reports itself.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit code %d", e.code) }

func asExit(err error, out *exitError) bool {
	return errors.As(err, out)
}

// run runs stage of the local action at rel with the given inputs.
func (la *localAction) run(ctx context.Context, rel, stage string, with, env map[string]string, depth int) error {
	uses := "./" + strings.TrimPrefix(rel, "./")
	if rel == "." {
		uses = "./"
	}
	if depth >= maxLocalActionDepth {
		return fmt.Errorf("local action %s: nested more than %d local actions deep", uses, maxLocalActionDepth)
	}
	dir, err := la.resolve(rel)
	if err != nil {
		return fmt.Errorf("local action %s: %w", uses, err)
	}
	action, err := readLocalAction(dir)
	isNode := err == nil && strings.HasPrefix(string(action.Runs.Using), "node")
	if stage == types.StagePost && !isNode {
		// Only a node action has a post: script. Anything wrong with the
		// action failed its main step already; don't report it twice.
		return nil
	}
	if err != nil {
		return fmt.Errorf("local action %s: %w (check the repository out with actions/checkout before this step)", uses, err)
	}

	ev := la.evaluator(env, nil)
	inputs := actionInputs(action, with, ev)
	actionEnv := copyMap(env)
	actionEnv["GITHUB_ACTION_PATH"] = dir

	switch action.Runs.Using {
	case model.ActionRunsUsingNode12, model.ActionRunsUsingNode16,
		model.ActionRunsUsingNode20, model.ActionRunsUsingNode24:
		return la.runNode(ctx, uses, dir, stage, action, inputs, actionEnv, depth)
	case model.ActionRunsUsingComposite:
		return la.runComposite(ctx, uses, dir, action, inputs, actionEnv, depth)
	case model.ActionRunsUsingDocker:
		return fmt.Errorf("local action %s runs in a container (runs.using: docker, image %q); drawbar does not support Docker container actions", uses, action.Runs.Image)
	default:
		return fmt.Errorf("local action %s: unsupported action type %q", uses, action.Runs.Using)
	}
}

// resolve returns the absolute directory of a workspace-relative action
// path, refusing one that leaves the workspace.
func (la *localAction) resolve(rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return "", fmt.Errorf("path is outside the workspace")
	}
	return filepath.Join(la.root, clean), nil
}

func readLocalAction(dir string) (*model.Action, error) {
	for _, name := range []string{"action.yml", "action.yaml"} {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		defer f.Close()
		action, err := model.ReadAction(f)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", name, err)
		}
		return action, nil
	}
	return nil, fmt.Errorf("no action.yml or action.yaml in %s", dir)
}

// evaluator builds an expression evaluator over the job's context with env
// as the env context and inputs as the inputs context.
func (la *localAction) evaluator(env map[string]string, inputs map[string]string) *expressions.Evaluator {
	var ee *exprparser.EvaluationEnvironment
	if la.jobCtx != nil {
		ee = la.jobCtx.BuildEvalEnv()
	} else {
		ee = (&types.EvalContext{GitHub: &model.GithubContext{}}).BuildEvalEnv()
	}
	ee.Env = copyMap(env)
	ee.Inputs = make(map[string]any, len(inputs))
	for k, v := range inputs {
		ee.Inputs[k] = v
	}
	return expressions.NewEvaluator(ee)
}

// actionInputs merges the action's input defaults (which may hold
// expressions such as ${{ github.token }}) with the step's with:. Input
// names are case-insensitive, so they are keyed lower case.
func actionInputs(action *model.Action, with map[string]string, ev *expressions.Evaluator) map[string]string {
	inputs := make(map[string]string)
	for name, in := range action.Inputs {
		if in.Default != "" {
			inputs[strings.ToLower(name)] = ev.Interpolate(in.Default)
		}
	}
	for k, v := range with {
		inputs[strings.ToLower(k)] = v
	}
	return inputs
}

// inputEnvName is the INPUT_ variable a node action reads an input from,
// as @actions/core's getInput names it.
func inputEnvName(name string) string {
	return "INPUT_" + strings.ToUpper(strings.ReplaceAll(name, " ", "_"))
}

func (la *localAction) runNode(ctx context.Context, uses, dir, stage string, action *model.Action, inputs, env map[string]string, depth int) error {
	for k, v := range inputs {
		env[inputEnvName(k)] = v
	}
	script := action.Runs.Main
	switch stage {
	case types.StagePost:
		if action.Runs.Post == "" {
			return nil
		}
		postIf := action.Runs.PostIf
		if postIf == "" {
			postIf = "always()"
		}
		ok, err := la.evaluator(env, inputs).EvalCondition(postIf)
		if err != nil {
			return fmt.Errorf("local action %s: post-if: %w", uses, err)
		}
		if !ok {
			fmt.Fprintf(stderr(), "Post %s skipped (post-if: %s)\n", uses, postIf)
			return nil
		}
		script = action.Runs.Post
	default:
		if action.Runs.Pre != "" {
			// As on GitHub: a local action is not on disk until the job
			// has checked it out, which is after pre steps run.
			fmt.Fprintf(stderr(), "warning: local action %s has a pre: script; pre scripts of local actions are not run\n", uses)
		}
		if action.Runs.Post != "" && (depth > 0 || !la.postScheduled) {
			return fmt.Errorf("local action %s has a post: script, which drawbar runs only for a local action used directly by a workflow step", uses)
		}
		if script == "" {
			return fmt.Errorf("local action %s has no main entry point", uses)
		}
	}
	for name, p := range map[string]string{"runs.main": action.Runs.Main, "runs.post": action.Runs.Post} {
		if p != "" && !filepath.IsLocal(filepath.FromSlash(p)) {
			return fmt.Errorf("local action %s: %s escapes the action directory: %q", uses, name, p)
		}
	}
	code := executeStep(ctx, StepDef{
		Args:    []string{"node", filepath.Join(dir, filepath.FromSlash(script))},
		WorkDir: la.root,
	}, env)
	if code != 0 {
		return exitError{code}
	}
	return nil
}

// runComposite runs a local composite action's steps in order, inside the
// one workflow step. Each part gets its own GITHUB_OUTPUT; what parts add
// to GITHUB_ENV and GITHUB_PATH reaches the later parts and, through the
// step's own files, the rest of the job.
func (la *localAction) runComposite(ctx context.Context, uses, dir string, action *model.Action, inputs, env map[string]string, depth int) error {
	ev := la.evaluator(env, inputs)
	accEnv := map[string]string{}
	var accPaths []string
	failed := false

	for i := range action.Runs.Steps {
		s := &action.Runs.Steps[i]
		id := s.ID
		if id == "" {
			id = fmt.Sprintf("__%d", i)
		}
		// A part's name: is evaluated in the action's scope, its secrets
		// masked; a derived name stays raw (#25, #35).
		name := displayName(types.StepDisplayName(s.Name, s.Uses, s.Run, s.ID, i+1),
			types.NameHasExpr(s.Name), fmt.Sprintf("local action %s, step %d", uses, i+1), ev.InterpolateStrict)
		ok, err := ev.EvalCondition(s.If.Value)
		if err != nil {
			return fmt.Errorf("local action %s, step %s: %w", uses, name, err)
		}
		if !ok {
			fmt.Fprintf(stderr(), "%s: step %s skipped\n", uses, name)
			continue
		}

		subEnv := copyMap(env)
		for k, v := range accEnv {
			subEnv[k] = v
		}
		for k, v := range ev.InterpolateMap(s.GetEnv()) {
			subEnv[k] = v
		}
		if len(accPaths) > 0 {
			subEnv["PATH"] = strings.Join(accPaths, ":") + ":" + subEnv["PATH"]
		}
		files, err := newPartFiles(env)
		if err != nil {
			return fmt.Errorf("local action %s: %w", uses, err)
		}
		files.apply(subEnv)

		var runErr error
		switch {
		case s.Run != "":
			// A part's shell and working-directory are its own; the
			// workflow's defaults.run don't reach into an action (#23).
			workDir := la.root
			if wd := ev.Interpolate(s.WorkingDirectory); wd != "" {
				workDir = resolveWorkDir(la.root, wd)
			}
			if err := checkWorkDir(workDir); err != nil {
				// Fails the part like a failing script would.
				fmt.Fprintf(stderr(), "error: local action %s, step %s: %v\n", uses, name, err)
				runErr = exitError{1}
			} else if code := executeStep(ctx, StepDef{
				Command: ev.Interpolate(s.Run),
				Shell:   s.Shell,
				WorkDir: workDir,
			}, subEnv); code != 0 {
				runErr = exitError{code}
			}
		case s.Uses != "":
			nested := strings.TrimSpace(s.Uses)
			if !strings.HasPrefix(nested, "./") {
				files.remove()
				if strings.HasPrefix(nested, "docker://") {
					return fmt.Errorf("local action %s uses %s: drawbar does not support Docker container actions", uses, nested)
				}
				return fmt.Errorf("local action %s uses %s: drawbar fetches remote actions before the job starts, so a local action can only use other local actions", uses, nested)
			}
			runErr = la.run(ctx, strings.TrimPrefix(nested, "./"), types.StageMain, ev.InterpolateMap(s.With), subEnv, depth+1)
		default:
			files.remove()
			return fmt.Errorf("local action %s, step %s: neither run: nor uses:", uses, name)
		}

		outputs, newEnv, newPaths, err := files.collect(env)
		if err != nil {
			return fmt.Errorf("local action %s: %w", uses, err)
		}
		for k, v := range newEnv {
			accEnv[k] = v
		}
		accPaths = append(newPaths, accPaths...)

		outcome := "success"
		continueOnError := strings.EqualFold(ev.Interpolate(s.RawContinueOnError), "true")
		if runErr != nil {
			var exit exitError
			if !asExit(runErr, &exit) {
				// An error drawbar reports (e.g. an unsupported nested
				// action) fails the step outright.
				return runErr
			}
			outcome = "failure"
			if !continueOnError {
				failed = true
				ev.SetJobStatus("failure")
			}
		}
		ev.SetStepResult(id, outcome, continueOnError, outputs)
	}

	if err := writeCompositeOutputs(env["GITHUB_OUTPUT"], action, ev); err != nil {
		return fmt.Errorf("local action %s: %w", uses, err)
	}
	if failed {
		return exitError{1}
	}
	return nil
}

// writeCompositeOutputs appends the composite action's outputs:, evaluated
// against its steps, to the workflow step's GITHUB_OUTPUT.
func writeCompositeOutputs(path string, action *model.Action, ev *expressions.Evaluator) error {
	if path == "" || len(action.Outputs) == 0 {
		return nil
	}
	names := make([]string, 0, len(action.Outputs))
	for name := range action.Outputs {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		value := ev.Interpolate(action.Outputs[name].Value)
		delim := "DRAWBAR_EOF"
		for strings.Contains(value, delim) {
			delim += "_"
		}
		fmt.Fprintf(&b, "%s<<%s\n%s\n%s\n", name, delim, value, delim)
	}
	return appendFile(path, []byte(b.String()))
}

// partFiles are one composite part's GITHUB_OUTPUT, GITHUB_ENV and
// GITHUB_PATH, created next to the workflow step's own.
type partFiles struct{ output, env, path string }

func newPartFiles(stepEnv map[string]string) (*partFiles, error) {
	dir := filepath.Dir(stepEnv["GITHUB_OUTPUT"])
	if stepEnv["GITHUB_OUTPUT"] == "" {
		dir = os.TempDir()
	}
	var p partFiles
	for _, f := range []*string{&p.output, &p.env, &p.path} {
		tf, err := os.CreateTemp(dir, "part-*")
		if err != nil {
			p.remove()
			return nil, fmt.Errorf("creating step file: %w", err)
		}
		tf.Close()
		*f = tf.Name()
	}
	return &p, nil
}

func (p *partFiles) apply(env map[string]string) {
	env["GITHUB_OUTPUT"], env["FORGEJO_OUTPUT"] = p.output, p.output
	env["GITHUB_ENV"], env["FORGEJO_ENV"] = p.env, p.env
	env["GITHUB_PATH"], env["FORGEJO_PATH"] = p.path, p.path
}

// collect reads what the part wrote, passes its GITHUB_ENV and GITHUB_PATH
// additions on to the workflow step's files, and removes the part's files.
func (p *partFiles) collect(stepEnv map[string]string) (outputs, env map[string]string, paths []string, err error) {
	defer p.remove()
	if outputs, err = parseEnvFile(p.output); err != nil {
		return nil, nil, nil, err
	}
	if env, err = parseEnvFile(p.env); err != nil {
		return nil, nil, nil, err
	}
	if paths, err = parsePaths(p.path); err != nil {
		return nil, nil, nil, err
	}
	for src, dst := range map[string]string{p.env: stepEnv["GITHUB_ENV"], p.path: stepEnv["GITHUB_PATH"]} {
		if dst == "" {
			continue
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return nil, nil, nil, err
		}
		if len(data) > 0 && data[len(data)-1] != '\n' {
			data = append(data, '\n')
		}
		if err := appendFile(dst, data); err != nil {
			return nil, nil, nil, err
		}
	}
	if outputs == nil {
		outputs = map[string]string{}
	}
	return outputs, env, paths, nil
}

func (p *partFiles) remove() {
	for _, f := range []string{p.output, p.env, p.path} {
		if f != "" {
			os.Remove(f)
		}
	}
}

func appendFile(path string, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
