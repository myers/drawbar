package types

import "strings"

// Debug mode (#39), as on GitHub: a repository secret or variable named
// ACTIONS_STEP_DEBUG or ACTIONS_RUNNER_DEBUG set to "true" turns it on
// for the job. drawbar then shows ::debug:: lines, sets RUNNER_DEBUG=1 in
// every step's environment, and makes ${{ runner.debug }} evaluate to
// '1' (empty otherwise). Tools don't change on their own; a workflow opts
// in, e.g. `CARGO_TERM_VERBOSE: ${{ runner.debug == '1' }}`.

// debugSwitches are the names that turn debug mode on.
var debugSwitches = []string{"ACTIONS_STEP_DEBUG", "ACTIONS_RUNNER_DEBUG"}

// DebugEnabled reports whether the job's secrets or variables turn debug
// mode on.
func DebugEnabled(secrets, vars map[string]string) bool {
	for _, m := range []map[string]string{secrets, vars} {
		for _, name := range debugSwitches {
			if strings.EqualFold(strings.TrimSpace(m[name]), "true") {
				return true
			}
		}
	}
	return false
}

// RunnerContext is the runner context drawbar evaluates expressions
// with; debug is DebugEnabled's answer for the job.
func RunnerContext(debug bool) map[string]any {
	d := ""
	if debug {
		d = "1"
	}
	return map[string]any{"os": "linux", "arch": "x64", "name": "drawbar", "temp": "/tmp", "debug": d}
}
