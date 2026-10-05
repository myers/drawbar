package types

import "testing"

func TestDebugEnabled(t *testing.T) {
	cases := []struct {
		name          string
		secrets, vars map[string]string
		want          bool
	}{
		{"nothing", nil, nil, false},
		{"step debug secret", map[string]string{"ACTIONS_STEP_DEBUG": "true"}, nil, true},
		{"step debug var", nil, map[string]string{"ACTIONS_STEP_DEBUG": "true"}, true},
		{"runner debug secret", map[string]string{"ACTIONS_RUNNER_DEBUG": "true"}, nil, true},
		{"runner debug var", nil, map[string]string{"ACTIONS_RUNNER_DEBUG": "TRUE"}, true},
		{"false", nil, map[string]string{"ACTIONS_STEP_DEBUG": "false"}, false},
		{"other value", map[string]string{"ACTIONS_STEP_DEBUG": "1"}, nil, false},
		{"other name", nil, map[string]string{"RUNNER_DEBUG": "true"}, false},
	}
	for _, c := range cases {
		if got := DebugEnabled(c.secrets, c.vars); got != c.want {
			t.Errorf("%s: DebugEnabled = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestBuildEvalEnv_RunnerDebug(t *testing.T) {
	on := (&EvalContext{Vars: map[string]string{"ACTIONS_STEP_DEBUG": "true"}}).BuildEvalEnv()
	if got := on.Runner["debug"]; got != "1" {
		t.Errorf("runner.debug with debug on = %q, want \"1\"", got)
	}
	off := (&EvalContext{}).BuildEvalEnv()
	if got := off.Runner["debug"]; got != "" {
		t.Errorf("runner.debug with debug off = %q, want empty", got)
	}
}
