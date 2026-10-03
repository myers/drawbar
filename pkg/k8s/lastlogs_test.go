package k8s

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// A failing container's last log lines never show the kubelet's own error
// text as if the container had printed it (#32).

const kubeletNoLogs = "unable to retrieve container logs for containerd://b99ce0adc06d\n"

// fakeLogs answers a log fetch per instance: previous or current.
type fakeLogs struct {
	previous, current       string
	previousErr, currentErr error
	asked                   []bool
}

func (f *fakeLogs) fetch(previous bool) (string, error) {
	f.asked = append(f.asked, previous)
	if previous {
		return f.previous, f.previousErr
	}
	return f.current, f.currentErr
}

func TestLastLogLines_RestartedContainerReadsThePreviousInstance(t *testing.T) {
	f := &fakeLogs{previous: "CRASH-MARKER\n", currentErr: errors.New("container is waiting to start")}
	got := lastLogLines(f.fetch, false)
	assert.Equal(t, "  CRASH-MARKER", got)
	assert.Equal(t, []bool{true}, f.asked, "the previous instance is the one that failed")
}

func TestLastLogLines_TerminatedContainerReadsTheCurrentInstance(t *testing.T) {
	f := &fakeLogs{previous: kubeletNoLogs, current: "CRASH-MARKER\nbye\n"}
	got := lastLogLines(f.fetch, true)
	assert.Equal(t, "  CRASH-MARKER\n  bye", got)
	assert.Equal(t, []bool{false}, f.asked)
}

// A sidecar left Terminated between restarts: the kubelet may have rotated
// the previous instance away, and says so in a 200 body (seen live, #28).
func TestLastLogLines_KubeletErrorBodyIsNotContainerOutput(t *testing.T) {
	f := &fakeLogs{previous: kubeletNoLogs, current: "CRASH-MARKER\n"}
	got := lastLogLines(f.fetch, false)
	assert.Equal(t, "  CRASH-MARKER", got, "falls back to the other instance")
	assert.NotContains(t, got, "unable to retrieve")
}

func TestLastLogLines_NoLogsSaysWhy(t *testing.T) {
	f := &fakeLogs{previous: kubeletNoLogs, currentErr: errors.New("container is waiting to start")}
	got := lastLogLines(f.fetch, false)
	assert.Contains(t, got, "(no logs: ")
	assert.Contains(t, got, "previous instance: the kubelet has no log for it (unable to retrieve container logs for containerd://b99ce0adc06d)")
	assert.Contains(t, got, "current instance: container is waiting to start")
	assert.NotContains(t, got, "\n")
}

func TestLastLogLines_EmptyOutputSaysSo(t *testing.T) {
	f := &fakeLogs{previous: "", current: "\n"}
	got := lastLogLines(f.fetch, true)
	assert.Equal(t, "  (no logs: the container printed nothing)", got)
}

func TestLastLogLines_OtherKubeletErrorBody(t *testing.T) {
	f := &fakeLogs{current: "failed to try resolving symlinks in path \"/var/log/pods/x/0.log\": lstat: no such file or directory\n",
		previousErr: errors.New("previous terminated container \"svc\" not found")}
	got := lastLogLines(f.fetch, true)
	assert.Contains(t, got, "(no logs: ")
	assert.Contains(t, got, "current instance: the kubelet has no log for it (failed to try resolving symlinks")
}

// The crash-loop check records which instance failed, so the log read
// starts there.
func TestProgress_CrashLoopRecordsWhichInstanceFailed(t *testing.T) {
	left := corev1.ContainerStatus{Name: "svc-crash", RestartCount: 3, State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}}
	s := newProgressWatch(testPolicy, nil).check(pendingPod([]corev1.ContainerStatus{left}, nil), time.Now())
	require.NotNil(t, s)
	assert.True(t, s.terminated)

	backoff := waiting("svc-crash", "CrashLoopBackOff", "")
	backoff.RestartCount = 3
	backoff.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1}
	s = newProgressWatch(testPolicy, nil).check(pendingPod([]corev1.ContainerStatus{backoff}, nil), time.Now())
	require.NotNil(t, s)
	assert.False(t, s.terminated)
}

func TestStuckError_CrashLoopCarriesLastLogLines(t *testing.T) {
	client := fake.NewSimpleClientset() // every log read returns "fake logs"
	err := stuckError(context.Background(), client, "default", "pod1",
		&stuckPod{container: "svc-crash", reason: "crash-looping", crashLoop: true, terminated: true})
	assert.Equal(t, "job pod can't make progress: container svc-crash: crash-looping\nlast log lines:\n  fake logs", err.Error())
}
