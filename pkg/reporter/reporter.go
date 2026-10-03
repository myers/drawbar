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
	// stopDaemon stops the periodic flush loop; daemonDone is closed when
	// it has returned, its last flush included.
	stopDaemon context.CancelFunc
	daemonDone chan struct{}

	// currentStep tracks which step is currently active for log routing.
	currentStep int
	masker      *logMasker
	// maskLimitLogged is set once the job has been told its add-mask
	// values no longer fit.
	maskLimitLogged bool

	// pending holds the merged result of a step's parts reported so far,
	// for steps that run as several specs (a composite action's parts).
	pending map[int]runnerv1.Result

	// cancelled is closed, once, when the forge answers an UpdateTask with
	// the task cancelled (#30).
	cancelled     chan struct{}
	cancelledOnce sync.Once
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
		pending:     make(map[int]runnerv1.Result),
		cancelled:   make(chan struct{}),
		state: &runnerv1.TaskState{
			Id:    taskID,
			Steps: steps,
		},
	}
}

// SetSecrets configures log masking for the given secret values: each value
// and the encoded forms a job is likely to print it in (see logMasker).
// Values shorter than minMaskLen are not masked; the controller log says how
// many, never which.
func (r *Reporter) SetSecrets(secrets []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.masker = newLogMasker(secrets)
	if r.masker.skipped > 0 {
		slog.Warn("secrets too short to mask; they will appear in the job log as is",
			"task_id", r.taskID, "count", r.masker.skipped, "min_length", minMaskLen)
	}
}

// AddMask masks a value the job asked to hide with ::add-mask::. The job
// chooses these, so past maxMaskPatternBytes they are refused, and the job
// log says so once.
func (r *Reporter) AddMask(value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.masker == nil {
		r.masker = newLogMasker(nil)
	}
	if !r.masker.add(value) && !r.maskLimitLogged {
		r.maskLimitLogged = true
		slog.Warn("add-mask limit reached; further values are not masked",
			"task_id", r.taskID, "max_bytes", maxMaskPatternBytes)
		r.addLogLocked(fmt.Sprintf("drawbar: ::add-mask:: limit reached (%d bytes of masked forms); values masked from here on are NOT hidden", maxMaskPatternBytes))
	}
}

// AddSecret masks one more secret the controller learned after the task
// started (a job secret's value, the job's cache URL). Unlike AddMask it is
// never refused.
func (r *Reporter) AddSecret(value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.masker == nil {
		r.masker = newLogMasker(nil)
	}
	before := r.masker.skipped
	r.masker.addValue(value, false)
	if r.masker.skipped > before {
		slog.Warn("secret too short to mask; it will appear in the job log as is",
			"task_id", r.taskID, "min_length", minMaskLen)
	}
}

// Mask returns s with every masked value hidden. Use it for text bound for
// anywhere other than the job log, such as the controller's own log, that
// may carry job output.
func (r *Reporter) Mask(s string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.masker.mask(s)
}

// AddLog appends content, stamped now, to the step running according to the
// state events seen so far, one row per line. It is for the controller's own
// messages and for lines the entrypoint didn't tag; tagged lines go through
// AddStepLog.
func (r *Reporter) AddLog(content string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addLogLocked(content)
}

func (r *Reporter) addLogLocked(content string) {
	r.addRowLocked(r.currentStep, time.Now(), content)
}

// AddStepLog appends a log row the entrypoint tagged with the step it belongs
// to and the time it was produced (#24). An index outside the step list (-1
// for an action's pre and post output) gives the row to the job.
func (r *Reporter) AddStepLog(stepIdx int, at time.Time, content string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.addRowLocked(stepIdx, at, content)
}

// addRowLocked masks content and appends it to stepIdx as one row per line,
// all stamped at. The forge stores a row per line and shows a newline inside
// one as a literal \n, and drawbar's own messages can span lines (a watch
// error with the pod's last log lines, #34). Lines end at \n, with a \r
// before it dropped, and a final line end adds no empty row. The whole
// message is masked before it is split, so a multi-line secret is hidden
// even where its lines land on different rows. A step's range runs from its
// first row to its last.
func (r *Reporter) addRowLocked(stepIdx int, at time.Time, content string) {
	masked := r.masker.mask(content)
	if !strings.Contains(masked, "\n") {
		r.appendRowLocked(stepIdx, at, masked)
		return
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(masked, "\n"), "\n") {
		r.appendRowLocked(stepIdx, at, strings.TrimSuffix(line, "\r"))
	}
}

// appendRowLocked appends one masked line as a row of stepIdx.
func (r *Reporter) appendRowLocked(stepIdx int, at time.Time, line string) {
	r.logRows = append(r.logRows, &runnerv1.LogRow{
		Time:    timestamppb.New(at),
		Content: line,
	})

	if stepIdx < 0 || stepIdx >= len(r.state.Steps) {
		return
	}
	idx := int64(r.logOffset + len(r.logRows) - 1)
	step := r.state.Steps[stepIdx]
	if step.LogLength == 0 {
		step.LogIndex = idx
	}
	step.LogLength = idx - step.LogIndex + 1
}

// StartStep marks a step as running now; see StartStepAt.
func (r *Reporter) StartStep(stepIdx int) {
	r.StartStepAt(stepIdx, time.Now())
}

// StartStepAt marks a step as running since at. A step run as several parts
// starts with its first. An index outside the step list (-1 for an action's
// pre and post specs) routes the untagged logs that follow to the job instead
// of a step.
func (r *Reporter) StartStepAt(stepIdx int, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if stepIdx < 0 || stepIdx >= len(r.state.Steps) {
		r.currentStep = -1
		return
	}

	r.currentStep = stepIdx
	step := r.state.Steps[stepIdx]
	if step.StartedAt != nil {
		return
	}
	step.StartedAt = timestamppb.New(at)

	if r.state.StartedAt == nil {
		r.state.StartedAt = timestamppb.New(at)
	}
}

// FinishStep finishes a step now; see FinishStepAt.
func (r *Reporter) FinishStep(stepIdx int, result runnerv1.Result) {
	r.finishStep(stepIdx, result, true, time.Now())
}

// FinishStepAt finishes a step at at with the result of its last part, merged
// with any earlier parts.
func (r *Reporter) FinishStepAt(stepIdx int, result runnerv1.Result, at time.Time) {
	r.finishStep(stepIdx, result, true, at)
}

// FinishStepPart records the result of a part of a step that isn't its last;
// see FinishStepPartAt.
func (r *Reporter) FinishStepPart(stepIdx int, result runnerv1.Result) {
	r.finishStep(stepIdx, result, false, time.Now())
}

// FinishStepPartAt records, at at, the result of a part of a step that isn't
// its last. The step stays running unless the part failed: a failure is
// final, and the entrypoint may stop before the step's last part reports.
func (r *Reporter) FinishStepPartAt(stepIdx int, result runnerv1.Result, at time.Time) {
	r.finishStep(stepIdx, result, false, at)
}

func (r *Reporter) finishStep(stepIdx int, result runnerv1.Result, last bool, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if stepIdx < 0 || stepIdx >= len(r.state.Steps) {
		return
	}

	result = mergeResult(r.pending[stepIdx], result)
	r.pending[stepIdx] = result
	if !last && result != runnerv1.Result_RESULT_FAILURE {
		return
	}

	step := r.state.Steps[stepIdx]
	step.Result = result
	step.StoppedAt = timestamppb.New(at)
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
		// Name only rows the forge has acknowledged: a row added since
		// the last UpdateLog isn't there yet.
		if end := steps[i].LogIndex + steps[i].LogLength; end > int64(r.logOffset) {
			steps[i].LogLength = max(0, int64(r.logOffset)-steps[i].LogIndex)
		}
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
			"log_ranges", formatStepLogRanges(state.Steps),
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

	// The forge echoes the task's state: a run or job cancelled there
	// comes back CANCELLED. Tell the task handler, which stops the Job
	// and closes the reporter (#30). Once the task is done, a final
	// flush is expected to echo it; that isn't news.
	if !final && resp.Msg.GetState().GetResult() == runnerv1.Result_RESULT_CANCELLED {
		r.cancelledOnce.Do(func() {
			slog.Info("task cancelled by server", "task_id", r.taskID)
			close(r.cancelled)
		})
	}

	return nil
}

// Cancelled is closed when the forge reports the task cancelled: the run
// or job was cancelled there while the task ran. The reporter keeps
// flushing; the owner stops the work and calls Close with
// RESULT_CANCELLED.
func (r *Reporter) Cancelled() <-chan struct{} {
	return r.cancelled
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

// formatStepLogRanges renders each step's log rows as "step=index+length",
// e.g. "0=3+55,1=58+2": the rows the forge shows under that step (#24).
func formatStepLogRanges(steps []*runnerv1.StepState) string {
	if len(steps) == 0 {
		return "[]"
	}
	parts := make([]string, len(steps))
	for i, s := range steps {
		parts[i] = fmt.Sprintf("%d=%d+%d", i, s.GetLogIndex(), s.GetLogLength())
	}
	return strings.Join(parts, ",")
}

// closeTimeout bounds Close's final upload, retries included, so a forge
// that stops answering can't hold the task handler forever.
var closeTimeout = 3 * time.Minute

// RunDaemon starts periodic flushing in the background, until ctx ends or
// Close stops it.
func (r *Reporter) RunDaemon(ctx context.Context) {
	ctx, r.stopDaemon = context.WithCancel(ctx)
	r.daemonDone = make(chan struct{})
	go func() {
		defer close(r.daemonDone)
		ticker := time.NewTicker(r.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				err := r.Flush(ctx)
				if err == nil {
					continue
				}
				// Close (or shutdown) cut short a flush in flight. That's
				// on purpose, not a failure: Close uploads everything
				// once the loop has stopped (#33).
				if ctx.Err() != nil {
					slog.Debug("reporter periodic flush stopped", "error", err, "task_id", r.taskID)
					return
				}
				slog.Warn("reporter flush error", "error", err, "task_id", r.taskID)
			}
		}
	}()
}

// Close sends the final result with all remaining logs. It first stops the
// periodic flush and waits for it, so the final upload never overlaps a
// periodic one; the upload then runs on its own context, which ctx can
// still cancel, bounded by closeTimeout.
func (r *Reporter) Close(ctx context.Context, jobResult runnerv1.Result) error {
	ctx, cancel := context.WithTimeout(ctx, closeTimeout)
	defer cancel()

	if r.stopDaemon != nil {
		r.stopDaemon()
		select {
		case <-r.daemonDone:
		case <-ctx.Done():
			return fmt.Errorf("close interrupted waiting for the periodic flush: %w", ctx.Err())
		}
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
