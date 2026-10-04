package k8s

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"github.com/myers/drawbar/pkg/reporter"
	"github.com/myers/drawbar/pkg/types"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// LogStreamer opens a log stream for a container.
type LogStreamer interface {
	StreamLogs(ctx context.Context, namespace, pod, container string) (io.ReadCloser, error)
}

const defaultLogErrorTerminationTimeout = 30 * time.Second

// WatchConfig controls polling behavior.
type WatchConfig struct {
	PollInterval time.Duration
	Streamer     LogStreamer                // optional; defaults to K8sLogStreamer
	CommandProc  *reporter.CommandProcessor // optional; if set, parses workflow commands from log lines
	// LogErrorTerminationTimeout bounds the wait for the runner container
	// to reach Terminated after the log stream ends — both on a non-EOF
	// error (mid-stream apiserver disconnect) and on clean EOF (container
	// exit, where the kubelet may not have propagated Terminated to the
	// apiserver yet). Zero falls back to defaultLogErrorTerminationTimeout.
	LogErrorTerminationTimeout time.Duration

	// When a job pod that can't make progress is given up on (#28), so it
	// fails with a reason instead of holding its requests until the Job's
	// activeDeadlineSeconds. Zero values fall back to the defaults in
	// WatchJob; the lower-level waits take them as given.
	//
	// ImagePullTimeout is how long any container's image pull may keep
	// failing (ErrImagePull, ImagePullBackOff) before the job fails.
	ImagePullTimeout time.Duration
	// CrashLoopRestarts is how many restarts a crash-looping container (a
	// service sidecar, in practice) gets before the job fails.
	CrashLoopRestarts int32
	// UnschedulableTimeout is how long the pod may stay unschedulable
	// (Insufficient memory, ...), or the Job podless (a ResourceQuota
	// refusing its pod), before the job fails. Keep it long enough for
	// another job's resources to free.
	UnschedulableTimeout time.Duration
}

// DefaultWatchConfig returns production defaults.
func DefaultWatchConfig() WatchConfig {
	return WatchConfig{
		PollInterval:               500 * time.Millisecond,
		LogErrorTerminationTimeout: defaultLogErrorTerminationTimeout,
		ImagePullTimeout:           DefaultImagePullTimeout,
		CrashLoopRestarts:          DefaultCrashLoopRestarts,
		UnschedulableTimeout:       DefaultUnschedulableTimeout,
	}
}

// K8sLogStreamer implements LogStreamer using the k8s log API.
type K8sLogStreamer struct {
	Client kubernetes.Interface
}

func (l *K8sLogStreamer) StreamLogs(ctx context.Context, namespace, pod, container string) (io.ReadCloser, error) {
	return l.Client.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{
		Container: container,
		Follow:    true,
	}).Stream(ctx)
}

// WatchJob monitors the runner container, streams logs, and tracks step state
// from the entrypoint's state.jsonl, read through the state-agent container's
// log (pods/log). It never execs into the pod.
func WatchJob(ctx context.Context, client kubernetes.Interface, namespace, jobName string, rep *reporter.Reporter, cfg WatchConfig) (runnerv1.Result, error) {
	streamer := cfg.Streamer
	if streamer == nil {
		streamer = &K8sLogStreamer{Client: client}
	}
	return watchJobWith(ctx, client, streamer, namespace, jobName, rep, cfg)
}

func watchJobWith(ctx context.Context, client kubernetes.Interface, streamer LogStreamer, namespace, jobName string, rep *reporter.Reporter, cfg WatchConfig) (runnerv1.Result, error) {
	if cfg.PollInterval == 0 {
		cfg.PollInterval = 500 * time.Millisecond
	}
	if cfg.LogErrorTerminationTimeout == 0 {
		cfg.LogErrorTerminationTimeout = defaultLogErrorTerminationTimeout
	}
	if cfg.ImagePullTimeout == 0 {
		cfg.ImagePullTimeout = DefaultImagePullTimeout
	}
	if cfg.CrashLoopRestarts == 0 {
		cfg.CrashLoopRestarts = DefaultCrashLoopRestarts
	}
	if cfg.UnschedulableTimeout == 0 {
		cfg.UnschedulableTimeout = DefaultUnschedulableTimeout
	}

	// Wait for the pod.
	podName, err := waitForPod(ctx, client, namespace, jobName, cfg, rep)
	if err != nil {
		return runnerv1.Result_RESULT_FAILURE, fmt.Errorf("waiting for pod: %w", err)
	}
	slog.Info("pod created", "pod", podName, "job", jobName)

	// Wait for the runner container to start.
	if err := waitForContainerRunning(ctx, client, namespace, podName, "runner", cfg, rep); err != nil {
		return runnerv1.Result_RESULT_FAILURE, fmt.Errorf("waiting for runner container: %w", err)
	}
	slog.Info("runner container started", "pod", podName)

	// Stream logs from the runner container.
	logDone := make(chan error, 1)
	go func() {
		logDone <- streamLogs(ctx, streamer, namespace, podName, "runner", rep, cfg.CommandProc)
	}()

	// Stream step-state events via the entrypoint tail subcommand.
	type streamResult struct {
		offset int
		err    error
	}
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	stateDone := make(chan streamResult, 1)
	go func() {
		off, sErr := streamStateFileWith(streamCtx, streamer, namespace, podName, rep)
		stateDone <- streamResult{offset: off, err: sErr}
	}()

	// Wait for log streaming to finish. streamLogs returns nil on EOF (the
	// expected "container exited" path) and a non-EOF error on any read
	// failure mid-stream — apiserver GOAWAY, network reset, watch closed.
	// The latter does not imply the container exited; the runner may still
	// be running.
	logErr := <-logDone

	// stopAndDrain cancels the live state streamer and awaits its result.
	// No separate post-exit drain step is needed: the state-agent
	// streams via the kubelet log endpoint, which buffers content even
	// after the container exits — so the live stream naturally reads
	// trailing events through EOF. See bug 026.
	stopAndDrain := func() {
		cancelStream()
		<-stateDone
	}

	// Wait (bounded) for the runner container to reach Terminated BEFORE
	// cancelling the state stream. The wait runs on both log-stream paths:
	//
	//   - non-EOF error: the container may still be running mid-stream;
	//     without the wait, getContainerResult would race the kubelet and
	//     report "runner container status not found" on a healthy job.
	//   - clean EOF: the container has exited, but the kubelet's pod-status
	//     update with Terminated may not have hit the apiserver yet —
	//     bug 023. A naive read would see Running and report failure.
	//
	// The state goroutine consumes the state-agent sidecar's log stream
	// live during the wait. Because the agent's logs are buffered by the
	// kubelet, any state event the agent emitted before its own exit is
	// still readable here through EOF — no separate drain step needed.
	// Bug 026.
	if logErr != nil && !errors.Is(logErr, io.EOF) {
		slog.Warn("log stream ended before EOF, waiting for container to terminate",
			"pod", podName, "err", logErr)
	}
	if waitErr := waitForContainerTerminated(ctx, client, namespace, podName, "runner", cfg.LogErrorTerminationTimeout, cfg.PollInterval); waitErr != nil {
		stopAndDrain()
		return runnerv1.Result_RESULT_FAILURE, fmt.Errorf("waiting for container after log stream end: %w", waitErr)
	}

	stopAndDrain()

	// Determine result from container exit code.
	result, err := getContainerResult(ctx, client, namespace, podName)
	if err != nil {
		return runnerv1.Result_RESULT_FAILURE, err
	}

	return result, nil
}

// streamStateFileWith reads state events from the state-agent sidecar's
// stdout (via the kubelet log endpoint) and routes each newline-terminated
// state event into rep. The state-agent runs `/shim/entrypoint tail
// /shim/state.jsonl` for the lifetime of the pod and emits each line on
// stdout; we just consume that stream.
//
// Why logs instead of exec:
//   - The log endpoint is buffered by the kubelet, so events emitted right
//     before a container exits are still readable afterwards — no race
//     between the runner finishing and our reader catching up. This is
//     specifically the bug 026 fix.
//   - One reader, no reconnect logic, no exec-into-dying-container failure
//     mode. We were doing it ourselves for exec; the kubelet already
//     handles it for logs.
//   - The agent is a native sidecar (RestartPolicy=Always on an init
//     container, k8s 1.29+), so it stays alive until termination signal
//     after the runner exits.
//
// Returns the count of newline-terminated lines successfully processed
// (whether routed or skipped as malformed) — kept on the signature
// for symmetry with the previous exec-based version, even though the
// reconnect path no longer needs it.
func streamStateFileWith(ctx context.Context, streamer LogStreamer, namespace, podName string, rep *reporter.Reporter) (int, error) {
	stream, err := streamer.StreamLogs(ctx, namespace, podName, "state-agent")
	if err != nil {
		return 0, fmt.Errorf("opening state-agent log stream: %w", err)
	}
	defer stream.Close()

	lastOffset := 0
	reader := bufio.NewReader(stream)
	for {
		line, rErr := reader.ReadString('\n')
		if rErr == nil && len(line) > 0 {
			trimmed := strings.TrimRight(line, "\n\r")
			if trimmed == "" {
				lastOffset++
				continue
			}
			var ev types.StateEvent
			if jErr := json.Unmarshal([]byte(trimmed), &ev); jErr != nil {
				slog.Debug("skipping malformed state event",
					"line", trimmed, "err", jErr)
				lastOffset++
				continue
			}
			routeStateEvent(ev, rep)
			lastOffset++
			continue
		}
		if errors.Is(rErr, io.EOF) {
			return lastOffset, nil
		}
		if errors.Is(rErr, context.Canceled) ||
			errors.Is(rErr, context.DeadlineExceeded) {
			return lastOffset, rErr
		}
		return lastOffset, rErr
	}
}

// streamLogs follows container logs and routes each line to the reporter.
// If cmdProc is non-nil, workflow commands (::add-mask::, ::debug::, etc.) are
// parsed and handled before the line is sent to the reporter.
//
// A line the entrypoint tagged (types.FormatLogLine) goes to the step it
// names, with the time it was produced (#24). An untagged line goes to the
// step running by the state events seen so far, stamped now.
func streamLogs(ctx context.Context, streamer LogStreamer, namespace, podName, container string, rep *reporter.Reporter, cmdProc *reporter.CommandProcessor) error {
	stream, err := streamer.StreamLogs(ctx, namespace, podName, container)
	if err != nil {
		return fmt.Errorf("opening log stream for %s: %w", container, err)
	}
	defer stream.Close()

	reader := bufio.NewReader(stream)
	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			routeLogLine(strings.TrimRight(line, "\n\r"), rep, cmdProc)
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// routeLogLine hands one line of the runner's log to the reporter.
func routeLogLine(line string, rep *reporter.Reporter, cmdProc *reporter.CommandProcessor) {
	at, step, content, tagged := types.ParseLogLine(line)
	if !tagged {
		content = line
	}
	if cmdProc != nil {
		processed := cmdProc.ProcessLine(content)
		if processed == nil {
			return
		}
		content = *processed
	}
	if tagged {
		rep.AddStepLog(step, at, content)
	} else {
		rep.AddLog(content)
	}
}

// routeStateEvent dispatches a state event to the reporter, against the
// forge step the event names (its manifest index when it names none).
func routeStateEvent(event types.StateEvent, rep *reporter.Reporter) {
	stepIdx := event.Step
	if event.Report != nil {
		stepIdx = *event.Report
	}
	// The entrypoint's time, not ours: we may read the event long after.
	at, err := time.Parse(time.RFC3339Nano, event.Time)
	if err != nil {
		at = time.Now()
	}
	// The entrypoint masked an evaluated name already, but only with the
	// secrets it knows, and a step can write to state.jsonl itself: mask it
	// as the job log is, ::add-mask:: values included (#35).
	name := rep.Mask(event.Name)
	finish := rep.FinishStepAt
	if event.Partial {
		finish = rep.FinishStepPartAt
	}
	switch event.Event {
	case "start":
		rep.StartStepAt(stepIdx, at)
		slog.Info("step started", "step", event.Step, "report", stepIdx, "name", name)
	case "end":
		result := runnerv1.Result_RESULT_SUCCESS
		if event.ExitCode != 0 {
			result = runnerv1.Result_RESULT_FAILURE
		}
		finish(stepIdx, result, at)
		slog.Info("step completed", "step", event.Step, "report", stepIdx, "name", name, "exit_code", event.ExitCode)
	case "skip":
		finish(stepIdx, runnerv1.Result_RESULT_SKIPPED, at)
		slog.Info("step skipped (condition false)", "step", event.Step, "report", stepIdx, "name", name)
	}
}

// getContainerResult checks the runner container's exit code.
func getContainerResult(ctx context.Context, client kubernetes.Interface, namespace, podName string) (runnerv1.Result, error) {
	pod, err := client.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return runnerv1.Result_RESULT_FAILURE, err
	}

	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == "runner" {
			if cs.State.Terminated != nil {
				if cs.State.Terminated.ExitCode == 0 {
					return runnerv1.Result_RESULT_SUCCESS, nil
				}
				return runnerv1.Result_RESULT_FAILURE, nil
			}
		}
	}

	return runnerv1.Result_RESULT_FAILURE, fmt.Errorf("runner container status not found")
}

// waitForPod waits for the Job's pod. A Job with no pod after
// cfg.UnschedulableTimeout (a ResourceQuota refusing it, say) fails with the
// Job's FailedCreate event; a zero timeout waits for ever.
func waitForPod(ctx context.Context, client kubernetes.Interface, namespace, jobName string, cfg WatchConfig, rep *reporter.Reporter) (string, error) {
	labelSelector := fmt.Sprintf("job-name=%s", jobName)
	start := time.Now()
	noticed := false
	for {
		pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: labelSelector,
		})
		if err != nil {
			return "", err
		}
		if len(pods.Items) > 0 {
			return pods.Items[0].Name, nil
		}
		waited := time.Since(start)
		if cfg.UnschedulableTimeout > 0 && waited >= cfg.UnschedulableTimeout {
			reason := jobCreateFailure(ctx, client, namespace, jobName)
			if reason == "" {
				reason = "no reason recorded"
			}
			return "", fmt.Errorf("job pod can't make progress: no pod created for %s: %s", cfg.UnschedulableTimeout, reason)
		}
		// Say once in the job log why the pod isn't there, if the Job
		// controller has said so; a pod normally appears in a second or two.
		if !noticed && waited >= podCreateNoticeAfter {
			noticed = true
			if reason := jobCreateFailure(ctx, client, namespace, jobName); reason != "" {
				msg := fmt.Sprintf("the job pod can't be created yet (%s); waiting up to %s", reason, cfg.UnschedulableTimeout)
				slog.Info("job pod waiting", "job", jobName, "notice", msg)
				if rep != nil {
					rep.AddLog("drawbar: " + msg)
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(cfg.PollInterval):
		}
	}
}

// podCreateNoticeAfter is how long a Job may be podless before the job log
// says why.
const podCreateNoticeAfter = 15 * time.Second

// waitForContainerRunning waits for a specific container (not init
// container) to start. It fails early when the pod can't make progress
// (progressWatch), whichever of its containers is stuck.
func waitForContainerRunning(ctx context.Context, client kubernetes.Interface, namespace, podName, containerName string, cfg WatchConfig, rep *reporter.Reporter) error {
	progress := newProgressWatch(cfg, rep)
	for {
		pod, err := client.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			return err
		}

		if pod.Status.Phase == corev1.PodFailed {
			return fmt.Errorf("pod failed: %s", formatPodFailure(ctx, client, namespace, pod))
		}

		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name == containerName && (cs.State.Running != nil || cs.State.Terminated != nil) {
				return nil
			}
		}
		if stuck := progress.check(pod, time.Now()); stuck != nil {
			return stuckError(ctx, client, namespace, podName, stuck)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cfg.PollInterval):
		}
	}
}

// waitForContainerTerminated waits up to timeout for the named container to
// reach a terminal state. Returns nil when:
//   - the named container reports State.Terminated, or
//   - the pod is NotFound (already gone — let getContainerResult report it), or
//   - the pod's Phase is Failed or Succeeded (eviction or terminal pod state
//     can leave a Running container with no Terminated state but the pod is
//     dead).
//
// Other Get errors are logged at warn (not silently swallowed) so a 30-second
// timeout doesn't hide an RBAC or apiserver outage.
//
// Used by watchJobWith to guard getContainerResult after the log stream
// ends — both on mid-stream errors (container may still be running) and on
// clean EOF (kubelet may not have propagated Terminated to the apiserver
// yet, bug 023). Without the wait, a naive read of pod status falsely
// reports "runner container status not found" on a healthy job.
func waitForContainerTerminated(ctx context.Context, client kubernetes.Interface, namespace, podName, containerName string, timeout, poll time.Duration) error {
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	first := true
	for {
		pod, err := client.CoreV1().Pods(namespace).Get(waitCtx, podName, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return nil
		case err != nil:
			slog.Warn("get pod failed during termination wait",
				"pod", podName, "err", err)
		case pod.Status.Phase == corev1.PodFailed,
			pod.Status.Phase == corev1.PodSucceeded:
			return nil
		default:
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.Name == containerName && cs.State.Terminated != nil {
					return nil
				}
			}
		}
		if first {
			// Only log when the first poll didn't already see Terminated.
			// The fast happy path stays silent so we don't emit one info
			// line per task.
			slog.Info("waiting for runner container status to propagate",
				"pod", podName, "container", containerName)
			first = false
		}
		select {
		case <-waitCtx.Done():
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				return fmt.Errorf("container %s did not terminate within %s", containerName, timeout)
			}
			return waitCtx.Err()
		case <-time.After(poll):
		}
	}
}

// formatPodFailure produces a diagnostic string for a Phase=Failed pod.
// pod.Status.Reason alone is frequently empty (it's only set for evictions,
// preemption, deadline-exceeded, etc.); the actual cause lives in the per-
// container statuses. We walk init containers first (since failures during
// pod startup almost always happen there) and then regular containers, and
// surface the first one that terminated non-zero — falling back to the
// top-level Reason when nothing more specific is available.
func formatPodFailure(ctx context.Context, client kubernetes.Interface, namespace string, pod *corev1.Pod) string {
	if cs, kind := findFailingContainer(pod); cs != nil {
		summary := fmt.Sprintf("%s container %s terminated with exit code %d (%s)",
			kind, cs.name, cs.exitCode, cs.reason)
		if cs.message != "" {
			summary += ": " + truncate(strings.TrimSpace(cs.message), 1024)
		}
		summary += "\nlast log lines:\n" + lastLogTail(ctx, client, namespace, pod.Name, cs.name, cs.current, 1024)
		return summary
	}
	if pod.Status.Reason != "" {
		return pod.Status.Reason
	}
	return "unknown reason"
}

type failingContainer struct {
	name     string
	exitCode int32
	reason   string
	message  string
	current  bool // the failed instance is the current one, not the previous
}

// findFailingContainer returns the first init or main container that
// terminated non-zero (checking current State first, then LastTerminationState
// for sidecars in CrashLoopBackOff). The kind string is "init" or "main".
func findFailingContainer(pod *corev1.Pod) (*failingContainer, string) {
	pick := func(statuses []corev1.ContainerStatus) *failingContainer {
		for _, cs := range statuses {
			if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
				return &failingContainer{cs.Name, t.ExitCode, t.Reason, t.Message, true}
			}
			if t := cs.LastTerminationState.Terminated; t != nil && t.ExitCode != 0 {
				return &failingContainer{cs.Name, t.ExitCode, t.Reason, t.Message, false}
			}
		}
		return nil
	}
	if c := pick(pod.Status.InitContainerStatuses); c != nil {
		return c, "init"
	}
	if c := pick(pod.Status.ContainerStatuses); c != nil {
		return c, "main"
	}
	return nil, ""
}

// lastLogTail returns up to maxBytes of a failed container's last log
// lines, indented for readability, or a "(no logs: <reason>)" line saying
// why there are none (#32). failedIsCurrent says the failed instance is the
// container's current one (State.Terminated); otherwise it restarted, and
// the one that failed is the previous instance. Best effort: diagnostics
// shouldn't block error reporting.
func lastLogTail(ctx context.Context, client kubernetes.Interface, namespace, pod, container string, failedIsCurrent bool, maxBytes int64) string {
	fetch := func(previous bool) (string, error) {
		stream, err := client.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{
			Container:  container,
			Previous:   previous,
			LimitBytes: &maxBytes,
		}).Stream(ctx)
		if err != nil {
			return "", err
		}
		defer stream.Close()
		buf, err := io.ReadAll(stream)
		return string(buf), err
	}
	return lastLogLines(fetch, failedIsCurrent)
}

// lastLogLines reads the failed instance's log through fetch, then the
// other instance's when the first can't be read. A read that works but is
// empty is the answer: the other instance is not the one that failed.
func lastLogLines(fetch func(previous bool) (string, error), failedIsCurrent bool) string {
	order := []bool{true, false}
	if failedIsCurrent {
		order = []bool{false, true}
	}
	var reasons []string
	for _, previous := range order {
		instance := "current instance"
		if previous {
			instance = "previous instance"
		}
		body, err := fetch(previous)
		switch {
		case err != nil:
			reasons = append(reasons, instance+": "+truncate(strings.Join(strings.Fields(err.Error()), " "), 300))
		case kubeletLogError(body) != "":
			reasons = append(reasons, fmt.Sprintf("%s: the kubelet has no log for it (%s)", instance, kubeletLogError(body)))
		case strings.TrimSpace(body) == "":
			return "  (no logs: the container printed nothing)"
		default:
			lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
			for i, line := range lines {
				lines[i] = "  " + line
			}
			return strings.Join(lines, "\n")
		}
	}
	return "  (no logs: " + strings.Join(reasons, "; ") + ")"
}

// kubeletLogErrorPrefixes start the errors the kubelet writes into a log
// response's 200 body, as if the container had printed them, when it can't
// read an instance's log (such as one rotated away after a restart).
var kubeletLogErrorPrefixes = []string{
	"unable to retrieve container logs for ",
	"failed to try resolving symlinks in path ",
}

// kubeletLogError returns body's kubelet error when body is only that
// error, else "".
func kubeletLogError(body string) string {
	body = strings.TrimSpace(body)
	if strings.Contains(body, "\n") {
		return ""
	}
	for _, prefix := range kubeletLogErrorPrefixes {
		if strings.HasPrefix(body, prefix) {
			return truncate(body, 300)
		}
	}
	return ""
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
