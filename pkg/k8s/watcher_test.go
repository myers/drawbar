package k8s

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"connectrpc.com/connect"
	"github.com/myers/drawbar/pkg/reporter"
	"github.com/myers/drawbar/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// mockLogStreamer implements LogStreamer for testing.
type mockLogStreamer struct {
	content string
	err     error
}

func (m *mockLogStreamer) StreamLogs(_ context.Context, _, _, _ string) (io.ReadCloser, error) {
	if m.err != nil {
		return nil, m.err
	}
	return io.NopCloser(strings.NewReader(m.content)), nil
}

type noopClient struct{}

func (n *noopClient) UpdateLog(_ context.Context, _ *connect.Request[runnerv1.UpdateLogRequest]) (*connect.Response[runnerv1.UpdateLogResponse], error) {
	return connect.NewResponse(&runnerv1.UpdateLogResponse{AckIndex: 9999}), nil
}

func (n *noopClient) UpdateTask(_ context.Context, _ *connect.Request[runnerv1.UpdateTaskRequest]) (*connect.Response[runnerv1.UpdateTaskResponse], error) {
	return connect.NewResponse(&runnerv1.UpdateTaskResponse{}), nil
}

func newTestReporter(taskID int64, numSteps int) *reporter.Reporter {
	return reporter.New(&noopClient{}, taskID, numSteps, time.Hour)
}

func TestWaitForPod_Found(t *testing.T) {
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			Labels:    map[string]string{"job-name": "test-job"},
		},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	name, err := waitForPod(ctx, client, "default", "test-job", WatchConfig{PollInterval: 10 * time.Millisecond}, nil)
	require.NoError(t, err)
	assert.Equal(t, "test-pod", name)
}

func TestWaitForPod_Timeout(t *testing.T) {
	client := fake.NewSimpleClientset()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err := waitForPod(ctx, client, "default", "nonexistent", WatchConfig{PollInterval: 10 * time.Millisecond}, nil)
	assert.Error(t, err)
}

func TestWaitForContainerRunning(t *testing.T) {
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "runner", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	err = waitForContainerRunning(context.Background(), client, "default", "pod1", "runner", WatchConfig{PollInterval: 10 * time.Millisecond}, nil)
	assert.NoError(t, err)
}

func TestWaitForContainerRunning_ImagePullBackOff(t *testing.T) {
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "runner",
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "back-off"},
					},
				},
			},
		},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	err = waitForContainerRunning(context.Background(), client, "default", "pod1", "runner", WatchConfig{PollInterval: 10 * time.Millisecond}, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "ImagePullBackOff")
}

func TestWaitForContainerRunning_PodFailed(t *testing.T) {
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	err = waitForContainerRunning(context.Background(), client, "default", "pod1", "runner", WatchConfig{PollInterval: 10 * time.Millisecond}, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "pod failed")
	assert.Contains(t, err.Error(), "Evicted")
}

func TestWaitForContainerRunning_PodFailed_InitContainerTerminated(t *testing.T) {
	// When an init container terminates non-zero and pod-level Reason is
	// empty, the error must still name the failing container, exit code,
	// and termination reason — that's the diagnostic info the CI UI gets.
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			InitContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "svc-buildkit",
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 1,
							Reason:   "Error",
						},
					},
				},
			},
		},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	err = waitForContainerRunning(context.Background(), client, "default", "pod1", "runner", WatchConfig{PollInterval: 10 * time.Millisecond}, nil)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "pod failed")
	assert.Contains(t, msg, "init container svc-buildkit")
	assert.Contains(t, msg, "exit code 1")
	assert.Contains(t, msg, "Error")
}

func TestWaitForContainerRunning_PodFailed_SidecarCrashLoopBackOff(t *testing.T) {
	// A sidecar init container in CrashLoopBackOff has its terminal state
	// in LastTerminationState, not State (current State is Waiting). The
	// error must surface the previous-termination reason and exit code so
	// users can diagnose without kubectl.
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			InitContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "svc-buildkit",
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{
							Reason: "CrashLoopBackOff",
						},
					},
					LastTerminationState: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{
							ExitCode: 1,
							Reason:   "Error",
						},
					},
				},
			},
		},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	err = waitForContainerRunning(context.Background(), client, "default", "pod1", "runner", WatchConfig{PollInterval: 10 * time.Millisecond}, nil)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "init container svc-buildkit")
	assert.Contains(t, msg, "exit code 1")
}

func TestWaitForContainerRunning_PodFailed_PrefersFailingInitOverHealthyOnes(t *testing.T) {
	// With multiple init containers, only the failing one should be named.
	// (We pick the first non-zero / waiting-with-LastTerminationState entry.)
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			InitContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "svc-postgres",
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"},
					},
				},
				{
					Name: "setup-shim",
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{ExitCode: 2, Reason: "Error"},
					},
				},
			},
		},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	err = waitForContainerRunning(context.Background(), client, "default", "pod1", "runner", WatchConfig{PollInterval: 10 * time.Millisecond}, nil)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "setup-shim")
	assert.Contains(t, msg, "exit code 2")
	assert.NotContains(t, msg, "svc-postgres")
}

func TestGetContainerResult_Success(t *testing.T) {
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "runner", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
			},
		},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	result, err := getContainerResult(context.Background(), client, "default", "pod1")
	require.NoError(t, err)
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, result)
}

func TestGetContainerResult_Failure(t *testing.T) {
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "runner", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}},
			},
		},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	result, err := getContainerResult(context.Background(), client, "default", "pod1")
	require.NoError(t, err)
	assert.Equal(t, runnerv1.Result_RESULT_FAILURE, result)
}

func TestGetContainerResult_NoRunnerContainer(t *testing.T) {
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "other-container", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
			},
		},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	result, err := getContainerResult(context.Background(), client, "default", "pod1")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not found")
	assert.Equal(t, runnerv1.Result_RESULT_FAILURE, result)
}

func TestWaitForContainerRunning_AlreadyTerminated(t *testing.T) {
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "runner", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
			},
		},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	// Already terminated should return nil (not block).
	err = waitForContainerRunning(context.Background(), client, "default", "pod1", "runner", WatchConfig{PollInterval: 10 * time.Millisecond}, nil)
	assert.NoError(t, err)
}

func TestRouteStateEvent_Start(t *testing.T) {
	rep := newTestReporter(1, 2)
	routeStateEvent(types.StateEvent{Event: "start", Step: 0, Name: "Build"}, rep)
	// No panic, reporter step started.
}

func TestRouteStateEvent_End_Success(t *testing.T) {
	rep := newTestReporter(1, 2)
	rep.StartStep(0)
	routeStateEvent(types.StateEvent{Event: "end", Step: 0, Name: "Build", ExitCode: 0}, rep)
}

func TestRouteStateEvent_End_Failure(t *testing.T) {
	rep := newTestReporter(1, 2)
	rep.StartStep(0)
	routeStateEvent(types.StateEvent{Event: "end", Step: 0, Name: "Build", ExitCode: 1}, rep)
}

// Events carry the forge step they report against, so the manifest index
// (Step) doesn't matter: here a post spec at manifest index 3 reports against
// no step, and a composite's first part doesn't finish its step.
func TestRouteStateEvent_UsesReportIndex(t *testing.T) {
	mc := &trackingClient{}
	rep := reporter.New(mc, 1, 2, time.Hour)
	idx := func(i int) *int { return &i }

	routeStateEvent(types.StateEvent{Event: "start", Step: 0, Report: idx(1), Partial: true}, rep)
	routeStateEvent(types.StateEvent{Event: "end", Step: 0, Report: idx(1), Partial: true}, rep)
	routeStateEvent(types.StateEvent{Event: "start", Step: 3, Report: idx(-1)}, rep)
	routeStateEvent(types.StateEvent{Event: "end", Step: 3, Report: idx(-1)}, rep)
	require.NoError(t, rep.Flush(context.Background()))

	mc.mu.Lock()
	steps := mc.taskCalls[len(mc.taskCalls)-1].State.Steps
	mc.mu.Unlock()
	assert.Nil(t, steps[0].StartedAt, "manifest index 0 is not forge step 0")
	assert.NotNil(t, steps[1].StartedAt)
	assert.Equal(t, runnerv1.Result_RESULT_UNSPECIFIED, steps[1].Result, "a partial end doesn't finish the step")

	routeStateEvent(types.StateEvent{Event: "end", Step: 1, Report: idx(1)}, rep)
	require.NoError(t, rep.Flush(context.Background()))
	mc.mu.Lock()
	steps = mc.taskCalls[len(mc.taskCalls)-1].State.Steps
	mc.mu.Unlock()
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, steps[1].Result)
}

// --- streamLogs ---

func TestStreamLogs(t *testing.T) {
	streamer := &mockLogStreamer{content: "line1\nline2\nline3\n"}

	mc := &trackingClient{}
	rep := reporter.New(mc, 1, 1, time.Hour)
	rep.StartStep(0)

	err := streamLogs(context.Background(), streamer, "ns", "pod", "runner", rep, nil)
	assert.NoError(t, err)

	// Flush to capture logs.
	rep.Flush(context.Background())

	mc.mu.Lock()
	defer mc.mu.Unlock()
	require.NotEmpty(t, mc.logCalls)
	// Should have 3 log lines.
	totalRows := 0
	for _, call := range mc.logCalls {
		totalRows += len(call.Rows)
	}
	assert.Equal(t, 3, totalRows)
}

func TestStreamLogs_Error(t *testing.T) {
	streamer := &mockLogStreamer{err: fmt.Errorf("connection refused")}
	rep := newTestReporter(1, 1)

	err := streamLogs(context.Background(), streamer, "ns", "pod", "runner", rep, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "connection refused")
}

// trackingClient records UpdateLog/UpdateTask calls for assertion.
type trackingClient struct {
	mu        sync.Mutex
	logCalls  []*runnerv1.UpdateLogRequest
	taskCalls []*runnerv1.UpdateTaskRequest
}

func (c *trackingClient) UpdateLog(_ context.Context, req *connect.Request[runnerv1.UpdateLogRequest]) (*connect.Response[runnerv1.UpdateLogResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logCalls = append(c.logCalls, req.Msg)
	ack := req.Msg.Index + int64(len(req.Msg.Rows))
	return connect.NewResponse(&runnerv1.UpdateLogResponse{AckIndex: ack}), nil
}

func (c *trackingClient) UpdateTask(_ context.Context, req *connect.Request[runnerv1.UpdateTaskRequest]) (*connect.Response[runnerv1.UpdateTaskResponse], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.taskCalls = append(c.taskCalls, req.Msg)
	return connect.NewResponse(&runnerv1.UpdateTaskResponse{}), nil
}

// --- watchJobWith ---

func TestWatchJobWith_Success(t *testing.T) {
	client := fake.NewSimpleClientset()
	ns := "default"
	jobName := "test-job"

	// Pre-create pod with terminated runner container (exit 0).
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-pod", Namespace: ns,
			Labels: map[string]string{"job-name": jobName},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "runner",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
			}},
		},
	}
	_, err := client.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	logStreamer := &mockLogStreamer{content: "build output\n"}
	rep := newTestReporter(1, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	result, err := watchJobWith(ctx, client, logStreamer, ns, jobName, rep, WatchConfig{PollInterval: 20 * time.Millisecond})
	require.NoError(t, err)
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, result)
}

func TestWatchJobWith_Failure(t *testing.T) {
	client := fake.NewSimpleClientset()
	ns := "default"
	jobName := "fail-job"

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "fail-pod", Namespace: ns,
			Labels: map[string]string{"job-name": jobName},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "runner",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
			}},
		},
	}
	_, err := client.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	logStreamer := &mockLogStreamer{content: "error output\n"}
	rep := newTestReporter(1, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	result, err := watchJobWith(ctx, client, logStreamer, ns, jobName, rep, WatchConfig{PollInterval: 20 * time.Millisecond})
	require.NoError(t, err)
	assert.Equal(t, runnerv1.Result_RESULT_FAILURE, result)
}

func TestDefaultWatchConfig(t *testing.T) {
	cfg := DefaultWatchConfig()
	assert.Equal(t, 500*time.Millisecond, cfg.PollInterval)
	assert.Nil(t, cfg.Streamer)
}

func TestWatchJob_UsesConfigStreamer(t *testing.T) {
	client := fake.NewSimpleClientset()
	ns := "default"
	jobName := "cfg-job"

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cfg-pod", Namespace: ns,
			Labels: map[string]string{"job-name": jobName},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "runner",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
			}},
		},
	}
	_, err := client.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	logStreamer := &mockLogStreamer{content: ""}
	rep := newTestReporter(1, 0)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// WatchJob (the public function) should use the Streamer from config.
	result, err := WatchJob(ctx, client, ns, jobName, rep, WatchConfig{
		PollInterval: 20 * time.Millisecond,
		Streamer:     logStreamer,
	})
	require.NoError(t, err)
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, result)
}

func TestWaitForContainerRunning_ErrImagePull(t *testing.T) {
	client := fake.NewSimpleClientset()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name: "runner",
					State: corev1.ContainerState{
						Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "image not found"},
					},
				},
			},
		},
	}
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	err = waitForContainerRunning(context.Background(), client, "default", "pod1", "runner", WatchConfig{PollInterval: 10 * time.Millisecond}, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "ErrImagePull")
}

// --- streamStateFileWith and drainStateFile ---

// recordingLogStreamer serves a single canned output string from
// StreamLogs and records which container was asked for. Used by the
// state-stream-via-logs tests (bug 026 refactor).
type recordingLogStreamer struct {
	mu     sync.Mutex
	calls  []string // container names requested
	output string
	err    error
}

func (r *recordingLogStreamer) StreamLogs(_ context.Context, _, _, container string) (io.ReadCloser, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, container)
	if r.err != nil {
		return nil, r.err
	}
	return io.NopCloser(strings.NewReader(r.output)), nil
}

func (r *recordingLogStreamer) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *recordingLogStreamer) callAt(i int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[i]
}

func TestStreamStateFile_RoutesAllEvents(t *testing.T) {
	rep := newTestReporter(1, 3)
	jsonl := `{"event":"start","step":0,"name":"checkout","time":"2026-05-06T14:35:54Z"}
{"event":"end","step":0,"name":"checkout","exit_code":0,"time":"2026-05-06T14:35:58Z"}
{"event":"start","step":1,"name":"build","time":"2026-05-06T14:35:58Z"}
`
	streamer := &recordingLogStreamer{output: jsonl}

	off, err := streamStateFileWith(context.Background(), streamer, "ns", "pod", rep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if off != 3 {
		t.Errorf("offset = %d, want 3", off)
	}
	if streamer.callCount() != 1 {
		t.Errorf("call count = %d, want 1 (one log-stream open)", streamer.callCount())
	}
	if got := streamer.callAt(0); got != "state-agent" {
		t.Errorf("called container = %q, want state-agent", got)
	}
}

func TestStreamStateFile_MalformedLineSkipped(t *testing.T) {
	rep := newTestReporter(1, 2)
	jsonl := `{not json}
{"event":"start","step":0,"name":"a","time":"t"}
`
	streamer := &recordingLogStreamer{output: jsonl}

	off, err := streamStateFileWith(context.Background(), streamer, "ns", "pod", rep)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if off != 2 {
		t.Errorf("offset = %d, want 2 (both lines counted)", off)
	}
}

func TestStreamStateFile_OpenError(t *testing.T) {
	// If StreamLogs returns an error (e.g. state-agent container not
	// yet ready), the function returns the wrapped error without
	// crashing. The watcher's outer retry/wait logic handles
	// recovery; we just surface the failure.
	rep := newTestReporter(1, 0)
	streamer := &recordingLogStreamer{err: fmt.Errorf("container not running")}

	off, err := streamStateFileWith(context.Background(), streamer, "ns", "pod", rep)
	if err == nil {
		t.Errorf("expected error, got nil")
	}
	if off != 0 {
		t.Errorf("offset = %d, want 0", off)
	}
}

// --- waitForContainerTerminated ---

func TestWaitForContainerTerminated_AlreadyTerminated(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "runner", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
			},
		},
	})

	err := waitForContainerTerminated(context.Background(), client, "default", "pod1", "runner", time.Second, 10*time.Millisecond)
	assert.NoError(t, err)
}

func TestWaitForContainerTerminated_TransitionsFromRunning(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "runner", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	})

	// After a short delay, flip the pod's runner container to Terminated.
	go func() {
		time.Sleep(40 * time.Millisecond)
		_, _ = client.CoreV1().Pods("default").UpdateStatus(context.Background(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "runner", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}},
				},
			},
		}, metav1.UpdateOptions{})
	}()

	err := waitForContainerTerminated(context.Background(), client, "default", "pod1", "runner", time.Second, 10*time.Millisecond)
	assert.NoError(t, err)
}

func TestWaitForContainerTerminated_TimesOut(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "runner", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	})

	// Container stays Running. Helper should return a deadline-exceeded error
	// distinguishable from the parent ctx being cancelled.
	err := waitForContainerTerminated(context.Background(), client, "default", "pod1", "runner", 50*time.Millisecond, 10*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not terminate")
}

// erroringLogStreamer yields some bytes, then returns a non-EOF error on the
// next read. Models the apiserver-flap scenario: stream opens, delivers some
// log, then the connection drops mid-job.
type erroringLogStreamer struct {
	content string
	readErr error
}

type errReader struct {
	rest io.Reader
	err  error
}

func (r *errReader) Read(p []byte) (int, error) {
	n, err := r.rest.Read(p)
	if err == io.EOF {
		// Substitute the configured non-EOF error.
		return n, r.err
	}
	return n, err
}

func (r *errReader) Close() error { return nil }

func (s *erroringLogStreamer) StreamLogs(_ context.Context, _, _, _ string) (io.ReadCloser, error) {
	return &errReader{rest: strings.NewReader(s.content), err: s.readErr}, nil
}

// TestWatchJobWith_LogStreamErrorWaitsForTermination simulates Finding A's
// scenario: the log stream breaks mid-job (non-EOF error) while the runner
// container is still Running. The function must wait for the container to
// terminate before reading exit code, not immediately fall through to
// "runner container status not found" and report a healthy job as failed.
func TestWatchJobWith_LogStreamErrorWaitsForTermination(t *testing.T) {
	client := fake.NewSimpleClientset()
	ns := "default"
	jobName := "flap-job"

	// Pod starts with the runner container Running, not Terminated.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "flap-pod", Namespace: ns,
			Labels: map[string]string{"job-name": jobName},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "runner",
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
	_, err := client.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	// After log error fires, transition the container to Terminated(ExitCode=0).
	go func() {
		time.Sleep(80 * time.Millisecond)
		_, _ = client.CoreV1().Pods(ns).UpdateStatus(context.Background(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "flap-pod", Namespace: ns,
				Labels: map[string]string{"job-name": jobName}},
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "runner",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
				}},
			},
		}, metav1.UpdateOptions{})
	}()

	logStreamer := &erroringLogStreamer{
		content: "build output\n",
		readErr: fmt.Errorf("connection reset by peer"),
	}
	rep := newTestReporter(1, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := watchJobWith(ctx, client, logStreamer, ns, jobName, rep, WatchConfig{PollInterval: 20 * time.Millisecond})
	require.NoError(t, err)
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, result)
}

// TestWatchJobWith_EOFWaitsForTerminationStatus is the bug 023 regression.
// When streamLogs returns nil (clean container exit), the kubelet may not
// have propagated containerStatuses[*].state.terminated to the apiserver
// yet — the running-container set is GC'd before the status update lands.
// In that window, post-exit drain exec fails with "container not found"
// and a naive read of pod status sees Running, not Terminated, and we'd
// report failure on a healthy job. watchJobWith must wait for Terminated
// to propagate before reading the exit code.
func TestWatchJobWith_EOFWaitsForTerminationStatus(t *testing.T) {
	client := fake.NewSimpleClientset()
	ns := "default"
	jobName := "eof-job"

	// Pod starts with the runner container Running. EOF on log stream means
	// the container has exited, but the apiserver hasn't seen Terminated yet.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "eof-pod", Namespace: ns,
			Labels: map[string]string{"job-name": jobName},
		},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "runner",
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
	_, err := client.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	// Simulate the kubelet propagating Terminated(ExitCode=0) shortly after
	// the log stream EOFs.
	go func() {
		time.Sleep(80 * time.Millisecond)
		_, _ = client.CoreV1().Pods(ns).UpdateStatus(context.Background(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "eof-pod", Namespace: ns,
				Labels: map[string]string{"job-name": jobName}},
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "runner",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
				}},
			},
		}, metav1.UpdateOptions{})
	}()

	logStreamer := &mockLogStreamer{content: "build output\n"} // clean EOF
	rep := newTestReporter(1, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := watchJobWith(ctx, client, logStreamer, ns, jobName, rep,
		WatchConfig{PollInterval: 20 * time.Millisecond})
	require.NoError(t, err)
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, result)
}

// TestWaitForContainerTerminated_LogsWhenWaitingActuallySpins is the TDD
// follow-up to bug 023. The wait now runs unconditionally, including the
// fast happy path where pod status is already Terminated. To keep that
// happy path silent (no log spam per task) but still surface the slow
// kubelet-status-update path for debugging, the helper must log only
// when the first poll observed a non-terminal state.
func TestWaitForContainerTerminated_LogsWhenWaitingActuallySpins(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))

	client := fake.NewSimpleClientset()
	ns := "default"

	// Pod starts Running — the wait will have to spin at least once.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "slow-pod", Namespace: ns},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "runner",
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
	_, err := client.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	go func() {
		time.Sleep(60 * time.Millisecond)
		_, _ = client.CoreV1().Pods(ns).UpdateStatus(context.Background(), &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "slow-pod", Namespace: ns},
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "runner",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
				}},
			},
		}, metav1.UpdateOptions{})
	}()

	err = waitForContainerTerminated(context.Background(), client, ns, "slow-pod", "runner",
		2*time.Second, 20*time.Millisecond)
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "waiting for runner container status to propagate",
		"expected an info log when the wait had to spin; got: %q", buf.String())
}

// TestWaitForContainerTerminated_SilentWhenAlreadyTerminated locks in the
// other half of the contract: if the pod is already Terminated on the very
// first poll, the wait must return without logging — every healthy task
// goes through this path now and we don't want one info log per task.
func TestWaitForContainerTerminated_SilentWhenAlreadyTerminated(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	client := fake.NewSimpleClientset()
	ns := "default"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "fast-pod", Namespace: ns},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "runner",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
			}},
		},
	}
	_, err := client.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	err = waitForContainerTerminated(context.Background(), client, ns, "fast-pod", "runner",
		2*time.Second, 20*time.Millisecond)
	require.NoError(t, err)
	assert.NotContains(t, buf.String(), "waiting for runner container status to propagate",
		"expected no log on the fast happy path; got: %q", buf.String())
}

func TestWaitForContainerTerminated_PodNotFound(t *testing.T) {
	// Empty fake clientset — the pod doesn't exist. The helper should treat
	// NotFound as terminal and return nil so getContainerResult's existing
	// diagnostic surfaces, rather than timing out with "did not terminate".
	client := fake.NewSimpleClientset()

	err := waitForContainerTerminated(context.Background(), client, "default", "ghost-pod", "runner",
		200*time.Millisecond, 10*time.Millisecond)
	assert.NoError(t, err)
}

func TestWaitForContainerTerminated_PodPhaseFailed(t *testing.T) {
	// Pod evicted: Phase=Failed but the runner container's State is still
	// Running (eviction races the container state). The helper should treat
	// Phase=Failed as terminal — the pod is dead and won't update further.
	client := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "runner", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	})

	err := waitForContainerTerminated(context.Background(), client, "default", "pod1", "runner",
		200*time.Millisecond, 10*time.Millisecond)
	assert.NoError(t, err)
}

func TestWaitForContainerTerminated_PodPhaseSucceeded(t *testing.T) {
	// Symmetric to the Failed test: Phase=Succeeded with runner still
	// reported as Running. Helper should treat the pod as terminal rather
	// than spin to timeout.
	client := fake.NewSimpleClientset(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded,
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "runner", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			},
		},
	})

	err := waitForContainerTerminated(context.Background(), client, "default", "pod1", "runner",
		200*time.Millisecond, 10*time.Millisecond)
	assert.NoError(t, err)
}

// A short job's log is read in one burst, and here the whole runner log
// arrives before any state event. The entrypoint's tags still put each line
// under its step with the time it was produced, and each step's range holds
// only rows from between its start and end (#24).
func TestStreamLogs_TaggedLinesAgreeWithStepTimes(t *testing.T) {
	t0 := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	stamp := func(ms int) string { return at(ms).Format(time.RFC3339Nano) }
	idx := func(i int) *int { return &i }

	var log strings.Builder
	for _, l := range []struct {
		ms   int
		step int
		text string
	}{
		{5, -1, "pre output"},
		{110, 0, "s0 first"},
		{2110, 0, "s0 second"},
		{2130, 1, "s1 first"},
		{4130, 1, "s1 second"},
		{4150, 1, "s1 part two"},
		{4160, 1, "::add-mask::hunter2hunter2"},
		{4170, 1, "leaked hunter2hunter2"},
		{6200, -1, "post output"},
	} {
		log.WriteString(types.FormatLogLine(at(l.ms), l.step, l.text) + "\n")
	}
	events := []types.StateEvent{
		{Event: "start", Step: 0, Report: idx(-1), Time: stamp(1)},
		{Event: "end", Step: 0, Report: idx(-1), Time: stamp(6)},
		{Event: "start", Step: 1, Report: idx(0), Time: stamp(100)},
		{Event: "end", Step: 1, Report: idx(0), Time: stamp(2120)},
		{Event: "start", Step: 2, Report: idx(1), Partial: true, Time: stamp(2125)},
		{Event: "end", Step: 2, Report: idx(1), Partial: true, Time: stamp(4140)},
		{Event: "start", Step: 3, Report: idx(1), Time: stamp(4145)},
		{Event: "end", Step: 3, Report: idx(1), Time: stamp(4180)},
		{Event: "start", Step: 4, Report: idx(-1), Time: stamp(6190)},
		{Event: "end", Step: 4, Report: idx(-1), Time: stamp(6210)},
	}

	mc := &trackingClient{}
	rep := reporter.New(mc, 1, 2, time.Hour)
	require.NoError(t, streamLogs(context.Background(), &mockLogStreamer{content: log.String()},
		"ns", "pod", "runner", rep, reporter.NewCommandProcessor(rep, false)))
	for _, ev := range events {
		routeStateEvent(ev, rep)
	}
	require.NoError(t, rep.Flush(context.Background()))

	mc.mu.Lock()
	var rows []*runnerv1.LogRow
	for _, c := range mc.logCalls {
		rows = append(rows, c.Rows...)
	}
	steps := mc.taskCalls[len(mc.taskCalls)-1].State.Steps
	mc.mu.Unlock()

	contents := make([]string, len(rows))
	for i, r := range rows {
		contents[i] = r.Content
	}
	require.Equal(t, []string{"pre output", "s0 first", "s0 second", "s1 first", "s1 second",
		"s1 part two", "leaked ***", "post output"}, contents, "add-mask applied, command dropped")
	assert.Equal(t, at(110), rows[1].Time.AsTime(), "rows carry the entrypoint's time")

	want := map[int][]string{0: {"s0 first", "s0 second"}, 1: {"s1 first", "s1 second", "s1 part two", "leaked ***"}}
	for i, step := range steps {
		got := contents[step.LogIndex : step.LogIndex+step.LogLength]
		assert.Equal(t, want[i], got, "step %d", i)
		for _, r := range rows[step.LogIndex : step.LogIndex+step.LogLength] {
			tm := r.Time.AsTime()
			assert.False(t, tm.Before(step.StartedAt.AsTime()) || tm.After(step.StoppedAt.AsTime()),
				"step %d row %q at %s outside [%s, %s]", i, r.Content, tm, step.StartedAt.AsTime(), step.StoppedAt.AsTime())
		}
	}
	assert.Equal(t, at(100), steps[0].StartedAt.AsTime())
	assert.Equal(t, at(4180), steps[1].StoppedAt.AsTime())
}

// Lines without a tag (an entrypoint crash, an old entrypoint) still go to
// the step the state events say is running.
func TestStreamLogs_UntaggedLineFollowsState(t *testing.T) {
	mc := &trackingClient{}
	rep := reporter.New(mc, 1, 2, time.Hour)
	rep.StartStep(1)
	require.NoError(t, streamLogs(context.Background(), &mockLogStreamer{content: "panic: boom\n"},
		"ns", "pod", "runner", rep, nil))
	require.NoError(t, rep.Flush(context.Background()))

	mc.mu.Lock()
	defer mc.mu.Unlock()
	steps := mc.taskCalls[0].State.Steps
	assert.Equal(t, int64(1), steps[1].LogLength)
	assert.Equal(t, "panic: boom", mc.logCalls[0].Rows[0].Content)
}

// A step name from state.jsonl reaches the controller's log masked as the
// job log is, secrets and ::add-mask:: values alike: the entrypoint masks
// only the secrets it knows, and a step can write state.jsonl itself (#35).
func TestRouteStateEvent_MasksNameInControllerLog(t *testing.T) {
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	var buf bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))

	rep := newTestReporter(1, 2)
	rep.SetSecrets([]string{"s3cr3t-dummy-value"})
	rep.AddMask("added-mask-value")
	for _, ev := range []string{"start", "end", "skip"} {
		routeStateEvent(types.StateEvent{Event: ev, Step: 0, Name: "Leak s3cr3t-dummy-value added-mask-value"}, rep)
	}
	out := buf.String()
	assert.Equal(t, 3, strings.Count(out, "Leak *** ***"), out)
	assert.NotContains(t, out, "s3cr3t-dummy-value")
	assert.NotContains(t, out, "added-mask-value")
}
