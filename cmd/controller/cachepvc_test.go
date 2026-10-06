package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	snapshotfake "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned/fake"
	"github.com/myers/drawbar/pkg/k8s"
	"github.com/myers/drawbar/pkg/labels"
	forgeserver "github.com/myers/drawbar/pkg/server"
	"github.com/myers/drawbar/pkg/snapshot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func cachePVC(name, ns, taskID string) *corev1.PersistentVolumeClaim {
	l := map[string]string{"app.kubernetes.io/managed-by": "drawbar"}
	if taskID != "" {
		l["drawbar.dev/task-id"] = taskID
	}
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: l}}
}

func pvcExists(t *testing.T, client *fake.Clientset, ns, name string) bool {
	t.Helper()
	_, err := client.CoreV1().PersistentVolumeClaims(ns).Get(context.Background(), name, metav1.GetOptions{})
	return err == nil
}

// The reaper deletes a cache PVC whose task the controller isn't running,
// such as cache-172 that sat Bound for 3.5 days, and leaves the running
// tasks' PVCs and anything that isn't a cache PVC (#40).
func TestReapCachePVCs(t *testing.T) {
	ns := "test-ns"
	other := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "drawbar-cache", Namespace: ns,
		Labels: map[string]string{"app.kubernetes.io/managed-by": "drawbar"}}}
	client := fake.NewSimpleClientset(
		cachePVC("cache-171", ns, "171"),
		cachePVC("cache-172", ns, "172"),
		cachePVC("cache-junk", ns, "not-a-number"),
		other,
	)
	running := newTaskSet()
	running.add(171)

	reaped := reapCachePVCs(context.Background(), client, ns, running)

	assert.Equal(t, 2, reaped)
	assert.True(t, pvcExists(t, client, ns, "cache-171"), "a running task's PVC stays")
	assert.False(t, pvcExists(t, client, ns, "cache-172"), "a leaked PVC goes")
	assert.False(t, pvcExists(t, client, ns, "cache-junk"), "a PVC with an unreadable task id belongs to no running task")
	assert.True(t, pvcExists(t, client, ns, "drawbar-cache"), "a PVC without a task id isn't a cache PVC")
}

// A PVC already being deleted isn't deleted again.
func TestReapCachePVCs_SkipsTerminating(t *testing.T) {
	ns := "test-ns"
	pvc := cachePVC("cache-5", ns, "5")
	pvc.DeletionTimestamp = ptr.To(metav1.Now())
	pvc.Finalizers = []string{"kubernetes.io/pvc-protection"}
	client := fake.NewSimpleClientset(pvc)

	assert.Equal(t, 0, reapCachePVCs(context.Background(), client, ns, newTaskSet()))
	for _, a := range client.Actions() {
		assert.NotEqual(t, "delete", a.GetVerb())
	}
}

func TestReleaseJobPods(t *testing.T) {
	ns := "test-ns"
	pod := func(name, job string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"job-name": job}}}
	}
	client := fake.NewSimpleClientset(pod("a-1", "drawbar-run-1"), pod("b-1", "drawbar-run-2"))

	releaseJobPods(context.Background(), client, ns, "drawbar-run-1")

	_, err := client.CoreV1().Pods(ns).Get(context.Background(), "a-1", metav1.GetOptions{})
	assert.Error(t, err, "the finished job's pod is deleted")
	_, err = client.CoreV1().Pods(ns).Get(context.Background(), "b-1", metav1.GetOptions{})
	assert.NoError(t, err, "another job's pod stays")
}

// cacheTask is a push to main whose one step declares a snapshot cache.
func cacheTask(id int64) *runnerv1.Task {
	return &runnerv1.Task{
		Id: id,
		WorkflowPayload: []byte(`name: Test
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: echo build
        env:
          INPUT_KEY: zarn-target
          INPUT_PATH: target
`),
		Context: &structpb.Struct{Fields: map[string]*structpb.Value{
			"server_url":     structpb.NewStringValue("https://server.example.com"),
			"token":          structpb.NewStringValue("test-token"),
			"repository":     structpb.NewStringValue("chaos-inc/zarn"),
			"ref":            structpb.NewStringValue("refs/heads/main"),
			"event_name":     structpb.NewStringValue("push"),
			"default_branch": structpb.NewStringValue("main"),
		}},
		Secrets: map[string]string{},
	}
}

// runCacheTask runs task through a handler with a snapshot manager on fake
// clients. The job's pod completes with exit code 0 as soon as the Job
// exists, and every snapshot is ready as soon as it's created.
func runCacheTask(t *testing.T, k8sClient *fake.Clientset, snapClient *snapshotfake.Clientset, running *taskSet, task *runnerv1.Task) *fakeForgejoServer {
	t.Helper()
	ns := "test-ns"
	fjs := &fakeForgejoServer{}
	srv := httptest.NewServer(fjs.serveMux("/api/actions"))
	t.Cleanup(srv.Close)
	forgejoClient := forgeserver.NewClient(srv.URL, false, "uuid", "token", time.Second, 5*time.Second)

	snapClient.PrependReactor("create", "volumesnapshots", func(a k8stesting.Action) (bool, runtime.Object, error) {
		s := a.(k8stesting.CreateAction).GetObject().(*snapshotv1.VolumeSnapshot)
		s.Status = &snapshotv1.VolumeSnapshotStatus{ReadyToUse: ptr.To(true)}
		return false, nil, nil
	})

	spawnCtx := t.Context()
	go func() {
		for {
			jobName := fmt.Sprintf("drawbar-run-%d", task.GetId())
			if _, err := k8sClient.BatchV1().Jobs(ns).Get(spawnCtx, jobName, metav1.GetOptions{}); err == nil {
				k8sClient.CoreV1().Pods(ns).Create(spawnCtx, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: jobName + "-pod", Namespace: ns,
						Labels: map[string]string{"job-name": jobName}},
					Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "runner",
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
					}}},
				}, metav1.CreateOptions{})
				return
			}
			select {
			case <-spawnCtx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()

	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    k8sClient,
		ServerClient: forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    ns,
		Timeout:      5 * time.Minute,
		WatchConfig: k8s.WatchConfig{
			PollInterval: 20 * time.Millisecond,
			Streamer:     &mockStreamer{content: "build\n"},
		},
		SnapshotManager: &snapshot.Manager{
			K8sClient: k8sClient, SnapshotClient: snapClient, Namespace: ns,
			SnapshotClass: "zfs", StorageClass: "zfs-nvme", PVCSize: "10Gi", RetentionDays: 7,
		},
		RunningTasks: running,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)
	return fjs
}

func logContains(fjs *fakeForgejoServer, substr string) bool {
	fjs.mu.Lock()
	defer fjs.mu.Unlock()
	for _, l := range fjs.logLines {
		if strings.Contains(l, substr) {
			return true
		}
	}
	return false
}

// A successful job's cache is snapshotted, then its pod and PVC go at once,
// so the PVC doesn't hold a quota slot until the Job's TTL (#40). The job
// log says the cache started empty, and a leaked PVC is reaped first.
func TestMakeTaskHandler_SnapshotCacheReleasedAtJobEnd(t *testing.T) {
	ns := "test-ns"
	k8sClient := fake.NewSimpleClientset(cachePVC("cache-172", ns, "172"))
	snapClient := snapshotfake.NewSimpleClientset()
	running := newTaskSet()

	fjs := runCacheTask(t, k8sClient, snapClient, running, cacheTask(300))

	fjs.mu.Lock()
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, fjs.lastResult)
	fjs.mu.Unlock()
	assert.True(t, logContains(fjs, "no workspace snapshot matches key zarn-target"), "the job log says the cache started empty")

	_, err := snapClient.SnapshotV1().VolumeSnapshots(ns).Get(context.Background(), "snap-300", metav1.GetOptions{})
	require.NoError(t, err, "the workspace is snapshotted")
	assert.False(t, pvcExists(t, k8sClient, ns, "cache-300"), "the job's cache PVC is deleted")
	assert.False(t, pvcExists(t, k8sClient, ns, "cache-172"), "a leaked cache PVC is reaped before the new one is created")
	pods, err := k8sClient.CoreV1().Pods(ns).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, pods.Items, "the finished pod is deleted so it stops mounting the PVC")
	jobs, err := k8sClient.BatchV1().Jobs(ns).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, jobs.Items, 1, "the Job stays for its TTL")
	assert.False(t, running.has(300), "the task leaves the running set")

	// The next push restores what this one wrote, and says so.
	fjs = runCacheTask(t, k8sClient, snapClient, running, cacheTask(301))
	fjs.mu.Lock()
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, fjs.lastResult)
	fjs.mu.Unlock()
	assert.True(t, logContains(fjs, "workspace cache restored from snapshot snap-300 (key zarn-target)"),
		fmt.Sprintf("log: %v", fjs.logLines))
}

// A job whose cache volume can't be created fails at once with the reason
// in its log, rather than run cold with only a WARN in the controller log
// (#40).
func TestMakeTaskHandler_CacheVolumeQuotaFailsJob(t *testing.T) {
	ns := "test-ns"
	k8sClient := fake.NewSimpleClientset()
	k8sClient.PrependReactor("create", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), "cache-302",
			fmt.Errorf("exceeded quota: drawbar-storage, requested: zfs-nvme.storageclass.storage.k8s.io/persistentvolumeclaims=1"))
	})
	running := newTaskSet()

	fjs := runCacheTask(t, k8sClient, snapshotfake.NewSimpleClientset(), running, cacheTask(302))

	fjs.mu.Lock()
	assert.Equal(t, runnerv1.Result_RESULT_FAILURE, fjs.lastResult)
	fjs.mu.Unlock()
	assert.True(t, logContains(fjs, "failed to create the workspace cache volume"), fmt.Sprintf("log: %v", fjs.logLines))
	assert.True(t, logContains(fjs, "exceeded quota"))
	jobs, err := k8sClient.BatchV1().Jobs(ns).List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Items, "no Job runs without its cache")
	assert.False(t, running.has(302))
}
