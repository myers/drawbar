package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/myers/drawbar/pkg/reporter"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Defaults for giving up on a job pod that can't make progress (#28).
const (
	DefaultImagePullTimeout     = 2 * time.Minute
	DefaultCrashLoopRestarts    = 3
	DefaultUnschedulableTimeout = 10 * time.Minute
)

// A job pod that can't make progress is given up on, with the kubelet's or
// the scheduler's reason, instead of sitting until the Job's
// activeDeadlineSeconds while it holds its requests (#28). Every container
// counts: the runner, the service sidecars, wait-for-services, setup-shim
// and state-agent.

// Waiting reasons that never clear by themselves: fail at once.
var fatalWaitingReasons = map[string]bool{
	"InvalidImageName":           true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
	"RunContainerError":          true,
	"StartError":                 true,
}

// Waiting reasons of a failing pull, which may be transient (a registry
// blip): fail once the pull has failed for ImagePullTimeout.
var pullWaitingReasons = map[string]bool{
	"ErrImagePull":     true,
	"ImagePullBackOff": true,
}

// stuckPod says why a job pod can't make progress.
type stuckPod struct {
	container string // "" for the pod as a whole
	reason    string
	message   string
	crashLoop bool // container restarted CrashLoopRestarts times
	// terminated: the crash-looping container's current instance is the
	// one that failed (left Terminated), not the previous one.
	terminated bool
}

func (s *stuckPod) Error() string {
	var b strings.Builder
	if s.container != "" {
		fmt.Fprintf(&b, "container %s: ", s.container)
	}
	b.WriteString(s.reason)
	if s.message != "" {
		b.WriteString(": ")
		b.WriteString(truncate(strings.TrimSpace(s.message), 1024))
	}
	return b.String()
}

// progressWatch remembers, across polls of one pod, how long each problem
// has lasted and which waiting notices the job log already has.
type progressWatch struct {
	cfg                WatchConfig
	rep                *reporter.Reporter // nil: no job log notices
	pullFailingSince   map[string]time.Time
	unschedulableSince time.Time
	noticed            map[string]bool
}

func newProgressWatch(cfg WatchConfig, rep *reporter.Reporter) *progressWatch {
	return &progressWatch{
		cfg:              cfg,
		rep:              rep,
		pullFailingSince: map[string]time.Time{},
		noticed:          map[string]bool{},
	}
}

// notice writes msg to the job log once per key.
func (p *progressWatch) notice(key, msg string) {
	if p.noticed[key] {
		return
	}
	p.noticed[key] = true
	slog.Info("job pod waiting", "notice", msg)
	if p.rep != nil {
		p.rep.AddLog("drawbar: " + msg)
	}
}

// check returns why pod can't make progress as of now, or nil while it can
// (or while a problem that may clear is still within its threshold).
func (p *progressWatch) check(pod *corev1.Pod, now time.Time) *stuckPod {
	if s := p.checkScheduling(pod, now); s != nil {
		return s
	}
	statuses := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
	for _, cs := range statuses {
		if s := p.checkContainer(cs, now); s != nil {
			return s
		}
	}
	return nil
}

func (p *progressWatch) checkScheduling(pod *corev1.Pod, now time.Time) *stuckPod {
	var cond *corev1.PodCondition
	for i := range pod.Status.Conditions {
		c := &pod.Status.Conditions[i]
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
			cond = c
		}
	}
	if cond == nil {
		p.unschedulableSince = time.Time{}
		return nil
	}
	if p.unschedulableSince.IsZero() {
		p.unschedulableSince = now
	}
	if now.Sub(p.unschedulableSince) >= p.cfg.UnschedulableTimeout {
		return &stuckPod{
			reason:  fmt.Sprintf("pod unschedulable for %s", p.cfg.UnschedulableTimeout),
			message: cond.Message,
		}
	}
	p.notice("unschedulable", fmt.Sprintf("the job pod can't be scheduled yet (%s); waiting up to %s for resources to free",
		strings.TrimSpace(cond.Message), p.cfg.UnschedulableTimeout))
	return nil
}

func (p *progressWatch) checkContainer(cs corev1.ContainerStatus, now time.Time) *stuckPod {
	w := cs.State.Waiting
	if w == nil || !pullWaitingReasons[w.Reason] {
		delete(p.pullFailingSince, cs.Name)
	}
	if s := p.crashLoop(cs); s != nil {
		return s
	}
	if w == nil {
		return nil
	}
	switch {
	case fatalWaitingReasons[w.Reason]:
		return &stuckPod{container: cs.Name, reason: w.Reason, message: w.Message}
	case pullWaitingReasons[w.Reason]:
		since, ok := p.pullFailingSince[cs.Name]
		if !ok {
			since = now
			p.pullFailingSince[cs.Name] = now
		}
		if now.Sub(since) >= p.cfg.ImagePullTimeout {
			return &stuckPod{container: cs.Name, reason: w.Reason, message: w.Message}
		}
		p.notice("pull/"+cs.Name, fmt.Sprintf("pulling the image of container %s is failing (%s: %s); giving up after %s",
			cs.Name, w.Reason, strings.TrimSpace(w.Message), p.cfg.ImagePullTimeout))
	}
	return nil
}

// crashLoop reports a container that has restarted CrashLoopRestarts times
// and isn't running. Only native sidecars (services, state-agent) restart
// in a job pod. Between restarts the kubelet leaves such a sidecar
// Terminated rather than Waiting in CrashLoopBackOff, so both count.
func (p *progressWatch) crashLoop(cs corev1.ContainerStatus) *stuckPod {
	if cs.RestartCount < p.cfg.CrashLoopRestarts || cs.State.Running != nil {
		return nil
	}
	last := cs.State.Terminated
	if last == nil {
		if cs.State.Waiting == nil || cs.State.Waiting.Reason != "CrashLoopBackOff" {
			return nil
		}
		last = cs.LastTerminationState.Terminated
	}
	s := &stuckPod{container: cs.Name, crashLoop: true, terminated: cs.State.Terminated != nil,
		reason: fmt.Sprintf("crash-looping (restarted %d times", cs.RestartCount)}
	if last != nil {
		s.reason += fmt.Sprintf("; last exit code %d", last.ExitCode)
		if last.Reason != "" {
			s.reason += " " + last.Reason
		}
		s.message = last.Message
	}
	s.reason += ")"
	return s
}

// stuckError formats s for the job log, with a crash-looping container's
// last log lines.
func stuckError(ctx context.Context, client kubernetes.Interface, namespace, podName string, s *stuckPod) error {
	msg := s.Error()
	if s.crashLoop {
		msg += "\nlast log lines:\n" + lastLogTail(ctx, client, namespace, podName, s.container, s.terminated, 1024)
	}
	return fmt.Errorf("job pod can't make progress: %s", msg)
}

// jobCreateFailure returns the newest FailedCreate event of the Job (such
// as a ResourceQuota refusing its pod), or "" when there is none or events
// can't be read.
func jobCreateFailure(ctx context.Context, client kubernetes.Interface, namespace, jobName string) string {
	events, err := client.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.kind=Job,involvedObject.name=" + jobName,
	})
	if err != nil {
		slog.Debug("listing job events failed", "job", jobName, "err", err)
		return ""
	}
	var failed []corev1.Event
	for _, ev := range events.Items {
		if ev.InvolvedObject.Kind == "Job" && ev.InvolvedObject.Name == jobName && ev.Reason == "FailedCreate" {
			failed = append(failed, ev)
		}
	}
	if len(failed) == 0 {
		return ""
	}
	sort.Slice(failed, func(i, j int) bool { return eventTime(failed[i]).Before(eventTime(failed[j])) })
	return failed[len(failed)-1].Message
}

func eventTime(ev corev1.Event) time.Time {
	if !ev.LastTimestamp.IsZero() {
		return ev.LastTimestamp.Time
	}
	if !ev.EventTime.IsZero() {
		return ev.EventTime.Time
	}
	return ev.CreationTimestamp.Time
}
