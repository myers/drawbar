package reporter

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockClient implements the Client interface for testing.
type mockClient struct {
	mu        sync.Mutex
	logCalls  []*runnerv1.UpdateLogRequest
	taskCalls []*runnerv1.UpdateTaskRequest
	logErr    error
	taskErr   error
	taskResp  *runnerv1.UpdateTaskResponse
	// ackFunc allows tests to control the ACK index dynamically.
	ackFunc func(req *runnerv1.UpdateLogRequest) int64
}

func newMockClient() *mockClient {
	return &mockClient{
		taskResp: &runnerv1.UpdateTaskResponse{},
		ackFunc: func(req *runnerv1.UpdateLogRequest) int64 {
			return req.Index + int64(len(req.Rows))
		},
	}
}

func (m *mockClient) UpdateLog(_ context.Context, req *connect.Request[runnerv1.UpdateLogRequest]) (*connect.Response[runnerv1.UpdateLogResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logCalls = append(m.logCalls, req.Msg)
	if m.logErr != nil {
		return nil, m.logErr
	}
	ack := m.ackFunc(req.Msg)
	return connect.NewResponse(&runnerv1.UpdateLogResponse{AckIndex: ack}), nil
}

func (m *mockClient) UpdateTask(_ context.Context, req *connect.Request[runnerv1.UpdateTaskRequest]) (*connect.Response[runnerv1.UpdateTaskResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.taskCalls = append(m.taskCalls, req.Msg)
	if m.taskErr != nil {
		return nil, m.taskErr
	}
	return connect.NewResponse(m.taskResp), nil
}

func (m *mockClient) getLogCalls() []*runnerv1.UpdateLogRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]*runnerv1.UpdateLogRequest, len(m.logCalls))
	copy(cp, m.logCalls)
	return cp
}

func (m *mockClient) getTaskCalls() []*runnerv1.UpdateTaskRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]*runnerv1.UpdateTaskRequest, len(m.taskCalls))
	copy(cp, m.taskCalls)
	return cp
}

// getTerminalCall returns the last UpdateTask request whose state.Result
// is non-UNSPECIFIED. Used to skip the post-terminal readback probe
// (sent with UNSPECIFIED for bug 025 diagnostics) when asserting on
// the close-time terminal payload.
func (m *mockClient) getTerminalCall() *runnerv1.UpdateTaskRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := len(m.taskCalls) - 1; i >= 0; i-- {
		if m.taskCalls[i].State != nil && m.taskCalls[i].State.Result != runnerv1.Result_RESULT_UNSPECIFIED {
			return m.taskCalls[i]
		}
	}
	return nil
}

func TestReporter_AddLog(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 2, time.Hour) // long interval — we'll flush manually

	rep.StartStep(0)
	rep.AddLog("line 1")
	rep.AddLog("line 2")

	err := rep.Flush(context.Background())
	require.NoError(t, err)

	calls := mc.getLogCalls()
	require.Len(t, calls, 1)
	assert.Len(t, calls[0].Rows, 2)
	assert.Equal(t, "line 1", calls[0].Rows[0].Content)
	assert.Equal(t, "line 2", calls[0].Rows[1].Content)
	assert.False(t, calls[0].NoMore)
}

func TestReporter_StepLogTracking(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 2, time.Hour)

	// Step 0: 2 log lines
	rep.StartStep(0)
	rep.AddLog("step0-line0")
	rep.AddLog("step0-line1")
	rep.FinishStep(0, runnerv1.Result_RESULT_SUCCESS)

	// Step 1: 1 log line
	rep.StartStep(1)
	rep.AddLog("step1-line0")
	rep.FinishStep(1, runnerv1.Result_RESULT_SUCCESS)

	err := rep.Flush(context.Background())
	require.NoError(t, err)

	taskCalls := mc.getTaskCalls()
	require.Len(t, taskCalls, 1)

	steps := taskCalls[0].State.Steps
	require.Len(t, steps, 2)

	// Step 0 starts at index 0, length 2
	assert.Equal(t, int64(0), steps[0].LogIndex)
	assert.Equal(t, int64(2), steps[0].LogLength)
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, steps[0].Result)
	assert.NotNil(t, steps[0].StartedAt)
	assert.NotNil(t, steps[0].StoppedAt)

	// Step 1 starts at index 2, length 1
	assert.Equal(t, int64(2), steps[1].LogIndex)
	assert.Equal(t, int64(1), steps[1].LogLength)
}

func TestReporter_FlushTrimsAcknowledgedRows(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)

	rep.StartStep(0)
	rep.AddLog("line0")
	rep.AddLog("line1")
	rep.AddLog("line2")

	// First flush — server ACKs all 3.
	err := rep.Flush(context.Background())
	require.NoError(t, err)

	// Add more logs.
	rep.AddLog("line3")

	// Second flush — should send only line3, starting at index 3.
	err = rep.Flush(context.Background())
	require.NoError(t, err)

	calls := mc.getLogCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, int64(0), calls[0].Index)
	assert.Len(t, calls[0].Rows, 3)
	assert.Equal(t, int64(3), calls[1].Index)
	assert.Len(t, calls[1].Rows, 1)
	assert.Equal(t, "line3", calls[1].Rows[0].Content)
}

func TestReporter_PartialACK(t *testing.T) {
	mc := newMockClient()
	// Server only ACKs 1 of 3 rows.
	mc.ackFunc = func(req *runnerv1.UpdateLogRequest) int64 {
		return req.Index + 1
	}
	rep := New(mc, 1, 1, time.Hour)

	rep.StartStep(0)
	rep.AddLog("line0")
	rep.AddLog("line1")
	rep.AddLog("line2")

	err := rep.Flush(context.Background())
	require.NoError(t, err)

	// Second flush should resend remaining 2 rows.
	mc.ackFunc = func(req *runnerv1.UpdateLogRequest) int64 {
		return req.Index + int64(len(req.Rows))
	}
	err = rep.Flush(context.Background())
	require.NoError(t, err)

	calls := mc.getLogCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, int64(0), calls[0].Index)
	assert.Len(t, calls[0].Rows, 3)
	assert.Equal(t, int64(1), calls[1].Index)
	assert.Len(t, calls[1].Rows, 2)
}

func TestReporter_CloseSuccess(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)

	rep.StartStep(0)
	rep.AddLog("done")
	rep.FinishStep(0, runnerv1.Result_RESULT_SUCCESS)

	err := rep.Close(context.Background(), runnerv1.Result_RESULT_SUCCESS)
	require.NoError(t, err)

	// Should have sent logs with noMore=true.
	logCalls := mc.getLogCalls()
	require.NotEmpty(t, logCalls)
	assert.True(t, logCalls[len(logCalls)-1].NoMore)

	// Should have sent final state.
	terminal := mc.getTerminalCall()
	require.NotNil(t, terminal)
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, terminal.State.Result)
	assert.NotNil(t, terminal.State.StoppedAt)
}

func TestReporter_CloseFailure_CancelsUnfinishedSteps(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 3, time.Hour)

	rep.StartStep(0)
	rep.FinishStep(0, runnerv1.Result_RESULT_SUCCESS)
	rep.StartStep(1)
	rep.FinishStep(1, runnerv1.Result_RESULT_FAILURE)
	// Step 2 never started.

	err := rep.Close(context.Background(), runnerv1.Result_RESULT_FAILURE)
	require.NoError(t, err)

	terminal := mc.getTerminalCall()
	require.NotNil(t, terminal)
	steps := terminal.State.Steps

	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, steps[0].Result)
	assert.Equal(t, runnerv1.Result_RESULT_FAILURE, steps[1].Result)
	assert.Equal(t, runnerv1.Result_RESULT_CANCELLED, steps[2].Result)
}

func TestReporter_CloseRetry(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 0, time.Hour)

	mc.logErr = fmt.Errorf("network error")

	// Clear the error after a short delay so retry succeeds.
	go func() {
		time.Sleep(250 * time.Millisecond)
		mc.mu.Lock()
		mc.logErr = nil
		mc.mu.Unlock()
	}()

	err := rep.Close(context.Background(), runnerv1.Result_RESULT_SUCCESS)
	require.NoError(t, err)
}

func TestReporter_ServerCancellation(t *testing.T) {
	mc := newMockClient()
	mc.taskResp = &runnerv1.UpdateTaskResponse{
		State: &runnerv1.TaskState{
			Result: runnerv1.Result_RESULT_CANCELLED,
		},
	}

	rep := New(mc, 1, 1, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rep.RunDaemon(ctx)
	rep.StartStep(0)
	rep.AddLog("working...")

	// Flush triggers UpdateTask which returns CANCELLED.
	err := rep.Flush(context.Background())
	require.NoError(t, err)

	// The task handler learns of the cancel through Cancelled (#30).
	select {
	case <-rep.Cancelled():
	case <-time.After(time.Second):
		t.Fatal("Cancelled() not closed after the forge answered CANCELLED")
	}
}

func TestReporter_CancelledOpenWhileRunning(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)
	require.NoError(t, rep.Flush(context.Background()))

	select {
	case <-rep.Cancelled():
		t.Fatal("Cancelled() closed while the forge reports the task running")
	default:
	}
}

// A cancel seen before the daemon runs (or with no daemon at all) still
// reaches the handler, and a second one doesn't panic on a closed channel.
func TestReporter_CancelledWithoutDaemon(t *testing.T) {
	mc := newMockClient()
	mc.taskResp = &runnerv1.UpdateTaskResponse{
		State: &runnerv1.TaskState{Result: runnerv1.Result_RESULT_CANCELLED},
	}
	rep := New(mc, 1, 1, time.Hour)
	require.NoError(t, rep.Flush(context.Background()))
	require.NoError(t, rep.Flush(context.Background()))

	select {
	case <-rep.Cancelled():
	default:
		t.Fatal("Cancelled() not closed")
	}
}

// After a server-side cancel, Close still ships the logs so far and the
// terminal CANCELLED state (#30).
func TestReporter_CloseAfterServerCancel(t *testing.T) {
	mc := newMockClient()
	mc.taskResp = &runnerv1.UpdateTaskResponse{
		State: &runnerv1.TaskState{Result: runnerv1.Result_RESULT_CANCELLED},
	}
	rep := New(mc, 1, 2, time.Hour)
	rep.RunDaemon(context.Background())
	rep.StartStep(0)
	rep.AddLog("working...")
	require.NoError(t, rep.Flush(context.Background()))
	<-rep.Cancelled()

	rep.AddLog("drawbar: cancelled")
	require.NoError(t, rep.Close(context.Background(), runnerv1.Result_RESULT_CANCELLED))

	term := mc.getTerminalCall()
	require.NotNil(t, term)
	assert.Equal(t, runnerv1.Result_RESULT_CANCELLED, term.State.Result)
	for _, s := range term.State.Steps {
		assert.Equal(t, runnerv1.Result_RESULT_CANCELLED, s.Result)
	}
	logs := mc.getLogCalls()
	require.NotEmpty(t, logs)
	last := logs[len(logs)-1]
	assert.True(t, last.NoMore)
	assert.Equal(t, "drawbar: cancelled", last.Rows[len(last.Rows)-1].GetContent())
}

func TestReporter_LogsBeforeAnyStep(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 2, time.Hour)

	// Add logs before starting any step.
	rep.AddLog("pre-step log")

	err := rep.Flush(context.Background())
	require.NoError(t, err)

	logCalls := mc.getLogCalls()
	require.Len(t, logCalls, 1)
	assert.Len(t, logCalls[0].Rows, 1)
	assert.Equal(t, "pre-step log", logCalls[0].Rows[0].Content)

	// Step log tracking should NOT attribute this to any step.
	taskCalls := mc.getTaskCalls()
	require.Len(t, taskCalls, 1)
	for _, step := range taskCalls[0].State.Steps {
		assert.Equal(t, int64(0), step.LogLength)
	}
}

func TestReporter_EmptyFlush(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 0, time.Hour)

	// Flush with no logs should not call UpdateLog but should call UpdateTask.
	err := rep.Flush(context.Background())
	require.NoError(t, err)

	assert.Empty(t, mc.getLogCalls())
	assert.Len(t, mc.getTaskCalls(), 1)
}

// --- Log masker ---

func TestNewLogMasker_NoSecrets(t *testing.T) {
	m := newLogMasker(nil)
	assert.Equal(t, "unchanged", m.mask("unchanged"))
	m = newLogMasker([]string{})
	assert.Equal(t, "unchanged", m.mask("unchanged"))
}

func TestNewLogMasker_ShortSecretsSkipped(t *testing.T) {
	m := newLogMasker([]string{"ab", "x", "yes"})
	assert.Equal(t, "ab x yes", m.mask("ab x yes")) // all ≤3 chars, nothing masked
}

func TestNewLogMasker_MasksLongSecrets(t *testing.T) {
	m := newLogMasker([]string{"my-secret-token"})
	require.NotNil(t, m)
	assert.Equal(t, "the value is ***", m.mask("the value is my-secret-token"))
}

func TestLogMasker_NilSafe(t *testing.T) {
	var m *logMasker
	assert.Equal(t, "hello", m.mask("hello"))
}

func TestReporter_SetSecrets_MasksLogs(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)
	rep.SetSecrets([]string{"super-secret-value"})

	rep.StartStep(0)
	rep.AddLog("token is super-secret-value here")

	err := rep.Flush(context.Background())
	require.NoError(t, err)

	calls := mc.getLogCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "token is *** here", calls[0].Rows[0].Content)
}

// TestReporter_CloseHonorsCtxCancel exercises bug 017 finding B: when ctx is
// cancelled during Close's retry loop, the loop must return promptly instead
// of sleeping through up to ~100s of cumulative backoff.
func TestReporter_CloseHonorsCtxCancel(t *testing.T) {
	mc := newMockClient()
	mc.logErr = fmt.Errorf("network error") // every flush fails — retry forever (until ctx)
	rep := New(mc, 1, 0, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())

	// Cancel ctx after a short delay so Close is mid-retry-sleep when the
	// signal arrives. With a 100ms initial backoff doubling, the second
	// retry's sleep is 200ms; we cancel during the first sleep.
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	err := rep.Close(ctx, runnerv1.Result_RESULT_SUCCESS)
	elapsed := time.Since(start)

	require.Error(t, err) // ctx cancel surfaces as an error
	// Without the fix Close would sleep through the full backoff schedule
	// (~100s). With the fix it returns within a fraction of a second of
	// the cancel.
	assert.Less(t, elapsed, 500*time.Millisecond,
		"Close should return promptly after ctx cancel, took %s", elapsed)
}

// TestReporter_ConcurrentFlushNoRace exercises bug 017 finding A: a concurrent
// flush must not race on r.logOffset. The first flush is held inside UpdateLog
// while a second flush starts; without the fix the second flush reads
// r.logOffset while the first is about to write it, which `go test -race` will
// detect.
func TestReporter_ConcurrentFlushNoRace(t *testing.T) {
	mc := &mockClient{
		taskResp: &runnerv1.UpdateTaskResponse{},
		ackFunc: func(req *runnerv1.UpdateLogRequest) int64 {
			return req.Index + int64(len(req.Rows))
		},
	}

	// Gate the first UpdateLog call inside the RPC so the second Flush
	// runs concurrently with the first one's post-RPC write of logOffset.
	released := make(chan struct{})
	entered := make(chan struct{}, 1)
	originalAck := mc.ackFunc
	mc.ackFunc = func(req *runnerv1.UpdateLogRequest) int64 {
		select {
		case entered <- struct{}{}:
			<-released
		default:
			// Subsequent calls run normally.
		}
		return originalAck(req)
	}

	rep := New(mc, 1, 1, time.Hour)
	rep.StartStep(0)
	rep.AddLog("line0")

	done := make(chan error, 2)
	go func() { done <- rep.Flush(context.Background()) }()

	// Wait for the first flush to be inside UpdateLog.
	<-entered

	// Second flush starts while the first is parked inside the RPC; both
	// read r.logOffset, the first then writes it under lock — race.
	go func() { done <- rep.Flush(context.Background()) }()

	// Give the second goroutine a chance to reach the unprotected read.
	time.Sleep(20 * time.Millisecond)
	close(released)

	for range 2 {
		require.NoError(t, <-done)
	}
}

func TestNewLogMasker_MixedLengths(t *testing.T) {
	m := newLogMasker([]string{"ab", "long-secret", "x"})
	require.NotNil(t, m) // "long-secret" qualifies
	assert.Equal(t, "has ***", m.mask("has long-secret"))
	assert.Contains(t, m.mask("ab still here"), "ab") // "ab" not masked (too short)
}

// TestReporter_FlushClampsJobResultOnInterim verifies the bug 025 fix:
// an interim Flush() must not ship a non-UNSPECIFIED state.Result, even
// if the reporter's internal state already reflects step completions.
// gitea uses the job-level Result as a "task is terminal" signal and
// reconciles step records against the job conclusion when it sees
// terminal — so an interim flush carrying SUCCESS/FAILURE causes
// mid-run steps to be incorrectly stamped with the job conclusion.
//
// Per-step Results must always pass through as-is on both interim and
// close-time flushes; only the job-level field is clamped.
func TestReporter_FlushClampsJobResultOnInterim(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 3, time.Hour)

	// Mid-run state: one step succeeded, two haven't reached terminal.
	rep.StartStep(0)
	rep.FinishStep(0, runnerv1.Result_RESULT_SUCCESS)
	rep.StartStep(1)

	require.NoError(t, rep.Flush(context.Background()))

	calls := mc.getTaskCalls()
	require.Len(t, calls, 1)
	state := calls[0].State

	assert.Equal(t, runnerv1.Result_RESULT_UNSPECIFIED, state.Result,
		"interim Flush must clamp job-level Result to UNSPECIFIED")
	// Per-step Results must NOT be clamped.
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, state.Steps[0].Result)
	assert.Equal(t, runnerv1.Result_RESULT_UNSPECIFIED, state.Steps[1].Result)
	assert.Equal(t, runnerv1.Result_RESULT_UNSPECIFIED, state.Steps[2].Result)
}

// TestReporter_CloseShipsTerminalJobResult is the close-time counterpart:
// the *final* flush from Close must carry the real terminal Result so
// gitea persists the right job conclusion.
func TestReporter_CloseShipsTerminalJobResult(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 2, time.Hour)

	rep.StartStep(0)
	rep.FinishStep(0, runnerv1.Result_RESULT_SUCCESS)
	rep.StartStep(1)
	rep.FinishStep(1, runnerv1.Result_RESULT_FAILURE)

	require.NoError(t, rep.Close(context.Background(), runnerv1.Result_RESULT_FAILURE))

	terminal := mc.getTerminalCall()
	require.NotNil(t, terminal)
	final := terminal.State
	assert.Equal(t, runnerv1.Result_RESULT_FAILURE, final.Result)
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, final.Steps[0].Result)
	assert.Equal(t, runnerv1.Result_RESULT_FAILURE, final.Steps[1].Result)
}

// TestReporter_FlushAfterCloseInternalStateSet covers the subtle
// invariant: even if r.state.Result has been set internally (e.g. by
// Close, or by some hypothetical future caller), an *interim* Flush
// must still clamp. The clamp is keyed off the call site, not internal
// state. This guards against someone "helpfully" setting state.Result
// early in Close before the daemon has stopped.
func TestReporter_FlushAfterInternalResultStillClamps(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)

	// Reach into the reporter to set the internal job result. This
	// simulates Close() landing while a daemon Flush is racing.
	rep.mu.Lock()
	rep.state.Result = runnerv1.Result_RESULT_SUCCESS
	rep.mu.Unlock()

	require.NoError(t, rep.Flush(context.Background()))

	calls := mc.getTaskCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, runnerv1.Result_RESULT_UNSPECIFIED, calls[0].State.Result)
}

// TestFormatStepResults pins the bug 025 diagnostic format. Failing this
// means the slog output the test-cluster agent is parsing has changed
// shape; update both call sites in lockstep.
func TestFormatStepResults(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		assert.Equal(t, "[]", formatStepResults(nil))
	})

	t.Run("mixed", func(t *testing.T) {
		steps := []*runnerv1.StepState{
			{Result: runnerv1.Result_RESULT_SUCCESS},
			{Result: runnerv1.Result_RESULT_SUCCESS},
			{Result: runnerv1.Result_RESULT_FAILURE},
			{Result: runnerv1.Result_RESULT_UNSPECIFIED},
		}
		assert.Equal(t, "0=SUCCESS,1=SUCCESS,2=FAILURE,3=UNSPECIFIED", formatStepResults(steps))
	})
}

// TestReporter_CloseSendsReadbackProbe pins the bug 025 diagnostic
// behavior: after the terminal UpdateTask commits, Close sends an
// additional UpdateTask with state.Result=UNSPECIFIED and no steps.
// This is side-effect-free on gitea/forgejo (their UpdateTaskByState
// early-returns when task.Status.IsDone()) but the response echoes
// what the forge currently thinks the task status is, letting us
// detect drift.
func TestReporter_CloseSendsReadbackProbe(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)

	rep.StartStep(0)
	rep.FinishStep(0, runnerv1.Result_RESULT_SUCCESS)

	require.NoError(t, rep.Close(context.Background(), runnerv1.Result_RESULT_SUCCESS))

	calls := mc.getTaskCalls()
	require.GreaterOrEqual(t, len(calls), 2, "Close must send terminal + readback probe")

	// Terminal call: non-UNSPECIFIED Result, populated Steps.
	terminal := mc.getTerminalCall()
	require.NotNil(t, terminal)
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, terminal.State.Result)
	assert.NotEmpty(t, terminal.State.Steps)

	// Readback probe: UNSPECIFIED, no Steps. Must come after the
	// terminal in call order so it's observing post-commit state.
	probe := calls[len(calls)-1]
	assert.Equal(t, runnerv1.Result_RESULT_UNSPECIFIED, probe.State.Result,
		"readback probe must carry UNSPECIFIED to avoid re-triggering forge-side commit")
	assert.Empty(t, probe.State.Steps,
		"readback probe must carry no Steps so it cannot rewrite forge-side records")
	assert.Equal(t, rep.taskID, probe.State.Id)
}

// Pre and post specs report against no step (-1), and a two-part step
// reports once: started by its first part, finished by its last.
func TestReporter_PreAndPostAndParts(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 2, time.Hour)

	rep.StartStep(-1)
	rep.AddLog("pre")
	rep.FinishStep(-1, runnerv1.Result_RESULT_SUCCESS)

	rep.StartStep(0)
	rep.AddLog("step0")
	rep.FinishStep(0, runnerv1.Result_RESULT_SUCCESS)

	rep.StartStep(1)
	rep.AddLog("step1 a")
	rep.FinishStepPart(1, runnerv1.Result_RESULT_SUCCESS)
	require.NoError(t, rep.Flush(context.Background()))
	steps := mc.getTaskCalls()[0].State.Steps
	assert.Equal(t, runnerv1.Result_RESULT_UNSPECIFIED, steps[1].Result, "step 1 isn't done until its last part")
	started := steps[1].StartedAt.AsTime()

	rep.StartStep(1)
	rep.AddLog("step1 b")
	rep.FinishStep(1, runnerv1.Result_RESULT_SKIPPED)

	rep.StartStep(-1)
	rep.AddLog("post")
	rep.FinishStep(-1, runnerv1.Result_RESULT_FAILURE)

	require.NoError(t, rep.Flush(context.Background()))
	calls := mc.getTaskCalls()
	steps = calls[len(calls)-1].State.Steps
	require.Len(t, steps, 2)

	assert.Equal(t, int64(1), steps[0].LogIndex)
	assert.Equal(t, int64(1), steps[0].LogLength)
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, steps[0].Result)

	assert.Equal(t, int64(2), steps[1].LogIndex)
	assert.Equal(t, int64(2), steps[1].LogLength, "the post line is the job's, not step 1's")
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, steps[1].Result, "a skipped part doesn't hide one that ran")
	assert.Equal(t, started, steps[1].StartedAt.AsTime(), "the second part doesn't restart the step")
	assert.NotNil(t, steps[1].StoppedAt)
}

func TestReporter_FailedPartIsFinal(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)

	rep.StartStep(0)
	rep.FinishStepPart(0, runnerv1.Result_RESULT_FAILURE)
	// The entrypoint stops here: the later parts never report.

	require.NoError(t, rep.Flush(context.Background()))
	steps := mc.getTaskCalls()[0].State.Steps
	assert.Equal(t, runnerv1.Result_RESULT_FAILURE, steps[0].Result)
}

// A skipped step never starts; it still needs a start time, or the forge
// computes its duration from the zero time.
func TestReporter_SkippedStepGetsStartTime(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)

	rep.FinishStep(0, runnerv1.Result_RESULT_SKIPPED)

	require.NoError(t, rep.Flush(context.Background()))
	step := mc.getTaskCalls()[0].State.Steps[0]
	require.NotNil(t, step.StartedAt)
	assert.Equal(t, step.StoppedAt.AsTime(), step.StartedAt.AsTime())
}

// Rows the entrypoint tagged go to the step they name, with the time they
// were produced, however late the controller reads them and whether or not
// the step's state event has arrived yet (#24).
func TestReporter_AddStepLog_RoutesByTag(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 3, time.Hour)
	t0 := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

	rep.AddLog("Action x resolved") // the controller's own, before any step
	rep.AddStepLog(0, at(10), "s0 a")
	rep.AddStepLog(0, at(20), "s0 b")
	rep.AddStepLog(-1, at(25), "between")
	rep.AddStepLog(1, at(30), "s1 a")
	rep.AddStepLog(2, at(40), "s2 a")
	rep.AddStepLog(2, at(50), "s2 b")
	rep.AddStepLog(-1, at(60), "post")
	// The state stream is behind: only now do the steps start and end.
	rep.StartStepAt(0, at(5))
	rep.FinishStepAt(0, runnerv1.Result_RESULT_SUCCESS, at(21))
	rep.StartStepAt(1, at(22))

	require.NoError(t, rep.Flush(context.Background()))

	rows := mc.getLogCalls()[0].Rows
	require.Len(t, rows, 8)
	assert.Equal(t, at(10), rows[1].Time.AsTime())
	assert.Equal(t, at(50), rows[6].Time.AsTime())

	steps := mc.getTaskCalls()[0].State.Steps
	span := func(i int) [2]int64 { return [2]int64{steps[i].LogIndex, steps[i].LogLength} }
	assert.Equal(t, [2]int64{1, 2}, span(0))
	assert.Equal(t, [2]int64{4, 1}, span(1))
	assert.Equal(t, [2]int64{5, 2}, span(2))
	assert.Equal(t, at(5), steps[0].StartedAt.AsTime())
	assert.Equal(t, at(21), steps[0].StoppedAt.AsTime())
	assert.Equal(t, at(22), steps[1].StartedAt.AsTime())
}

// A step's range runs from its first row to its last: a row of another step
// in between (a background process's) doesn't cut it short.
func TestReporter_AddStepLog_RangeSpansInterleavedRows(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 2, time.Hour)
	now := time.Now()

	rep.AddStepLog(0, now, "a")
	rep.AddStepLog(-1, now, "x")
	rep.AddStepLog(0, now, "b")
	require.NoError(t, rep.Flush(context.Background()))

	steps := mc.getTaskCalls()[0].State.Steps
	assert.Equal(t, int64(0), steps[0].LogIndex)
	assert.Equal(t, int64(3), steps[0].LogLength)
}

// Step ranges sent to the forge cover only rows it has acknowledged.
func TestReporter_StepRangesCoverOnlyAckedRows(t *testing.T) {
	mc := newMockClient()
	mc.ackFunc = func(req *runnerv1.UpdateLogRequest) int64 { return req.Index + 1 }
	rep := New(mc, 1, 2, time.Hour)
	now := time.Now()

	rep.AddStepLog(0, now, "a")
	rep.AddStepLog(0, now, "b")
	rep.AddStepLog(1, now, "c")
	require.NoError(t, rep.Flush(context.Background()))

	steps := mc.getTaskCalls()[0].State.Steps
	assert.Equal(t, int64(0), steps[0].LogIndex)
	assert.Equal(t, int64(1), steps[0].LogLength)
	assert.Equal(t, int64(0), steps[1].LogLength)

	mc.ackFunc = func(req *runnerv1.UpdateLogRequest) int64 { return req.Index + int64(len(req.Rows)) }
	require.NoError(t, rep.Flush(context.Background()))
	calls := mc.getTaskCalls()
	steps = calls[len(calls)-1].State.Steps
	assert.Equal(t, [2]int64{0, 2}, [2]int64{steps[0].LogIndex, steps[0].LogLength})
	assert.Equal(t, [2]int64{2, 1}, [2]int64{steps[1].LogIndex, steps[1].LogLength})
}

// A skipped step reported with the entrypoint's time starts and stops then.
func TestReporter_FinishStepAt_SkippedUsesEventTime(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)
	at := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)

	rep.FinishStepAt(0, runnerv1.Result_RESULT_SKIPPED, at)
	require.NoError(t, rep.Flush(context.Background()))
	step := mc.getTaskCalls()[0].State.Steps[0]
	assert.Equal(t, at, step.StartedAt.AsTime())
	assert.Equal(t, at, step.StoppedAt.AsTime())
}

func TestFormatStepLogRanges(t *testing.T) {
	assert.Equal(t, "[]", formatStepLogRanges(nil))
	steps := []*runnerv1.StepState{
		{LogIndex: 3, LogLength: 55},
		{LogIndex: 0, LogLength: 0},
		{LogIndex: 58, LogLength: 2},
	}
	assert.Equal(t, "0=3+55,1=0+0,2=58+2", formatStepLogRanges(steps))
}

// A multi-line message drawbar writes itself (a watch error with the pod's
// last log lines) becomes one row per line: the forge stores a row per line
// and would show a newline inside one as a literal \n (#34). The rows share
// the message's time and step, and the step's range covers them all.
func TestReporter_AddLog_SplitsMultiLineMessage(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 2, time.Hour)

	rep.StartStep(0)
	rep.AddLog("before")
	rep.AddLog("Job execution error: crash-looping\nlast log lines:\n  LINE-ONE\n  LINE-TWO")
	rep.StartStep(1)
	rep.AddLog("after")

	require.NoError(t, rep.Flush(context.Background()))

	rows := mc.getLogCalls()[0].Rows
	var got []string
	for _, r := range rows {
		got = append(got, r.Content)
	}
	assert.Equal(t, []string{
		"before",
		"Job execution error: crash-looping",
		"last log lines:",
		"  LINE-ONE",
		"  LINE-TWO",
		"after",
	}, got)
	for _, r := range rows[2:5] {
		assert.Equal(t, rows[1].Time.AsTime(), r.Time.AsTime(), "one message, one time")
	}

	steps := mc.getTaskCalls()[0].State.Steps
	assert.Equal(t, [2]int64{0, 5}, [2]int64{steps[0].LogIndex, steps[0].LogLength})
	assert.Equal(t, [2]int64{5, 1}, [2]int64{steps[1].LogIndex, steps[1].LogLength})
}

// CRLF line ends split too, and a trailing line end doesn't add
// an empty row.
func TestReporter_AddLog_LineEnds(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)

	rep.AddLog("a\r\nb\r\n")
	rep.AddLog("c\n")
	rep.AddLog("d\n\ne")
	rep.AddLog("")

	require.NoError(t, rep.Flush(context.Background()))

	var got []string
	for _, r := range mc.getLogCalls()[0].Rows {
		got = append(got, r.Content)
	}
	assert.Equal(t, []string{"a", "b", "c", "d", "", "e", ""}, got)
}

// Every row of a split message is masked, and so is a secret whose lines the
// split puts on different rows.
func TestReporter_AddLog_MultiLineMasked(t *testing.T) {
	mc := newMockClient()
	rep := New(mc, 1, 1, time.Hour)
	rep.SetSecrets([]string{"super-secret-value", "first-half-line\nsecond-half-line"})

	rep.StartStep(0)
	rep.AddLog("error:\nlast log lines:\n  token=super-secret-value\n  first-half-line\nsecond-half-line")

	require.NoError(t, rep.Flush(context.Background()))

	var got []string
	for _, r := range mc.getLogCalls()[0].Rows {
		got = append(got, r.Content)
	}
	assert.Equal(t, []string{"error:", "last log lines:", "  token=***", "  ***"}, got)
}
