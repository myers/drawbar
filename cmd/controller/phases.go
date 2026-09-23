package main

import (
	"fmt"

	"github.com/myers/drawbar/pkg/types"
)

// workflowStep is one step of the workflow file after action expansion.
type workflowStep struct {
	ID    string // the step's id:, or the auto ID step-<index>
	If    string // the step's raw if: expression
	Specs []types.StepSpec
}

// orderStepPhases takes one workflowStep per workflow step, in workflow order
// (a step that expanded to nothing still needs its entry, or later indices
// shift), and flattens them into run order: every pre
// spec, then every main spec, then every post spec with the workflow steps
// reversed, as act does. It also returns, for each spec, the index of the
// Gitea step it reports against. Gitea's step list is the workflow's steps
// and nothing else (act_runner's reporter is the reference), so main specs
// report against their workflow step's index, and pre and post specs get -1:
// their output falls into Gitea's "Set up job" and "Complete job".
//
// Each spec's Group is the workflow step's ID. The first main spec carries
// that ID itself and the step's if:; the entrypoint skips the rest of the
// group when it didn't run.
func orderStepPhases(steps []workflowStep) ([]types.StepSpec, []int) {
	var pre, main, post []types.StepSpec
	var mainReport []int
	var postGroups [][]types.StepSpec

	for idx, ws := range steps {
		var nPre, nMain, nPost int
		var groupPost []types.StepSpec
		for _, spec := range ws.Specs {
			spec.Group = ws.ID
			switch spec.Stage {
			case types.StagePre:
				spec.ID = numberedID(ws.ID+"-pre", nPre)
				if ws.If != "" {
					spec.If = ws.If
				}
				nPre++
				pre = append(pre, spec)
			case types.StagePost:
				spec.ID = numberedID(ws.ID+"-post", nPost)
				nPost++
				groupPost = append(groupPost, spec)
			default:
				spec.ID = numberedID(ws.ID, nMain)
				spec.If = ""
				if nMain == 0 {
					spec.If = ws.If
				}
				nMain++
				main = append(main, spec)
				mainReport = append(mainReport, idx)
			}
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

	report := make([]int, 0, len(ordered))
	for range pre {
		report = append(report, -1)
	}
	report = append(report, mainReport...)
	for range post {
		report = append(report, -1)
	}
	return ordered, report
}

// numberedID returns base for the first spec of a kind and base-<n> after.
func numberedID(base string, n int) string {
	if n == 0 {
		return base
	}
	return fmt.Sprintf("%s-%d", base, n)
}
