package workflow

import (
	"testing"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestParseTask(t *testing.T) {
	payload := []byte(`name: Test
on: [push]
jobs:
  hello:
    runs-on: ubuntu-latest
    steps:
      - run: echo "hello world"
      - run: echo "second step"
`)

	task := &runnerv1.Task{
		Id:              1,
		WorkflowPayload: payload,
	}

	parsed, err := ParseTask(task)
	require.NoError(t, err)

	assert.Equal(t, "hello", parsed.JobID)
	assert.Equal(t, []string{"ubuntu-latest"}, parsed.RunsOn)
	assert.Len(t, parsed.Steps, 2)
	assert.Equal(t, `echo "hello world"`, parsed.Steps[0].Run)
	assert.Equal(t, `echo "second step"`, parsed.Steps[1].Run)
}

func TestParseTask_EmptyPayload(t *testing.T) {
	task := &runnerv1.Task{Id: 1}
	_, err := ParseTask(task)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "empty workflow payload")
}

func TestParseTask_InvalidYAML(t *testing.T) {
	task := &runnerv1.Task{
		Id:              1,
		WorkflowPayload: []byte("not: valid: yaml: ["),
	}
	_, err := ParseTask(task)
	assert.Error(t, err)
}

func TestParseTask_WithName(t *testing.T) {
	payload := []byte(`name: Build
on: [push]
jobs:
  build:
    name: Build Project
    runs-on: ubuntu-latest
    steps:
      - run: make build
`)

	task := &runnerv1.Task{
		Id:              1,
		WorkflowPayload: payload,
	}

	parsed, err := ParseTask(task)
	require.NoError(t, err)
	assert.Equal(t, "build", parsed.JobID)
	assert.Equal(t, "Build Project", parsed.Name)
	assert.Equal(t, "make build", parsed.Steps[0].Run)
}

// Gitea expands a matrix server-side and sends each leg as its own task,
// with strategy.matrix narrowed to that leg's values (one per key, includes
// merged in). The leg's values are the matrix context, and fail-fast and
// max-parallel the strategy context (#22).
func TestParseTask_MatrixLeg(t *testing.T) {
	payload := []byte(`name: M
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    strategy:
      fail-fast: false
      max-parallel: 2
      matrix:
        os: [linux]
        n: [2]
        cfg: [{deep: yes}]
    steps:
      - run: echo ${{ matrix.os }}
`)
	parsed, err := ParseTask(&runnerv1.Task{Id: 1, WorkflowPayload: payload})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"os": "linux", "n": 2, "cfg": map[string]any{"deep": "yes"}}, parsed.Matrix)
	assert.Equal(t, map[string]any{"fail-fast": false, "max-parallel": 2}, parsed.Strategy)
}

func TestParseTask_NoMatrix(t *testing.T) {
	payload := []byte(`on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: true
`)
	parsed, err := ParseTask(&runnerv1.Task{Id: 1, WorkflowPayload: payload})
	require.NoError(t, err)
	assert.Empty(t, parsed.Matrix)
	assert.Empty(t, parsed.Strategy)
}

func taskWithEvent(t *testing.T, payload, eventName string, event map[string]any) *runnerv1.Task {
	t.Helper()
	ev, err := structpb.NewStruct(event)
	require.NoError(t, err)
	return &runnerv1.Task{
		Id:              1,
		WorkflowPayload: []byte(payload),
		Context: &structpb.Struct{Fields: map[string]*structpb.Value{
			"event_name": structpb.NewStringValue(eventName),
			"event":      structpb.NewStructValue(ev),
		}},
	}
}

const dispatchWorkflow = `on:
  workflow_dispatch:
    inputs:
      who: {type: string}
      flag: {type: boolean, default: "false"}
      level: {type: choice, options: [low, high], default: low}
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ inputs.who }}
`

// A workflow_dispatch's inputs are the event's inputs, over the declared
// defaults, with booleans as booleans, like act_runner's (#22).
func TestParseTask_DispatchInputs(t *testing.T) {
	task := taskWithEvent(t, dispatchWorkflow, "workflow_dispatch", map[string]any{
		"inputs": map[string]any{"who": "octo", "flag": "true"},
	})
	parsed, err := ParseTask(task)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"who": "octo", "flag": true, "level": "low"}, parsed.Inputs)
}

func TestParseTask_InputsOnlyForDispatchAndCall(t *testing.T) {
	task := taskWithEvent(t, dispatchWorkflow, "push", map[string]any{
		"inputs": map[string]any{"who": "octo"},
	})
	parsed, err := ParseTask(task)
	require.NoError(t, err)
	assert.Empty(t, parsed.Inputs)
}

func TestParseTask_CallInputs(t *testing.T) {
	payload := `on:
  workflow_call:
    inputs:
      who: {type: string, default: nobody}
      n: {type: number}
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ inputs.who }}
`
	task := taskWithEvent(t, payload, "workflow_call", map[string]any{
		"inputs": map[string]any{"n": "3"},
	})
	parsed, err := ParseTask(task)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"who": "nobody", "n": "3"}, parsed.Inputs)
}

// defaults.run: the job's shell and working-directory each win over the
// workflow's, field by field (#23).
func TestParseTask_RunDefaults(t *testing.T) {
	payload := []byte(`on: push
defaults:
  run:
    shell: bash
    working-directory: sub
jobs:
  j:
    runs-on: x
    defaults:
      run:
        working-directory: sub/deeper
    steps:
      - run: pwd
`)
	parsed, err := ParseTask(&runnerv1.Task{WorkflowPayload: payload})
	require.NoError(t, err)
	assert.Equal(t, "bash", parsed.RunDefaults.Shell)
	assert.Equal(t, "sub/deeper", parsed.RunDefaults.WorkingDirectory)

	parsed, err = ParseTask(&runnerv1.Task{WorkflowPayload: []byte(`on: push
jobs:
  j:
    runs-on: x
    steps:
      - run: pwd
`)})
	require.NoError(t, err)
	assert.Equal(t, "", parsed.RunDefaults.Shell)
	assert.Equal(t, "", parsed.RunDefaults.WorkingDirectory)
}
