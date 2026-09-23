package reporter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Client is the subset of the Forgejo runner protocol the reporter needs.
type Client interface {
	UpdateLog(context.Context, *connect.Request[runnerv1.UpdateLogRequest]) (*connect.Response[runnerv1.UpdateLogResponse], error)
	UpdateTask(context.Context, *connect.Request[runnerv1.UpdateTaskRequest]) (*connect.Response[runnerv1.UpdateTaskResponse], error)
}

// Reporter batches log rows and step state updates, sending them
// periodically to Forgejo via UpdateLog and UpdateTask.
type Reporter struct {
	client    Client
	taskID    int64
	state     *runnerv1.TaskState
	logRows   []*runnerv1.LogRow
	logOffset int
	mu        sync.Mutex
	interval  time.Duration
	cancel    context.CancelFunc

	// currentStep tracks which step is currently active for log routing.
	currentStep int
	masker      *logMasker

	// stepMap maps a manifest step index (what StartStep and FinishStep
	// receive) to the forge step it reports against; -1 means none, so the
	// output lands in the job log. nil means the identity. lastPart[i] is
	// true for the last manifest step of its forge step; pending holds the
	// merged result of the parts seen so far.
	stepMap  []int
	lastPart []bool
	pending  map[int]runnerv1.Result
}

// logMasker replaces secret values with *** in log output.
// It stores the raw pairs so new values can be added dynamically (::add-mask::).
type logMasker struct {
	pairs    []string
	replacer *strings.Replacer
}

func newLogMasker(secrets []string) *logMasker {
	var pairs []string
	for _, s := range secrets {
		// Skip secrets of 3 characters or fewer to avoid excessive false-positive
		// masking — very short values like "yes", "no", "1" appear frequently in
		// normal log output and masking them would make logs unreadable.
		if len(s) > 3 {
			pairs = append(pairs, s, "***")
		}
	}
	if len(pairs) == 0 {
		return &logMasker{}
	}
	return &logMasker{pairs: pairs, replacer: strings.NewReplacer(pairs...)}
}

// add appends a new secret value to the masker and rebuilds the replacer.
func (m *logMasker) add(value string) {
	m.pairs = append(m.pairs, value, "***")
	m.replacer = strings.NewReplacer(m.pairs...)
}

func (m *logMasker) mask(content string) string {
	if m == nil || m.replacer == nil {
		return content
	}
	return m.replacer.Replace(content)
}

// New creates a reporter for a task with the given number of steps.
func New(client Client, taskID int64, numSteps int, interval time.Duration) *Reporter {
	steps := make([]*runnerv1.StepState, numSteps)
	for i := range numSteps {
		steps[i] = &runnerv1.StepState{Id: int64(i)}
	}

	return &Reporter{
		client:      client,
		taskID:      taskID,
		interval:    interval,
		currentStep: -1,
		state: &runnerv1.TaskState{
			Id:    taskID,
			Steps: steps,
		},
	}
}

// SetSecrets configures log masking for the given secret values.
func (r *Reporter) SetSecrets(secrets []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.masker = newLogMasker(secrets)
}

// AddMask dynamically adds a secret value to the masker (for ::add-mask::).
func (r *Reporter) AddMask(value string) {
	if len(value) <= 3 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.masker == nil {
		r.masker = &logMasker{}
	}
	r.masker.add(value)
}

// AddLog appends a log row and associates it with the current step.
func (r *Reporter) AddLog(content string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	// Mask secret values.
	content = r.masker.mask(content)

	row := &runnerv1.LogRow{
		Time:    timestamppb.Now(),
		Content: content,
	}
	r.logRows = append(r.logRows, row)

	// Track log range for the current step.
	if r.currentStep >= 0 && r.currentStep < len(r.state.Steps) {
		step := r.state.Steps[r.currentStep]
		if step.LogLength == 0 {
			step.LogIndex = int64(r.logOffset + len(r.logRows) - 1)
		}
		step.LogLength++
	}
}

// SetStepMap sets which forge step each manifest step reports against, when
// they differ: an action's pre and post specs report against none (-1), and
// several specs of one expanded workflow step report against the same one.
// A forge step then starts with its first spec and gets its result from its
// last, or from the first failure.
func (r *Reporter) SetStepMap(stepMap []int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.stepMap = stepMap
	r.lastPart = make([]bool, len(stepMap))
	seen := make(map[int]bool)
	for i := len(stepMap) - 1; i >= 0; i-- {
		if stepMap[i] >= 0 && !seen[stepMap[i]] {
			seen[stepMap[i]] = true
			r.lastPart[i] = true
		}
	}
	r.pending = make(map[int]runnerv1.Result)
}

// forgeStep translates a manifest step index into a forge step index, and
// reports whether it is the last manifest step of that forge step. It
// returns -1 for a step that reports against none.
func (r *Reporter) forgeStep(manifestIdx int) (int, bool) {
	if r.stepMap == nil {
		return manifestIdx, true
	}
	if manifestIdx < 0 || manifestIdx >= len(r.stepMap) {
		return -1, false
	}
	return r.stepMap[manifestIdx], r.lastPart[manifestIdx]
}

// StartStep marks a step as running.
func (r *Reporter) StartStep(manifestIdx int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	stepIdx, _ := r.forgeStep(manifestIdx)
	if stepIdx < 0 || stepIdx >= len(r.state.Steps) {
		// Pre and post output belongs to the job, not the last step.
		r.currentStep = -1
		return
	}

	r.currentStep = stepIdx
	step := r.state.Steps[stepIdx]
	if step.StartedAt != nil {
		return
	}
	step.StartedAt = timestamppb.Now()

	if r.state.StartedAt == nil {
		r.state.StartedAt = timestamppb.Now()
	}
}

// FinishStep marks a step as completed with a result.
func (r *Reporter) FinishStep(manifestIdx int, result runnerv1.Result) {
	r.mu.Lock()
	defer r.mu.Unlock()

	stepIdx, last := r.forgeStep(manifestIdx)
	if stepIdx < 0 || stepIdx >= len(r.state.Steps) {
		return
	}

	if r.pending != nil {
		result = mergeResult(r.pending[stepIdx], result)
		r.pending[stepIdx] = result
		// A failure is final, and the entrypoint may stop before the
		// step's last part reports.
		if !last && result != runnerv1.Result_RESULT_FAILURE {
			return
		}
	}

	step := r.state.Steps[stepIdx]
	step.Result = result
	step.StoppedAt = timestamppb.Now()
	// A skipped step never started; without a start time the forge
	// measures its duration from the zero time.
	if step.StartedAt == nil {
		step.StartedAt = step.StoppedAt
	}
}

// mergeResult combines the results of two parts of one step: a failure in
// any part fails the step, and a skipped part doesn't hide one that ran.
func mergeResult(prev, next runnerv1.Result) runnerv1.Result {
	switch {
	case prev == runnerv1.Result_RESULT_FAILURE || next == runnerv1.Result_RESULT_FAILURE:
		return runnerv1.Result_RESULT_FAILURE
	case prev == runnerv1.Result_RESULT_SUCCESS || next == runnerv1.Result_RESULT_SUCCESS:
		return runnerv1.Result_RESULT_SUCCESS
	case next != runnerv1.Result_RESULT_UNSPECIFIED:
		return next
	default:
		return prev
	}
}

// Flush sends pending logs and state to Forgejo. Interim flush — the
// outbound `state.Result` is forced to RESULT_UNSPECIFIED regardless of
// internal state, so gitea doesn't treat the call as terminal. Per-step
// Results are passed through as-is. See bug 025.
func (r *Reporter) Flush(ctx context.Context) error {
	if err := r.flushLogs(ctx, false); err != nil {
		return fmt.Errorf("flushing logs: %w", err)
	}
	if err := r.flushState(ctx, false); err != nil {
		return fmt.Errorf("flushing state: %w", err)
	}
	return nil
}

func (r *Reporter) flushLogs(ctx context.Context, noMore bool) error {
	r.mu.Lock()
	rows := make([]*runnerv1.LogRow, len(r.logRows))
	copy(rows, r.logRows)
	offset := r.logOffset
	r.mu.Unlock()

	if len(rows) == 0 && !noMore {
		return nil
	}

	resp, err := r.client.UpdateLog(ctx, connect.NewRequest(&runnerv1.UpdateLogRequest{
		TaskId: r.taskID,
		Index:  int64(offset),
		Rows:   rows,
		NoMore: noMore,
	}))
	if err != nil {
		return err
	}

	ack := int(resp.Msg.GetAckIndex())

	r.mu.Lock()
	if ack >= r.logOffset {
		trimmed := ack - r.logOffset
		if trimmed > len(r.logRows) {
			trimmed = len(r.logRows)
		}
		r.logRows = r.logRows[trimmed:]
		r.logOffset = ack
	}
	r.mu.Unlock()

	return nil
}

// flushState ships the current TaskState to Forgejo. When final is false,
// state.Result on the outbound payload is forced to RESULT_UNSPECIFIED —
// gitea uses any non-UNSPECIFIED job-level Result as a signal that the
// task has terminated, and on a terminated task it reconciles step
// records by stamping the job conclusion onto any step whose own Result
// hadn't been observed in a *prior* update. The reference act_runner
// follows the same pattern (see
// reference/runner/internal/pkg/report/reporter.go:511). Per-step Results
// are always passed through as-is — the clamp only affects the
// job-level field. Bug 025.
func (r *Reporter) flushState(ctx context.Context, final bool) error {
	r.mu.Lock()
	steps := make([]*runnerv1.StepState, len(r.state.Steps))
	for i, s := range r.state.Steps {
		steps[i] = proto.Clone(s).(*runnerv1.StepState)
	}
	state := &runnerv1.TaskState{
		Id:        r.state.Id,
		Result:    r.state.Result,
		StartedAt: r.state.StartedAt,
		StoppedAt: r.state.StoppedAt,
		Steps:     steps,
	}
	r.mu.Unlock()

	if !final {
		state.Result = runnerv1.Result_RESULT_UNSPECIFIED
	}

	req := &runnerv1.UpdateTaskRequest{State: state}

	// Bug 025 diagnostic: log the per-step Result shape we're about to
	// ship so we can correlate gitea's persisted records against what
	// drawbar actually sent. Debug-level — only fires when the
	// controller runs with LOG_LEVEL=debug.
	//
	// Final flushes always log (regardless of LOG_LEVEL): they are
	// once-per-task and the close-time payload is the single most
	// important diagnostic for bug 025. We include a SHA-256 prefix of
	// the marshaled request so a slog/wire mismatch — if any — is
	// detectable by comparing the logged digest against what the
	// forge actually received.
	debugOn := slog.Default().Enabled(ctx, slog.LevelDebug)
	if debugOn || final {
		reqBytes, _ := proto.Marshal(req)
		digest := sha256.Sum256(reqBytes)
		attrs := []any{
			"task_id", r.taskID,
			"final", final,
			"job_result", state.Result.String(),
			"steps", formatStepResults(state.Steps),
			"req_bytes", len(reqBytes),
			"req_sha256", hex.EncodeToString(digest[:8]),
		}
		if final {
			slog.Info("reporter flushState (terminal)", attrs...)
		} else {
			slog.Debug("reporter flushState", attrs...)
		}
	}

	resp, err := r.client.UpdateTask(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}

	// Log what the forge echoed back. The runner protocol only echoes
	// task-level Id and Result (not per-step Steps), so this won't
	// reveal a step-rewrite directly, but it surfaces forge-side
	// state transitions (e.g. forge says task is cancelled when we
	// thought it was running) and lets us correlate the request
	// digest with the response on the forge side.
	if debugOn || final {
		var respState *runnerv1.TaskState
		if resp.Msg != nil {
			respState = resp.Msg.GetState()
		}
		var respResult string
		var respID int64
		if respState != nil {
			respResult = respState.GetResult().String()
			respID = respState.GetId()
		}
		attrs := []any{
			"task_id", r.taskID,
			"final", final,
			"resp_task_id", respID,
			"resp_job_result", respResult,
		}
		if final {
			slog.Info("reporter flushState response (terminal)", attrs...)
		} else {
			slog.Debug("reporter flushState response", attrs...)
		}
	}

	// Check if the server cancelled the task.
	if resp.Msg.GetState() != nil && resp.Msg.GetState().GetResult() == runnerv1.Result_RESULT_CANCELLED {
		if r.cancel != nil {
			slog.Info("task cancelled by server", "task_id", r.taskID)
			r.cancel()
		}
	}

	return nil
}

// formatStepResults renders a compact "0=SUCCESS,1=SUCCESS,2=UNSPECIFIED"
// summary of per-step Results. Used as a slog field value for the bug 025
// diagnostic. Strips the "RESULT_" prefix to keep log lines readable.
func formatStepResults(steps []*runnerv1.StepState) string {
	if len(steps) == 0 {
		return "[]"
	}
	parts := make([]string, len(steps))
	for i, s := range steps {
		name := strings.TrimPrefix(s.GetResult().String(), "RESULT_")
		parts[i] = fmt.Sprintf("%d=%s", i, name)
	}
	return strings.Join(parts, ",")
}

// RunDaemon starts periodic flushing in the background.
func (r *Reporter) RunDaemon(ctx context.Context) {
	ctx, r.cancel = context.WithCancel(ctx)
	go func() {
		ticker := time.NewTicker(r.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := r.Flush(ctx); err != nil {
					slog.Warn("reporter flush error", "error", err, "task_id", r.taskID)
				}
			}
		}
	}()
}

// Close sends the final result with all remaining logs.
func (r *Reporter) Close(ctx context.Context, jobResult runnerv1.Result) error {
	// Stop the daemon to prevent concurrent flushes during the final upload.
	if r.cancel != nil {
		r.cancel()
	}

	r.mu.Lock()
	r.state.Result = jobResult
	r.state.StoppedAt = timestamppb.Now()

	// Mark any unfinished steps as cancelled.
	for _, step := range r.state.Steps {
		if step.Result == runnerv1.Result_RESULT_UNSPECIFIED {
			step.Result = runnerv1.Result_RESULT_CANCELLED
			if jobResult == runnerv1.Result_RESULT_SKIPPED {
				step.Result = runnerv1.Result_RESULT_SKIPPED
			}
		}
	}
	r.mu.Unlock()

	// Retry final log + state upload with exponential backoff.
	var lastErr error
	backoff := 100 * time.Millisecond
	for attempt := range 10 {
		if err := r.flushLogs(ctx, true); err != nil {
			slog.Warn("final log flush failed, retrying",
				"attempt", attempt+1, "error", err)
			lastErr = err
			if err := waitOrCancel(ctx, backoff); err != nil {
				return fmt.Errorf("close interrupted: %w", err)
			}
			backoff *= 2
			continue
		}

		if err := r.flushState(ctx, true); err != nil {
			slog.Warn("final state flush failed, retrying",
				"attempt", attempt+1, "error", err)
			lastErr = err
			if err := waitOrCancel(ctx, backoff); err != nil {
				return fmt.Errorf("close interrupted: %w", err)
			}
			backoff *= 2
			continue
		}

		// Bug 025 diagnostic: read-back probe. After the terminal
		// UpdateTask commits, the forge's task row is in IsDone()
		// state — re-sending an UpdateTask with UNSPECIFIED + zero
		// steps hits the forge's "task already done" early-return
		// (gitea models/actions/task.go:370) and is side-effect-free
		// on the forge side, but the response echoes what the forge
		// currently thinks the task status is. If the forge says
		// SUCCESS when we sent FAILURE (or vice versa) it points at
		// a race / wrong-task-id / forge-side rewrite path.
		if err := r.readbackProbe(ctx); err != nil {
			slog.Warn("readback probe failed", "task_id", r.taskID, "error", err)
		}

		return nil
	}

	return fmt.Errorf("failed to send final report after retries: %w", lastErr)
}

// readbackProbe sends an UNSPECIFIED, zero-step UpdateTask and logs
// what the forge echoes back. Used post-terminal to detect forge-side
// drift between what drawbar sent and what the forge persisted.
// Side-effect-free on gitea/forgejo because their UpdateTaskByState
// early-returns when task.Status.IsDone(). See bug 025.
func (r *Reporter) readbackProbe(ctx context.Context) error {
	resp, err := r.client.UpdateTask(ctx, connect.NewRequest(&runnerv1.UpdateTaskRequest{
		State: &runnerv1.TaskState{
			Id:     r.taskID,
			Result: runnerv1.Result_RESULT_UNSPECIFIED,
		},
	}))
	if err != nil {
		return err
	}

	var respState *runnerv1.TaskState
	if resp.Msg != nil {
		respState = resp.Msg.GetState()
	}
	var respResult string
	var respID int64
	if respState != nil {
		respResult = respState.GetResult().String()
		respID = respState.GetId()
	}
	slog.Info("reporter readback probe",
		"task_id", r.taskID,
		"resp_task_id", respID,
		"resp_job_result", respResult,
	)
	return nil
}

// waitOrCancel sleeps for d, or returns ctx.Err() early if ctx is cancelled.
func waitOrCancel(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
