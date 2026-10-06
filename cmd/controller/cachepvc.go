package main

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// cachePVCSelector matches the snapshot-cache PVCs the handler creates
// (cache-<task>): managed by drawbar and tagged with their task id.
const cachePVCSelector = "app.kubernetes.io/managed-by=drawbar,drawbar.dev/task-id"

// taskSet is the set of tasks this controller is running. A task is added
// before its cache PVC is created and removed after the handler has
// released it, so a cache PVC whose task is not in the set belongs to no
// one (#40). The controller is a single replica (Recreate), so no other
// process creates cache PVCs while this one runs.
type taskSet struct {
	mu  sync.Mutex
	ids map[int64]struct{}
}

func newTaskSet() *taskSet { return &taskSet{ids: map[int64]struct{}{}} }

func (s *taskSet) add(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ids[id] = struct{}{}
}

func (s *taskSet) remove(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.ids, id)
}

func (s *taskSet) has(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.ids[id]
	return ok
}

// reapCachePVCs deletes the snapshot-cache PVCs in namespace whose task
// this controller is not running: left by a handler that returned early,
// by a delete that failed, or by a previous controller process. Each one
// holds a slot of the namespace's PVC quota for good, and the next job's
// restore would then miss (#40). PVCs already being deleted are skipped.
// It returns how many it deleted.
func reapCachePVCs(ctx context.Context, client kubernetes.Interface, namespace string, running *taskSet) int {
	pvcs, err := client.CoreV1().PersistentVolumeClaims(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: cachePVCSelector,
	})
	if err != nil {
		slog.Warn("failed to list cache PVCs", "namespace", namespace, "error", err)
		return 0
	}
	reaped := 0
	for _, pvc := range pvcs.Items {
		if pvc.DeletionTimestamp != nil {
			continue
		}
		taskID := pvc.Labels["drawbar.dev/task-id"]
		if id, err := strconv.ParseInt(taskID, 10, 64); err == nil && running.has(id) {
			continue
		}
		slog.Info("reaping leaked cache PVC", "pvc", pvc.Name, "namespace", namespace, "task_id", taskID,
			"age", metav1.Now().Sub(pvc.CreationTimestamp.Time).Round(time.Second).String())
		if err := client.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, pvc.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			slog.Warn("failed to reap leaked cache PVC", "pvc", pvc.Name, "namespace", namespace, "error", err)
			continue
		}
		reaped++
	}
	return reaped
}

// releaseJobPods deletes a finished Job's pods. A pod keeps mounting its
// cache PVC until it is gone, which pvc-protection turns into a PVC stuck
// in Terminating, holding a quota slot, until the Job's TTL collects the
// pod minutes later (#40). The Job itself stays for its TTL; a finished
// Job doesn't start new pods.
func releaseJobPods(ctx context.Context, client kubernetes.Interface, namespace, jobName string) {
	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("job-name=%s", jobName),
	})
	if err != nil {
		slog.Warn("failed to list the job's pods", "job", jobName, "namespace", namespace, "error", err)
		return
	}
	for _, pod := range pods.Items {
		if err := client.CoreV1().Pods(namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			slog.Warn("failed to delete the job's pod", "pod", pod.Name, "namespace", namespace, "error", err)
		}
	}
}
