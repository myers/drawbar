package types

import (
	"github.com/nektos/act/pkg/exprparser"
	"github.com/nektos/act/pkg/model"
)

// StepSpec describes a single workflow step.
// Used by pkg/actions, pkg/k8s, and pkg/workflow.
// Step stages. A node action with pre:/post: entries expands into one spec
// per stage; the controller runs every pre spec before the first main spec
// and every post spec after the last, in reverse order, as act does.
const (
	StageMain = ""
	StagePre  = "pre"
	StagePost = "post"
)

type StepSpec struct {
	ID      string
	Stage   string // StageMain, StagePre or StagePost
	Group   string // ID of the workflow step this spec came from; set by the controller
	Report  *int   // forge step this spec reports against; see ManifestStep.Report
	Partial bool   // more specs of the same forge step follow; see ManifestStep.Partial
	Name    string
	// NameExpr marks a Name taken from the step's name:, with ${{ }}
	// expressions the entrypoint evaluates; see ManifestStep.NameExpr.
	NameExpr bool
	// Shell is the step's shell: a built-in name ("sh", "bash", "python",
	// "pwsh") or a `command [options] {0}` template; empty is `sh -e`.
	// WorkingDirectory is where a run: step runs, raw (it may hold ${{ }}
	// expressions) and relative to the workspace unless absolute; empty is
	// the workspace. For a workflow run: step the controller has already
	// chosen these over the job's and the workflow's defaults.run (#23).
	Shell            string
	WorkingDirectory string
	Script           string
	Args             []string // direct exec mode (no shell); mutually exclusive with Script
	Env              map[string]string
	ActionDir        string // if set, mount this action from cache PVC
	// LocalAction is the workspace-relative directory of a local action
	// (`uses: ./path`), and With its interpolated inputs. The entrypoint
	// reads the action from the checked-out workspace when the step runs,
	// since the controller never sees the job's checkout (#20).
	LocalAction     string
	With            map[string]string
	ContinueOnError bool
	If              string  // raw if: expression for runtime evaluation
	TimeoutMinutes  float64 // 0 means no per-step timeout
	// Frame is the remote composite action this spec is a part of, nil for
	// a spec in the job's own scope. FrameStepID is the part's step ID
	// within that composite, and PartIf its own if:, both evaluated against
	// the composite's inputs and steps (#21).
	Frame       *CompositeFrame
	FrameStepID string
	PartIf      string
}

// CompositeFrame is one use of a remote composite action: the scope its
// parts' expressions are evaluated in. Script, Env and With of every spec
// carry raw ${{ }} expressions, evaluated by the entrypoint just before the
// spec runs, since only then are steps.*, env.* and job.* known (#21).
type CompositeFrame struct {
	// Parent is the composite whose part uses this one; nil when a workflow
	// step uses it.
	Parent *CompositeFrame
	// StepID is the ID of the step using the composite, in the parent's
	// scope: the workflow step's ID when Parent is nil.
	StepID string
	// If is the using step's if: when Parent is set, evaluated in the
	// parent's scope as the composite starts; false skips all its parts.
	// (A workflow step's if: gates its specs through their Group.)
	If string
	// Inputs are the composite's inputs (with: over the input defaults),
	// keyed lower case and evaluated in the parent's scope. Env is the using
	// step's env:, evaluated in the parent's scope and seen by every part.
	Inputs map[string]string
	Env    map[string]string
	// Outputs are the composite's outputs: expressions, evaluated in its
	// own scope; they become steps.<StepID>.outputs in the parent's.
	Outputs map[string]string
}

// ManifestFrame is a CompositeFrame in the manifest, its parent named by ID.
type ManifestFrame struct {
	Parent  string            `json:"parent,omitempty"`
	StepID  string            `json:"stepId"`
	If      string            `json:"if,omitempty"`
	Inputs  map[string]string `json:"inputs,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Outputs map[string]string `json:"outputs,omitempty"`
}

// Manifest is the JSON structure the entrypoint binary reads.
type Manifest struct {
	Steps   []ManifestStep    `json:"steps"`
	BaseEnv map[string]string `json:"baseEnv"`
	Context *EvalContext      `json:"context,omitempty"`
	Actions []ActionFetch     `json:"actions,omitempty"`
	// CachePaths are workspace-relative paths the runner should mirror to
	// /cache/<path> via symlink. Set when drawbar/cache@v1 is in use; each
	// path is the symlink target inside /workspace. Empty when caching is
	// off. See pkg/k8s/builder.go and cmd/entrypoint/cache_mirror.go.
	CachePaths []string `json:"cachePaths,omitempty"`
	// Frames are the remote composite actions the steps are parts of, by
	// the IDs in ManifestStep.Frame.
	Frames map[string]ManifestFrame `json:"frames,omitempty"`
}

// ActionFetch tells the setup subcommand to fetch an action tarball from the
// cache server and unpack it into /actions/<Dir>/ before the runner starts.
type ActionFetch struct {
	Dir string `json:"dir"`
	URL string `json:"url"`
}

// EvalContext holds the serializable evaluation context for runtime if: conditions.
// This is a subset of exprparser.EvaluationEnvironment — only the JSON-safe fields.
// The full environment is reconstructed in the entrypoint via BuildEvalEnv.
type EvalContext struct {
	GitHub  *model.GithubContext        `json:"github"`
	Env     map[string]string           `json:"env"`
	Secrets map[string]string           `json:"secrets"`
	Vars    map[string]string           `json:"vars"`
	Needs   map[string]exprparser.Needs `json:"needs"`
	// Matrix, Strategy and Inputs are the job's matrix, strategy and
	// inputs contexts (#22); see workflow.ParsedJob.
	Matrix   map[string]any `json:"matrix,omitempty"`
	Strategy map[string]any `json:"strategy,omitempty"`
	Inputs   map[string]any `json:"inputs,omitempty"`
}

// BuildEvalEnv reconstructs an exprparser.EvaluationEnvironment from the serialized context.
func (c *EvalContext) BuildEvalEnv() *exprparser.EvaluationEnvironment {
	needs := make(map[string]exprparser.Needs)
	for k, v := range c.Needs {
		needs[k] = v
	}
	return &exprparser.EvaluationEnvironment{
		Github:   c.GitHub,
		Env:      c.Env,
		Secrets:  c.Secrets,
		Vars:     c.Vars,
		Needs:    needs,
		Matrix:   c.Matrix,
		Strategy: c.Strategy,
		Inputs:   c.Inputs,
		Steps:    make(map[string]*model.StepResult),
		Job:      &model.JobContext{Status: "success"},
		Runner:   map[string]any{"os": "linux", "arch": "x64", "name": "drawbar", "temp": "/tmp"},
	}
}

// ManifestStep describes a step in the manifest.
type ManifestStep struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// NameExpr marks a Name from the step's name: holding ${{ }}
	// expressions: the entrypoint evaluates it in the step's scope before
	// the step's first event, masks the secrets in it, and falls back to
	// the raw text when it doesn't evaluate (#35). A derived name ("Run
	// <script line>") is never evaluated, as on GitHub.
	NameExpr bool              `json:"nameExpr,omitempty"`
	Command  string            `json:"command"`
	Args     []string          `json:"args,omitempty"` // direct exec mode (no shell)
	Shell    string            `json:"shell"`          // see StepSpec.Shell
	Env      map[string]string `json:"env"`
	WorkDir  string            `json:"workdir"` // the workspace
	// WorkingDirectory is StepSpec.WorkingDirectory: raw, relative to
	// WorkDir unless absolute, evaluated just before the step runs (#23).
	WorkingDirectory string  `json:"workingDirectory,omitempty"`
	ContinueOnError  bool    `json:"continueOnError"`
	If               string  `json:"if,omitempty"`             // raw expression for runtime evaluation
	TimeoutMinutes   float64 `json:"timeoutMinutes,omitempty"` // 0 means no per-step timeout
	// Stage and Group tie the pre, main and post specs of one workflow step
	// together. The entrypoint shares GITHUB_STATE across a group as STATE_*
	// env vars, and skips a post spec whose main spec (ID == Group) never ran.
	Stage string `json:"stage,omitempty"`
	Group string `json:"group,omitempty"`
	// Report is the index of the forge step (the workflow step, as Gitea
	// numbers them) this spec reports against, or -1 for none: an action's
	// pre and post output belongs to the job. The entrypoint copies it into
	// every StateEvent, so the manifest's order can change without shifting
	// what the forge shows. Nil means the manifest index.
	Report *int `json:"report,omitempty"`
	// Partial marks a spec that isn't the last one of its forge step (a
	// composite action's parts): its end doesn't finish the step.
	Partial bool `json:"partial,omitempty"`
	// LocalAction, when set, makes this step a local action (`uses: ./path`):
	// the workspace-relative directory holding its action.yml, read when the
	// step runs. With holds the step's inputs. Command and Args are unused.
	LocalAction string            `json:"localAction,omitempty"`
	With        map[string]string `json:"with,omitempty"`
	// Frame names the remote composite action (Manifest.Frames) this step
	// is a part of; FrameStepID and PartIf are the part's id: and if:
	// within it. Command, Env and With hold raw ${{ }} expressions, which
	// the entrypoint evaluates just before the step runs (#21).
	Frame       string `json:"frame,omitempty"`
	FrameStepID string `json:"frameStepId,omitempty"`
	PartIf      string `json:"partIf,omitempty"`
}

// StateEvent is written to state.jsonl for the controller to track step lifecycle.
// Event values: "start", "end", "skip".
type StateEvent struct {
	Event    string `json:"event"`
	Step     int    `json:"step"`
	Name     string `json:"name,omitempty"`
	ExitCode int    `json:"exit_code,omitempty"`
	Time     string `json:"time"`
	// Report and Partial are copied from the ManifestStep.
	Report  *int `json:"report,omitempty"`
	Partial bool `json:"partial,omitempty"`
}

// StepResult records the outcome of a step.
type StepResult struct {
	ExitCode int               `json:"exitCode"`
	Outputs  map[string]string `json:"outputs"`
}
