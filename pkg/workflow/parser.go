package workflow

import (
	"bytes"
	"fmt"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"github.com/nektos/act/pkg/model"
)

// ParsedJob contains the extracted job information from a task's workflow payload.
type ParsedJob struct {
	JobID     string
	Name      string
	RunsOn    []string
	Steps     []*model.Step
	Env       map[string]string
	Container *model.ContainerSpec
	Services  map[string]*model.ContainerSpec
	Workflow  *model.Workflow
	// Matrix, Strategy and Inputs are the job's matrix, strategy and
	// inputs expression contexts (#22). Nil when the job has none.
	Matrix   map[string]any
	Strategy map[string]any
	Inputs   map[string]any
	// RunDefaults are the defaults.run of the job's run: steps: the job's
	// shell and working-directory, each over the workflow's (#23).
	RunDefaults model.RunDefaults
}

// ParseTask extracts the single job from a Forgejo task's workflow payload.
// Forgejo sends exactly one job per task — the server pre-selects which job to run.
func ParseTask(task *runnerv1.Task) (*ParsedJob, error) {
	if len(task.GetWorkflowPayload()) == 0 {
		return nil, fmt.Errorf("task %d has empty workflow payload", task.GetId())
	}

	workflow, err := model.ReadWorkflow(bytes.NewReader(task.GetWorkflowPayload()))
	if err != nil {
		return nil, fmt.Errorf("parsing workflow: %w", err)
	}

	jobIDs := workflow.GetJobIDs()
	if len(jobIDs) == 0 {
		return nil, fmt.Errorf("workflow has no jobs")
	}
	if len(jobIDs) != 1 {
		return nil, fmt.Errorf("expected 1 job, got %d: %v", len(jobIDs), jobIDs)
	}

	jobID := jobIDs[0]
	job := workflow.GetJob(jobID)
	if job == nil {
		return nil, fmt.Errorf("job %q not found in workflow", jobID)
	}

	matrix, strategy, err := matrixLeg(job)
	if err != nil {
		return nil, err
	}

	return &ParsedJob{
		JobID:       jobID,
		Name:        job.Name,
		RunsOn:      job.RunsOn(),
		Steps:       job.Steps,
		Env:         job.Environment(),
		Container:   job.Container(),
		Services:    job.Services,
		Workflow:    workflow,
		Matrix:      matrix,
		Strategy:    strategy,
		Inputs:      workflowInputs(workflow, task),
		RunDefaults: runDefaults(workflow.Defaults.Run, job.Defaults.Run),
	}, nil
}

// runDefaults returns the defaults.run a job's run: steps get: each of the
// job's fields when set, else the workflow's.
func runDefaults(wf, job model.RunDefaults) model.RunDefaults {
	if job.Shell == "" {
		job.Shell = wf.Shell
	}
	if job.WorkingDirectory == "" {
		job.WorkingDirectory = wf.WorkingDirectory
	}
	return job
}

// matrixLeg returns the matrix and strategy contexts of job. Gitea expands
// a matrix server-side and sends each leg as its own task, its
// strategy.matrix narrowed to one value per key, so the matrix context is
// the only combination left. The strategy context is fail-fast and
// max-parallel, as in act_runner: job-index and job-total aren't in the
// task, which carries neither the other legs nor this one's position.
func matrixLeg(job *model.Job) (matrix, strategy map[string]any, err error) {
	if job.Strategy == nil {
		return nil, nil, nil
	}
	legs, err := job.GetMatrixes()
	if err != nil {
		return nil, nil, fmt.Errorf("reading the job's matrix: %w", err)
	}
	if len(legs) > 1 {
		return nil, nil, fmt.Errorf("expected 1 matrix combination, got %d", len(legs))
	}
	if len(legs) == 1 && len(legs[0]) > 0 {
		matrix = legs[0]
	}
	strategy = map[string]any{
		"fail-fast":    job.Strategy.GetFailFast(),
		"max-parallel": job.Strategy.GetMaxParallel(),
	}
	return matrix, strategy, nil
}

// workflowInputs returns the inputs context of a workflow_dispatch or
// workflow_call run: the event's inputs over the declared defaults, a
// boolean input as a boolean, as act_runner does. Other events have none.
func workflowInputs(wf *model.Workflow, task *runnerv1.Task) map[string]any {
	f := task.GetContext().GetFields()
	var given map[string]any
	if ev := f["event"].GetStructValue(); ev != nil {
		given, _ = ev.AsMap()["inputs"].(map[string]any)
	}
	type input struct{ def, typ string }
	declared := map[string]input{}
	switch f["event_name"].GetStringValue() {
	case "workflow_dispatch":
		if cfg := wf.WorkflowDispatchConfig(); cfg != nil {
			for k, v := range cfg.Inputs {
				declared[k] = input{v.Default, v.Type}
			}
		}
	case "workflow_call":
		if cfg := wf.WorkflowCallConfig(); cfg != nil {
			for k, v := range cfg.Inputs {
				declared[k] = input{v.Default, v.Type}
			}
		}
	default:
		return nil
	}
	if len(declared) == 0 {
		return nil
	}
	inputs := make(map[string]any, len(declared))
	for k, in := range declared {
		var value any = in.def
		if v, ok := given[k]; ok && v != nil {
			value = v
		}
		if in.typ == "boolean" {
			value = fmt.Sprint(value) == "true"
		}
		inputs[k] = value
	}
	return inputs
}
