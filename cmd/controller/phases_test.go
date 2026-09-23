package main

import (
	"testing"

	"github.com/myers/drawbar/pkg/types"
	"github.com/stretchr/testify/assert"
)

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

	ordered, report := orderStepPhases(steps)

	var names, ids, groups []string
	for _, s := range ordered {
		names = append(names, s.Name)
		ids = append(ids, s.ID)
		groups = append(groups, s.Group)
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
	assert.Equal(t, []int{-1, 0, 1, 2, 3, 3, 5, -1, -1}, report)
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

	ordered, _ := orderStepPhases(steps)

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
