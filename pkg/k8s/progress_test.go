package k8s

import (
	"context"
	"strings"
	"testing"
	"time"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"github.com/myers/drawbar/pkg/reporter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// A job pod that can't make progress fails fast with the kubelet's or the
// scheduler's reason, instead of sitting until activeDeadlineSeconds (#28).

var testPolicy = WatchConfig{
	PollInterval:         5 * time.Millisecond,
	ImagePullTimeout:     2 * time.Minute,
	CrashLoopRestarts:    3,
	UnschedulableTimeout: 10 * time.Minute,
}

func waiting(name, reason, msg string) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{
		Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: msg}}}
}

func pendingPod(init []corev1.ContainerStatus, main []corev1.ContainerStatus) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod1", Namespace: "default"},
		Status: corev1.PodStatus{
			Phase:                 corev1.PodPending,
			InitContainerStatuses: init,
			ContainerStatuses:     main,
		},
	}
}

func TestProgress_ServiceImagePullFailsAfterTimeout(t *testing.T) {
	p := newProgressWatch(testPolicy, nil)
	pod := pendingPod([]corev1.ContainerStatus{
		waiting("svc-db", "ImagePullBackOff", `Back-off pulling image "postgres:nope"`),
	}, []corev1.ContainerStatus{waiting("runner", "PodInitializing", "")})
	t0 := time.Now()

	assert.Nil(t, p.check(pod, t0), "a pull failing for less than the timeout is waited on")
	assert.Nil(t, p.check(pod, t0.Add(119*time.Second)))
	s := p.check(pod, t0.Add(2*time.Minute))
	require.NotNil(t, s)
	assert.Equal(t, "svc-db", s.container)
	assert.Contains(t, s.Error(), "svc-db")
	assert.Contains(t, s.Error(), "ImagePullBackOff")
	assert.Contains(t, s.Error(), "postgres:nope")
}

func TestProgress_PullTimerCarriesAcrossErrImagePullAndBackOff(t *testing.T) {
	p := newProgressWatch(testPolicy, nil)
	t0 := time.Now()
	pull := pendingPod(nil, []corev1.ContainerStatus{waiting("runner", "ErrImagePull", "not found")})
	backoff := pendingPod(nil, []corev1.ContainerStatus{waiting("runner", "ImagePullBackOff", "back-off")})
	assert.Nil(t, p.check(pull, t0))
	assert.Nil(t, p.check(backoff, t0.Add(time.Minute)))
	assert.NotNil(t, p.check(pull, t0.Add(2*time.Minute)))
}

func TestProgress_PullTimerResetsWhenThePullRecovers(t *testing.T) {
	p := newProgressWatch(testPolicy, nil)
	t0 := time.Now()
	failing := pendingPod(nil, []corev1.ContainerStatus{waiting("runner", "ErrImagePull", "timeout")})
	pulling := pendingPod(nil, []corev1.ContainerStatus{waiting("runner", "ContainerCreating", "")})
	assert.Nil(t, p.check(failing, t0))
	assert.Nil(t, p.check(pulling, t0.Add(time.Minute)))
	assert.Nil(t, p.check(failing, t0.Add(2*time.Minute)), "the timer restarted when the pull recovered")
	assert.NotNil(t, p.check(failing, t0.Add(4*time.Minute)))
}

func TestProgress_ImmediateReasons(t *testing.T) {
	for _, reason := range []string{"InvalidImageName", "CreateContainerConfigError", "CreateContainerError", "RunContainerError", "StartError"} {
		t.Run(reason, func(t *testing.T) {
			p := newProgressWatch(testPolicy, nil)
			pod := pendingPod([]corev1.ContainerStatus{waiting("setup-shim", reason, "boom")}, nil)
			s := p.check(pod, time.Now())
			require.NotNil(t, s)
			assert.Contains(t, s.Error(), "setup-shim")
			assert.Contains(t, s.Error(), reason)
			assert.Contains(t, s.Error(), "boom")
		})
	}
}

func TestProgress_CrashLoopingServiceFailsAfterRestarts(t *testing.T) {
	p := newProgressWatch(testPolicy, nil)
	svc := func(restarts int32) *corev1.Pod {
		cs := waiting("svc-db", "CrashLoopBackOff", "back-off 20s restarting failed container")
		cs.RestartCount = restarts
		cs.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}
		return pendingPod([]corev1.ContainerStatus{cs}, nil)
	}
	now := time.Now()
	assert.Nil(t, p.check(svc(1), now))
	assert.Nil(t, p.check(svc(2), now))
	s := p.check(svc(3), now)
	require.NotNil(t, s)
	assert.True(t, s.crashLoop)
	assert.Contains(t, s.Error(), "svc-db")
	assert.Contains(t, s.Error(), "restarted 3 times")
	assert.Contains(t, s.Error(), "exit code 1")
}

// Between restarts the kubelet leaves a crash-looping native sidecar
// Terminated, not Waiting in CrashLoopBackOff (seen live on gir, #28).
func TestProgress_CrashLoopingSidecarLeftTerminated(t *testing.T) {
	p := newProgressWatch(testPolicy, nil)
	svc := func(restarts int32) *corev1.Pod {
		cs := corev1.ContainerStatus{Name: "svc-crash", RestartCount: restarts, State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}}}
		return pendingPod([]corev1.ContainerStatus{cs}, nil)
	}
	now := time.Now()
	assert.Nil(t, p.check(svc(2), now))
	s := p.check(svc(3), now)
	require.NotNil(t, s)
	assert.True(t, s.crashLoop)
	assert.Contains(t, s.Error(), "svc-crash")
	assert.Contains(t, s.Error(), "exit code 1")
}

// A sidecar that restarted but is running again is not stuck.
func TestProgress_RestartedButRunningIsFine(t *testing.T) {
	p := newProgressWatch(testPolicy, nil)
	cs := corev1.ContainerStatus{Name: "svc-db", RestartCount: 5, State: corev1.ContainerState{
		Running: &corev1.ContainerStateRunning{}}}
	assert.Nil(t, p.check(pendingPod([]corev1.ContainerStatus{cs}, nil), time.Now()))
}

func unschedulablePod(msg string) *corev1.Pod {
	pod := pendingPod(nil, nil)
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
		Reason: corev1.PodReasonUnschedulable, Message: msg,
	}}
	return pod
}

func TestProgress_UnschedulableWaitsThenFails(t *testing.T) {
	rep, mc := newTrackingReporter()
	p := newProgressWatch(testPolicy, rep)
	pod := unschedulablePod("0/1 nodes are available: 1 Insufficient memory.")
	t0 := time.Now()

	assert.Nil(t, p.check(pod, t0))
	assert.Nil(t, p.check(pod, t0.Add(9*time.Minute)))
	s := p.check(pod, t0.Add(10*time.Minute))
	require.NotNil(t, s)
	assert.Contains(t, s.Error(), "Insufficient memory")

	// One waiting notice in the job log, not one per poll.
	rep.Close(context.Background(), runnerv1.Result_RESULT_FAILURE)
	logs := mc.allLogs()
	assert.Equal(t, 1, countContaining(logs, "can't be scheduled yet"))
}

func TestProgress_ScheduledPodResetsTheWait(t *testing.T) {
	p := newProgressWatch(testPolicy, nil)
	t0 := time.Now()
	assert.Nil(t, p.check(unschedulablePod("Insufficient memory"), t0))
	assert.Nil(t, p.check(pendingPod(nil, nil), t0.Add(5*time.Minute)))
	assert.Nil(t, p.check(unschedulablePod("Insufficient memory"), t0.Add(11*time.Minute)))
}

func TestWaitForContainerRunning_ServiceImagePullFails(t *testing.T) {
	client := fake.NewSimpleClientset()
	pod := pendingPod([]corev1.ContainerStatus{
		waiting("svc-db", "ImagePullBackOff", `Back-off pulling image "postgres:nope"`),
	}, nil)
	_, err := client.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	require.NoError(t, err)

	cfg := testPolicy
	cfg.ImagePullTimeout = 30 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err = waitForContainerRunning(ctx, client, "default", "pod1", "runner", cfg, nil)
	require.Error(t, err)
	assert.NotErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "svc-db")
	assert.Contains(t, err.Error(), "ImagePullBackOff")
}

func TestWaitForPod_NoPodFailsWithTheJobsCreateError(t *testing.T) {
	client := fake.NewSimpleClientset()
	_, err := client.CoreV1().Events("default").Create(context.Background(), &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "ev1", Namespace: "default"},
		InvolvedObject: corev1.ObjectReference{Kind: "Job", Name: "test-job", Namespace: "default"},
		Reason:         "FailedCreate",
		Message:        `pods "test-job-abc" is forbidden: exceeded quota: drawbar-jobs-compute`,
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	cfg := testPolicy
	cfg.UnschedulableTimeout = 30 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = waitForPod(ctx, client, "default", "test-job", cfg, nil)
	require.Error(t, err)
	assert.NotErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "exceeded quota")
}

func newTrackingReporter() (*reporter.Reporter, *trackingClient) {
	mc := &trackingClient{}
	return reporter.New(mc, 1, 1, time.Hour), mc
}

func (c *trackingClient) allLogs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, call := range c.logCalls {
		for _, r := range call.Rows {
			out = append(out, r.Content)
		}
	}
	return out
}

func countContaining(lines []string, sub string) int {
	n := 0
	for _, l := range lines {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}
