package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/myers/drawbar/pkg/types"
)

const (
	shimDir    = "/shim"
	actionsDir = "/actions"
)

// runCommand is the function used to execute commands. Tests can override it.
var runCommand = func(cmd *exec.Cmd) error { return cmd.Run() }

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "setup":
		if len(os.Args) < 3 {
			usage()
		}
		if err := runSetup(os.Args[2], actionsDir, shimDir); err != nil {
			fmt.Fprintf(os.Stderr, "setup error: %v\n", err)
			os.Exit(1)
		}
	case "run":
		if len(os.Args) < 3 {
			usage()
		}
		if !runEntrypoint(os.Args[2], shimDir) {
			os.Exit(1)
		}
	case "tail":
		args, err := parseTailArgs(os.Args[2:])
		if err != nil {
			fmt.Fprintf(os.Stderr, "tail: %v\n", err)
			os.Exit(1)
		}
		// Wire SIGINT/SIGTERM into ctx cancellation so the kubelet's
		// graceful shutdown signal exits the long-lived follow tail
		// cleanly. The native sidecar receives SIGTERM after the main
		// runner container exits; runTail returns ctx.Err() on cancel,
		// which is fine to silence here.
		ctx, stop := signal.NotifyContext(context.Background(),
			syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := runTail(ctx, args, os.Stdout); err != nil &&
			!errors.Is(err, context.Canceled) {
			fmt.Fprintf(os.Stderr, "tail: %v\n", err)
			os.Exit(1)
		}
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, "usage:\n")
	fmt.Fprintf(os.Stderr, "  entrypoint setup <manifest.json>             # init: fetch action sources into /actions/\n")
	fmt.Fprintf(os.Stderr, "  entrypoint run <manifest.json>               # runner: execute steps\n")
	fmt.Fprintf(os.Stderr, "  entrypoint tail [--once] [--skip N] <path>   # stream JSONL lines from a file to stdout\n")
	os.Exit(1)
}

// runEntrypoint executes all steps in the manifest. Returns true on success.
func runEntrypoint(manifestPath, workDir string) bool {
	manifest, err := loadManifest(manifestPath)
	if err != nil {
		fmt.Fprintf(stderr(), "error: %v\n", err)
		return false
	}

	// Everything from here on reaches the controller as tagged lines.
	jobLog = newStepLog(os.Stderr)
	nameMask = newSecretMask(manifest.Context)
	defer func() { jobLog, nameMask = nil, nil }()

	stateFile, err := os.OpenFile(filepath.Join(workDir, "state.jsonl"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintf(stderr(), "error opening state file: %v\n", err)
		return false
	}
	defer stateFile.Close()

	// Steps' if:, scripts, env: and with: are evaluated here, just before
	// each step runs (#21).
	exprs, err := newExprState(manifest.Context, manifest.Frames)
	if err != nil {
		fmt.Fprintf(stderr(), "error: %v\n", err)
		return false
	}
	// The job's env:, evaluated, replaces its raw values in the base env
	// (unless drawbar set a variable of the same name).
	if manifest.Context != nil {
		for k, raw := range manifest.Context.Env {
			if v, ok := manifest.BaseEnv[k]; ok && v == raw {
				manifest.BaseEnv[k] = exprs.jobEnv[k]
			}
		}
	}

	// Check if any step has a runtime condition — if so, we must continue
	// past failures to let later steps evaluate their conditions.
	hasRuntimeConditions := false
	for _, step := range manifest.Steps {
		if step.If != "" || step.PartIf != "" || step.Frame != "" && manifest.Frames[step.Frame].If != "" {
			hasRuntimeConditions = true
			break
		}
	}

	accumulatedEnv := make(map[string]string)
	accumulatedPaths := []string{}
	stepResults := make(map[string]StepResult)
	// groupState holds what each step group saved via GITHUB_STATE, handed
	// to its later specs as STATE_* (actions/checkout's post step reads
	// STATE_isPost to know it is the cleanup and not a second checkout).
	groupState := make(map[string]map[string]string)
	overallSuccess := true
	hadFailure := false

	// Workflow steps using a local action whose post stage the controller
	// scheduled; any other local action with a post: script fails.
	localPosts := make(map[string]bool)
	for _, step := range manifest.Steps {
		if step.LocalAction != "" && step.Stage == types.StagePost {
			localPosts[step.Group] = true
		}
	}

	mtimesRestored := false
	for i, step := range manifest.Steps {
		// Refresh /workspace/<path> -> /cache/<path> symlinks before every
		// step. The previous step (most often actions/checkout) may have
		// recreated cached directories; this re-establishes the symlinks
		// idempotently and merges any fresh contents into the cache.
		if len(manifest.CachePaths) > 0 {
			if err := mirrorCachePaths(workspaceRoot, cacheMirrorRoot, manifest.CachePaths); err != nil {
				fmt.Fprintf(stderr(), "cache mirror fatal: %v\n", err)
				os.Exit(1)
			}
			// Once a checkout is in place, give its unchanged files the
			// mtimes the cached outputs were built against (#38).
			if !mtimesRestored {
				mtimesRestored = restoreMtimesLogged()
			}
		}

		// The env context of the job's scope: its env: and what earlier
		// steps wrote to GITHUB_ENV.
		jobEnv := mergeMaps(exprs.jobEnv, accumulatedEnv)

		// A name: is evaluated before the step's first event and line,
		// its secrets masked (#35).
		step.Name = displayName(step.Name, step.NameExpr, lowerLabel(i, step), func(string) (string, error) {
			return exprs.name(step, jobEnv)
		})

		// A group's later specs (an action's post, a composite's later
		// parts) run only if its first main spec ran.
		if leaderSkipped(step, stepResults) {
			writeState(stateFile, stepEvent("skip", i, step, 0))
			continue
		}

		// Evaluate runtime if: condition.
		if step.If != "" {
			shouldRun, err := exprs.condition(step.If, jobEnv)
			if err != nil {
				fmt.Fprintf(stderr(), "warning: failed to evaluate if condition for %s: %v\n", lowerLabel(i, step), err)
				shouldRun = false
			}
			if !shouldRun {
				writeState(stateFile, stepEvent("skip", i, step, 0))
				fmt.Fprintf(stderr(), "%s skipped (condition: %s)\n", stepLabel(i, step), step.If)
				continue
			}
		}

		// If a previous step failed and this step has no condition,
		// the default implicit condition is success() — skip it.
		if hadFailure && step.If == "" && step.PartIf == "" {
			writeState(stateFile, stepEvent("skip", i, step, 0))
			continue
		}

		// Write step start event; the step's lines are tagged with it from
		// here on.
		writeState(stateFile, stepEvent("start", i, step, 0))
		jobLog.setStep(reportIndex(i, step))

		// Evaluate the step's expressions. One that doesn't evaluate fails
		// the step; a composite part whose own if: is false does nothing.
		in, exprErr := exprs.prepare(step, jobEnv)
		if exprErr == nil && in.partSkip {
			fmt.Fprintf(stderr(), "%s skipped (condition: %s)\n", stepLabel(i, step), in.skipIf)
			stepResults[step.ID] = StepResult{Outputs: map[string]string{}}
			writeState(stateFile, stepEvent("end", i, step, 0))
			continue
		}

		// Set up per-step files.
		outputFile := filepath.Join(workDir, fmt.Sprintf("output-%d", i))
		envFile := filepath.Join(workDir, fmt.Sprintf("env-%d", i))
		pathFile := filepath.Join(workDir, fmt.Sprintf("path-%d", i))
		stateStepFile := filepath.Join(workDir, fmt.Sprintf("state-%d", i))
		summaryFile := filepath.Join(workDir, fmt.Sprintf("summary-%d", i))

		// Create empty files so steps can append.
		for _, f := range []string{outputFile, envFile, pathFile, stateStepFile, summaryFile} {
			if err := os.WriteFile(f, nil, 0o644); err != nil {
				fmt.Fprintf(stderr(), "error creating step file %s: %v\n", f, err)
				return false
			}
		}

		// Build environment: base + accumulated + step-specific.
		env := buildStepEnv(manifest.BaseEnv, accumulatedEnv, in.env, accumulatedPaths)
		env["GITHUB_OUTPUT"] = outputFile
		env["FORGEJO_OUTPUT"] = outputFile
		env["GITHUB_ENV"] = envFile
		env["FORGEJO_ENV"] = envFile
		env["GITHUB_PATH"] = pathFile
		env["FORGEJO_PATH"] = pathFile
		env["GITHUB_STATE"] = stateStepFile
		env["FORGEJO_STATE"] = stateStepFile
		env["GITHUB_STEP_SUMMARY"] = summaryFile
		env["FORGEJO_STEP_SUMMARY"] = summaryFile
		env["GITHUB_WORKSPACE"] = "/workspace"
		env["FORGEJO_WORKSPACE"] = "/workspace"
		env["RUNNER_TEMP"] = "/tmp"
		for k, v := range groupState[step.Group] {
			env["STATE_"+k] = v
		}

		// Execute the step.
		// Apply per-step timeout if configured.
		stepCtx := context.Background()
		var cancelTimeout context.CancelFunc
		if step.TimeoutMinutes > 0 {
			stepCtx, cancelTimeout = context.WithTimeout(stepCtx,
				time.Duration(step.TimeoutMinutes*float64(time.Minute)))
		}

		var exitCode int
		run := step
		run.Command, run.With = in.command, in.with
		switch {
		case exprErr != nil:
			fmt.Fprintf(stderr(), "error: %s: evaluating expressions: %v\n", lowerLabel(i, step), exprErr)
			exitCode = 1
		case in.workDir != "" && step.LocalAction == "":
			if err := checkWorkDir(in.workDir); err != nil {
				fmt.Fprintf(stderr(), "error: %s: %v\n", lowerLabel(i, step), err)
				exitCode = 1
				break
			}
			run.WorkDir = in.workDir
			exitCode = executeStep(stepCtx, run, env)
		case step.LocalAction != "":
			exitCode = runLocalActionStep(stepCtx, run, env, manifest.Context, localPosts[step.Group])
		default:
			exitCode = executeStep(stepCtx, run, env)
		}

		if cancelTimeout != nil {
			cancelTimeout()
		}

		// Read outputs from the step.
		outputs, _ := parseEnvFile(outputFile)
		newEnv, _ := parseEnvFile(envFile)
		newPaths, _ := parsePaths(pathFile)

		// Accumulate state for next steps.
		for k, v := range newEnv {
			accumulatedEnv[k] = v
		}
		if step.Group != "" {
			saved, _ := parseEnvFile(stateStepFile)
			if len(saved) > 0 && groupState[step.Group] == nil {
				groupState[step.Group] = make(map[string]string)
			}
			for k, v := range saved {
				groupState[step.Group][k] = v
			}
		}
		accumulatedPaths = append(accumulatedPaths, newPaths...)

		// Record result.
		if outputs == nil {
			outputs = make(map[string]string)
		}
		stepResults[step.ID] = StepResult{
			ExitCode: exitCode,
			Outputs:  outputs,
		}

		// Record the result for later steps' steps.* and failure().
		if err := exprs.record(step, exitCode, outputs, mergeMaps(exprs.jobEnv, accumulatedEnv)); err != nil {
			fmt.Fprintf(stderr(), "error: %s: %v\n", lowerLabel(i, step), err)
			if exitCode == 0 {
				exitCode = 1
				stepResults[step.ID] = StepResult{ExitCode: exitCode, Outputs: outputs}
			}
		}
		// continue-on-error masks the failure: job status stays "success".
		if exitCode != 0 && !step.ContinueOnError {
			exprs.setJobStatus("failure")
		}

		// Say why the step failed, then end it: the message is the step's.
		if exitCode != 0 {
			if step.ContinueOnError {
				fmt.Fprintf(stderr(), "%s failed with exit code %d (continue-on-error)\n", stepLabel(i, step), exitCode)
			} else {
				fmt.Fprintf(stderr(), "%s failed with exit code %d\n", stepLabel(i, step), exitCode)
			}
		}
		writeState(stateFile, stepEvent("end", i, step, exitCode))

		if exitCode != 0 && !step.ContinueOnError {
			hadFailure = true
			overallSuccess = false
			if !hasRuntimeConditions {
				// No runtime conditions — break immediately (old behavior).
				break
			}
			// Continue to let subsequent steps with if: conditions evaluate.
		}
	}

	// Record the sources' mtimes beside the outputs built from them, for
	// the next job restoring this cache (#38).
	if len(manifest.CachePaths) > 0 {
		recordMtimesLogged()
		// Write the cache back before the controller snapshots it.
		if err := syncFilesystem(cacheMirrorRoot); err != nil {
			fmt.Fprintf(stderr(), "warning: failed to sync %s before the snapshot: %v\n", cacheMirrorRoot, err)
		}
	}

	// Write final results.
	resultsData, err := json.MarshalIndent(stepResults, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr(), "error marshaling results: %v\n", err)
	} else {
		if err := os.WriteFile(filepath.Join(workDir, "results.json"), resultsData, 0o644); err != nil {
			fmt.Fprintf(stderr(), "warning: failed to write results.json: %v\n", err)
		}
	}

	return overallSuccess
}

// stepEvent builds a state event for manifest step i, carrying the forge
// step it reports against so the controller needn't know the manifest order.
func stepEvent(kind string, i int, step StepDef, exitCode int) StateEvent {
	return StateEvent{
		Event:    kind,
		Step:     i,
		Name:     step.Name,
		ExitCode: exitCode,
		Time:     time.Now().UTC().Format(time.RFC3339Nano),
		Report:   step.Report,
		Partial:  step.Partial,
	}
}

// stepLabel names manifest step i in the job log: "Step <i> (<name>)", or
// "Step <i>" for a step without a name, never with empty parentheses (#25).
func stepLabel(i int, step StepDef) string {
	if step.Name == "" {
		return fmt.Sprintf("Step %d", i)
	}
	return fmt.Sprintf("Step %d (%s)", i, step.Name)
}

// lowerLabel is stepLabel inside a sentence.
func lowerLabel(i int, step StepDef) string {
	return "s" + stepLabel(i, step)[1:]
}

// reportIndex is the forge step manifest step i reports against.
func reportIndex(i int, step StepDef) int {
	if step.Report != nil {
		return *step.Report
	}
	return i
}

// leaderSkipped reports whether step belongs to a group whose first main
// spec (the one whose ID is the group's) did not run. Pre specs run before
// the leader, so they never depend on it.
func leaderSkipped(step StepDef, results map[string]StepResult) bool {
	if step.Group == "" || step.ID == step.Group || step.Stage == types.StagePre {
		return false
	}
	_, ran := results[step.Group]
	return !ran
}

func buildStepEnv(base, accumulated, stepEnv map[string]string, extraPaths []string) map[string]string {
	env := make(map[string]string)

	// Start with current process env (includes system PATH etc.).
	for _, e := range os.Environ() {
		if idx := strings.IndexByte(e, '='); idx > 0 {
			env[e[:idx]] = e[idx+1:]
		}
	}

	// Layer: base env from manifest.
	for k, v := range base {
		env[k] = v
	}

	// Layer: accumulated env from previous steps ($GITHUB_ENV).
	for k, v := range accumulated {
		env[k] = v
	}

	// Layer: step-specific env.
	for k, v := range stepEnv {
		env[k] = v
	}

	// Prepend accumulated paths.
	if len(extraPaths) > 0 {
		currentPath := env["PATH"]
		env["PATH"] = strings.Join(extraPaths, ":") + ":" + currentPath
	}

	return env
}

func executeStep(ctx context.Context, step StepDef, env map[string]string) int {
	var cmd *exec.Cmd

	if len(step.Args) > 0 {
		// Direct exec mode: no shell involved, immune to injection.
		cmd = exec.CommandContext(ctx, step.Args[0], step.Args[1:]...)
	} else {
		// Shell mode for run: steps.
		argv, cleanup, err := shellCommand(step.Shell, step.Command, env["RUNNER_TEMP"])
		if err != nil {
			fmt.Fprintf(stderr(), "error: %v\n", err)
			return 1
		}
		defer cleanup()
		cmd = exec.CommandContext(ctx, argv[0], argv[1:]...)
	}

	cmd.Dir = step.WorkDir
	if cmd.Dir == "" {
		cmd.Dir = "/workspace"
	}

	// Set environment.
	cmd.Env = make([]string, 0, len(env))
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	// The step's output goes to the job's log, tagged (#24); outside a job
	// (tests), straight to ours.
	var err error
	if jobLog != nil {
		err = jobLog.run(cmd)
	} else {
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		err = runCommand(cmd)
	}
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			fmt.Fprintf(stderr(), "Step timed out after %.1f minutes\n", step.TimeoutMinutes)
			return 1
		}
		if exitErr, ok := err.(*exec.ExitError); ok {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(stderr(), "exec error: %v\n", err)
		return 1
	}
	return 0
}

func writeState(f *os.File, event StateEvent) {
	data, err := json.Marshal(event)
	if err != nil {
		fmt.Fprintf(stderr(), "warning: failed to marshal state event: %v\n", err)
		return
	}
	f.Write(data)
	f.WriteString("\n")
	f.Sync()
}
