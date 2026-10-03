package reporter

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordLogs sends slog's default logger, at Debug, to a recorder for the
// rest of the test.
func recordLogs(t *testing.T) *logRecorder {
	t.Helper()
	rec := &logRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(rec))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return rec
}

type logRecorder struct {
	mu      sync.Mutex
	records []slog.Record
}

func (l *logRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (l *logRecorder) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logRecorder) WithGroup(string) slog.Handler            { return l }
func (l *logRecorder) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, r.Clone())
	return nil
}

// at returns the messages logged at level or above, each with its error
// attribute if any.
func (l *logRecorder) at(level slog.Level) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, r := range l.records {
		if r.Level < level {
			continue
		}
		msg := r.Message
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "error" {
				msg += ": " + a.Value.String()
			}
			return true
		})
		out = append(out, msg)
	}
	return out
}

// slowForge answers like the forge, except that one interim UpdateTask
// (the hangOn-th) hangs until its context ends, as it does when gt is slow. It
// records the order of the calls that matter.
type slowForge struct {
	*mockClient
	hangOn    int           // which interim UpdateTask hangs, from 1
	interims  int           // interim UpdateTasks so far
	entered   chan struct{} // closed when the interim UpdateTask hangs
	finalLog  chan struct{} // closed when the final UpdateLog arrives
	finalOnce sync.Once

	emu    sync.Mutex
	events []string
}

func newSlowForge(hangOn int) *slowForge {
	return &slowForge{
		mockClient: newMockClient(),
		hangOn:     hangOn,
		entered:    make(chan struct{}),
		finalLog:   make(chan struct{}),
	}
}

func (f *slowForge) event(e string) {
	f.emu.Lock()
	defer f.emu.Unlock()
	f.events = append(f.events, e)
}

func (f *slowForge) getEvents() []string {
	f.emu.Lock()
	defer f.emu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *slowForge) UpdateLog(ctx context.Context, req *connect.Request[runnerv1.UpdateLogRequest]) (*connect.Response[runnerv1.UpdateLogResponse], error) {
	if req.Msg.NoMore {
		f.event("final log")
		f.finalOnce.Do(func() { close(f.finalLog) })
	}
	return f.mockClient.UpdateLog(ctx, req)
}

func (f *slowForge) UpdateTask(ctx context.Context, req *connect.Request[runnerv1.UpdateTaskRequest]) (*connect.Response[runnerv1.UpdateTaskResponse], error) {
	interim := req.Msg.GetState().GetResult() == runnerv1.Result_RESULT_UNSPECIFIED && len(req.Msg.GetState().GetSteps()) > 0
	if interim {
		f.emu.Lock()
		f.interims++
		blocked := f.interims == f.hangOn
		f.emu.Unlock()
		if blocked {
			f.event("interim flush in flight")
			close(f.entered)
			<-ctx.Done()
			// A call being unwound takes a moment to return. The
			// final upload must not start before it has.
			select {
			case <-f.finalLog:
			case <-time.After(100 * time.Millisecond):
			}
			f.event("interim flush returned")
			return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
		}
	}
	return f.mockClient.UpdateTask(ctx, req)
}

// A task that ends while a periodic flush is in flight (#33): Close stops the
// periodic loop, which says nothing about its own cancellation, before the
// final upload starts; and the final upload still carries every row and the
// result.
func TestReporter_CloseDuringInFlightFlush(t *testing.T) {
	for _, result := range []runnerv1.Result{runnerv1.Result_RESULT_SUCCESS, runnerv1.Result_RESULT_FAILURE} {
		t.Run(result.String(), func(t *testing.T) {
			logs := recordLogs(t)
			f := newSlowForge(1)
			rep := New(f, 1, 2, time.Millisecond)
			rep.StartStep(0)
			rep.AddLog("step 0 line")
			rep.RunDaemon(context.Background())

			select {
			case <-f.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the periodic flush never reached UpdateTask")
			}

			// The task ends while that flush hangs.
			rep.FinishStep(0, runnerv1.Result_RESULT_SUCCESS)
			rep.StartStep(1)
			rep.AddLog("step 1 line")
			rep.FinishStep(1, result)
			require.NoError(t, rep.Close(context.Background(), result))

			assert.Empty(t, logs.at(slog.LevelWarn), "a flush cancelled by Close is not a failure")

			events := f.getEvents()
			require.Contains(t, events, "interim flush returned")
			require.Contains(t, events, "final log")
			assert.Less(t, indexOf(events, "interim flush returned"), indexOf(events, "final log"),
				"the final upload started before the periodic flush stopped: %v", events)

			// Every row reached the forge, in order, and the last call said
			// there are no more.
			var rows []string
			next := int64(0)
			var last *runnerv1.UpdateLogRequest
			for _, c := range f.getLogCalls() {
				for i, r := range c.Rows {
					if c.Index+int64(i) == next {
						rows = append(rows, r.GetContent())
						next++
					}
				}
				last = c
			}
			assert.Equal(t, []string{"step 0 line", "step 1 line"}, rows)
			require.NotNil(t, last)
			assert.True(t, last.NoMore)

			term := f.getTerminalCall()
			require.NotNil(t, term)
			assert.Equal(t, result, term.State.Result)
			require.Len(t, term.State.Steps, 2)
			assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, term.State.Steps[0].Result)
			assert.Equal(t, result, term.State.Steps[1].Result)
			assert.Equal(t, int64(0), term.State.Steps[0].LogIndex)
			assert.Equal(t, int64(1), term.State.Steps[0].LogLength)
			assert.Equal(t, int64(1), term.State.Steps[1].LogIndex)
			assert.Equal(t, int64(1), term.State.Steps[1].LogLength)
		})
	}
}

// The #30 path: the forge answers an interim UpdateTask with CANCELLED, the
// handler closes the reporter with CANCELLED while the next periodic flush is
// in flight. Same outcome: no warning, and the final upload goes out.
func TestReporter_ServerCancelDuringInFlightFlush(t *testing.T) {
	logs := recordLogs(t)
	// The first interim flush is answered CANCELLED; the next one hangs.
	f := newSlowForge(2)
	f.taskResp = &runnerv1.UpdateTaskResponse{
		State: &runnerv1.TaskState{Result: runnerv1.Result_RESULT_CANCELLED},
	}

	rep := New(f, 1, 1, time.Millisecond)
	rep.StartStep(0)
	rep.AddLog("working")
	rep.RunDaemon(context.Background())

	select {
	case <-rep.Cancelled():
	case <-time.After(5 * time.Second):
		t.Fatal("Cancelled() not closed")
	}
	select {
	case <-f.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no periodic flush in flight after the cancel")
	}

	rep.AddLog("drawbar: the run was cancelled; stopping the job")
	require.NoError(t, rep.Close(context.Background(), runnerv1.Result_RESULT_CANCELLED))

	assert.Empty(t, logs.at(slog.LevelWarn))
	events := f.getEvents()
	assert.Less(t, indexOf(events, "interim flush returned"), indexOf(events, "final log"), "%v", events)
	term := f.getTerminalCall()
	require.NotNil(t, term)
	assert.Equal(t, runnerv1.Result_RESULT_CANCELLED, term.State.Result)
	calls := f.getLogCalls()
	lastCall := calls[len(calls)-1]
	assert.True(t, lastCall.NoMore)
	require.NotEmpty(t, lastCall.Rows)
	assert.Equal(t, "drawbar: the run was cancelled; stopping the job", lastCall.Rows[len(lastCall.Rows)-1].GetContent())
}

// A flush that fails while the task runs (network, 5xx, auth) is still a
// warning.
func TestReporter_PeriodicFlushFailureWarns(t *testing.T) {
	logs := recordLogs(t)
	mc := newMockClient()
	mc.logErr = connect.NewError(connect.CodeUnavailable, errors.New("503 from the forge"))
	rep := New(mc, 1, 1, time.Millisecond)
	rep.StartStep(0)
	rep.AddLog("line")
	rep.RunDaemon(context.Background())

	deadline := time.Now().Add(5 * time.Second)
	for len(logs.at(slog.LevelWarn)) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	mc.mu.Lock()
	mc.logErr = nil
	mc.mu.Unlock()
	require.NoError(t, rep.Close(context.Background(), runnerv1.Result_RESULT_SUCCESS))

	warns := logs.at(slog.LevelWarn)
	require.NotEmpty(t, warns)
	assert.Contains(t, warns, "reporter flush error: flushing logs: unavailable: 503 from the forge")
}

// Close bounds the final upload with its own timeout, so a forge that never
// answers can't hold the task handler forever.
func TestReporter_CloseTimesOut(t *testing.T) {
	prev := closeTimeout
	closeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { closeTimeout = prev })

	rep := New(hangingClient{}, 1, 0, time.Hour)
	start := time.Now()
	err := rep.Close(context.Background(), runnerv1.Result_RESULT_SUCCESS)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
}

type hangingClient struct{}

func (hangingClient) UpdateLog(ctx context.Context, _ *connect.Request[runnerv1.UpdateLogRequest]) (*connect.Response[runnerv1.UpdateLogResponse], error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (hangingClient) UpdateTask(ctx context.Context, _ *connect.Request[runnerv1.UpdateTaskRequest]) (*connect.Response[runnerv1.UpdateTaskResponse], error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func indexOf(s []string, v string) int {
	for i, e := range s {
		if e == v {
			return i
		}
	}
	return -1
}
