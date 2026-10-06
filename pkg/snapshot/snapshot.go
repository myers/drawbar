// Package snapshot manages ZFS-backed workspace caching via k8s VolumeSnapshot CRD.
// When enabled, workspace PVCs are created from snapshots (instant ZFS clone) instead
// of empty directories, making cache restore O(1) for large build artifacts.
package snapshot

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"strings"
	"time"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	snapshotclient "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned"
	"github.com/myers/drawbar/pkg/k8s"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
)

// Snapshots are scoped like the artifact cache (pkg/cache.Scope): a job
// writes only under its own (repository, ref), and restores from a caller-
// supplied, ordered list of refs — its own ref, then the PR base branch, then
// the default branch. A pull request can therefore read main's snapshots, but
// main never restores a snapshot a pull request wrote (issue #3).
//
// Labels narrow the list query; the raw repository and ref annotations are
// checked exactly, since label values are sanitized or hashed and two
// repositories can sanitize to the same label value.
const (
	labelManagedBy    = "app.kubernetes.io/managed-by"
	labelRepository   = "drawbar.dev/repository"
	labelRef          = "drawbar.dev/ref" // HashCacheKey(ref)
	labelCacheKey     = "drawbar.dev/cache-key"
	annotationKeyRaw  = AnnotationKeyRaw
	annotationRepoRaw = "drawbar.dev/repository-raw"
	annotationRefRaw  = "drawbar.dev/ref-raw"
	managerName       = "drawbar"
)

// AnnotationKeyRaw holds a snapshot's cache key as written, unhashed.
const AnnotationKeyRaw = "drawbar.dev/cache-key-raw"

// Manager handles workspace snapshot lifecycle.
type Manager struct {
	K8sClient      kubernetes.Interface
	SnapshotClient snapshotclient.Interface
	Namespace      string
	SnapshotClass  string // VolumeSnapshotClass name
	StorageClass   string // StorageClass for PVCs created from snapshots
	PVCSize        string // e.g., "10Gi"
	RetentionDays  int    // snapshots older than this are GC'd
}

// InNamespace returns a copy of m that works in namespace ns. Snapshots
// and the PVCs restored from them must share a namespace, so each job
// namespace has its own snapshot cache (#18).
func (m *Manager) InNamespace(ns string) *Manager {
	c := *m
	c.Namespace = ns
	return &c
}

// HashCacheKey returns a k8s-label-safe hash of a cache key string.
// Labels are limited to 63 chars; we use a truncated SHA256.
func HashCacheKey(key string) string {
	h := sha256.Sum256([]byte(key))
	return fmt.Sprintf("%x", h[:16]) // 32 hex chars
}

// FindSnapshot looks up the snapshot to restore for a job in repo whose
// readable refs are readRefs, in priority order. For each ref in turn it
// tries an exact cacheKey match, then each restoreKeys prefix in order; the
// first hit wins, newest snapshot first within a match. Snapshots of other
// refs, other repositories, or without ref scoping are never returned. An
// empty repo or readRefs is always a miss.
func (m *Manager) FindSnapshot(ctx context.Context, repo string, readRefs []string, cacheKey string, restoreKeys []string) (*snapshotv1.VolumeSnapshot, error) {
	if repo == "" {
		return nil, nil
	}
	for _, ref := range readRefs {
		if ref == "" {
			continue
		}
		items, err := m.listScope(ctx, repo, ref)
		if err != nil {
			return nil, err
		}
		if snap := newestMatching(items, func(raw string) bool { return raw == cacheKey }); snap != nil {
			slog.Info("snapshot cache hit (exact)", "snapshot", snap.Name, "key", cacheKey, "ref", ref)
			return snap, nil
		}
		for _, prefix := range restoreKeys {
			prefix = strings.TrimSpace(prefix)
			if prefix == "" {
				continue
			}
			if snap := newestMatching(items, func(raw string) bool { return strings.HasPrefix(raw, prefix) }); snap != nil {
				slog.Info("snapshot cache hit (restore-key)", "snapshot", snap.Name,
					"matched_prefix", prefix, "ref", ref,
					"original_key", snap.Annotations[annotationKeyRaw])
				return snap, nil
			}
		}
	}
	return nil, nil // cache miss
}

// listScope returns the snapshots written under exactly (repo, ref).
func (m *Manager) listScope(ctx context.Context, repo, ref string) ([]snapshotv1.VolumeSnapshot, error) {
	selector := fmt.Sprintf("%s=%s,%s=%s,%s=%s",
		labelManagedBy, managerName,
		labelRepository, k8s.SanitizeLabelValue(repo),
		labelRef, HashCacheKey(ref),
	)
	list, err := m.SnapshotClient.SnapshotV1().VolumeSnapshots(m.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector,
	})
	if err != nil {
		return nil, fmt.Errorf("listing snapshots: %w", err)
	}
	var out []snapshotv1.VolumeSnapshot
	for _, s := range list.Items {
		if s.Annotations[annotationRepoRaw] == repo && s.Annotations[annotationRefRaw] == ref {
			out = append(out, s)
		}
	}
	return out, nil
}

// newestMatching returns the newest snapshot whose raw cache key satisfies match.
func newestMatching(items []snapshotv1.VolumeSnapshot, match func(rawKey string) bool) *snapshotv1.VolumeSnapshot {
	var best *snapshotv1.VolumeSnapshot
	for i := range items {
		if !match(items[i].Annotations[annotationKeyRaw]) {
			continue
		}
		if best == nil || items[i].CreationTimestamp.After(best.CreationTimestamp.Time) {
			best = &items[i]
		}
	}
	return best
}

// PVCOption configures optional fields on PVCs created by the Manager.
type PVCOption func(*pvcOptions)

type pvcOptions struct {
	labels map[string]string
}

// WithLabel attaches an arbitrary label to a PVC at creation. The standard
// labelManagedBy label is always applied and cannot be overridden via
// WithLabel — callers can tag PVCs (e.g. by task-id for orphan cleanup)
// without risk of clobbering the manager's identity label.
//
// Value is not sanitized here: callers must pass a value that already
// matches the k8s label-value regex. Use k8s.SanitizeLabelValue if the
// source string may contain characters outside [-A-Za-z0-9_.] or have
// leading/trailing non-alphanumerics.
func WithLabel(key, value string) PVCOption {
	return func(o *pvcOptions) {
		if o.labels == nil {
			o.labels = map[string]string{}
		}
		o.labels[key] = value
	}
}

func applyPVCOptions(opts []PVCOption) pvcOptions {
	var o pvcOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// CreatePVCFromSnapshot creates a PVC backed by a VolumeSnapshot (ZFS clone).
func (m *Manager) CreatePVCFromSnapshot(ctx context.Context, snapshot *snapshotv1.VolumeSnapshot, pvcName string, opts ...PVCOption) (*corev1.PersistentVolumeClaim, error) {
	size := resource.MustParse(m.PVCSize)
	o := applyPVCOptions(opts)
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pvcName,
			Namespace: m.Namespace,
			Labels:    mergeLabels(o.labels, map[string]string{labelManagedBy: managerName}),
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
			DataSource: &corev1.TypedLocalObjectReference{
				APIGroup: ptr.To("snapshot.storage.k8s.io"),
				Kind:     "VolumeSnapshot",
				Name:     snapshot.Name,
			},
			StorageClassName: &m.StorageClass,
		},
	}

	created, err := m.K8sClient.CoreV1().PersistentVolumeClaims(m.Namespace).Create(ctx, pvc, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating PVC from snapshot %s: %w", snapshot.Name, err)
	}
	slog.Info("created workspace PVC from snapshot", "pvc", pvcName, "snapshot", snapshot.Name)
	return created, nil
}

// CreateEmptyPVC creates a fresh PVC for a cache miss.
func (m *Manager) CreateEmptyPVC(ctx context.Context, pvcName string, opts ...PVCOption) (*corev1.PersistentVolumeClaim, error) {
	size := resource.MustParse(m.PVCSize)
	o := applyPVCOptions(opts)
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      pvcName,
			Namespace: m.Namespace,
			Labels:    mergeLabels(o.labels, map[string]string{labelManagedBy: managerName}),
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
			StorageClassName: &m.StorageClass,
		},
	}

	created, err := m.K8sClient.CoreV1().PersistentVolumeClaims(m.Namespace).Create(ctx, pvc, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating empty PVC: %w", err)
	}
	slog.Info("created empty workspace PVC (cache miss)", "pvc", pvcName)
	return created, nil
}

// SnapshotPVC creates a VolumeSnapshot of a workspace PVC and labels it for
// lookup under (repo, ref) — the job's own ref, never a branch it merely reads.
func (m *Manager) SnapshotPVC(ctx context.Context, pvcName, snapshotName, repo, ref, cacheKey string) (*snapshotv1.VolumeSnapshot, error) {
	if repo == "" || ref == "" {
		return nil, fmt.Errorf("snapshotting %s: repository and ref are required", pvcName)
	}
	snap := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      snapshotName,
			Namespace: m.Namespace,
			Labels: map[string]string{
				labelManagedBy:  managerName,
				labelRepository: k8s.SanitizeLabelValue(repo),
				labelRef:        HashCacheKey(ref),
				labelCacheKey:   HashCacheKey(cacheKey),
			},
			Annotations: map[string]string{
				annotationKeyRaw:  cacheKey,
				annotationRepoRaw: repo,
				annotationRefRaw:  ref,
			},
		},
		Spec: snapshotv1.VolumeSnapshotSpec{
			VolumeSnapshotClassName: &m.SnapshotClass,
			Source: snapshotv1.VolumeSnapshotSource{
				PersistentVolumeClaimName: &pvcName,
			},
		},
	}

	created, err := m.SnapshotClient.SnapshotV1().VolumeSnapshots(m.Namespace).Create(ctx, snap, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating snapshot of %s: %w", pvcName, err)
	}
	slog.Info("created workspace snapshot", "snapshot", snapshotName, "pvc", pvcName, "repo", repo, "ref", ref)
	return created, nil
}

// WaitForSnapshot polls until the snapshot's readyToUse is true or the context is cancelled.
func (m *Manager) WaitForSnapshot(ctx context.Context, name string) error {
	for {
		snap, err := m.SnapshotClient.SnapshotV1().VolumeSnapshots(m.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("getting snapshot %s: %w", name, err)
		}
		if snap.Status != nil && snap.Status.ReadyToUse != nil && *snap.Status.ReadyToUse {
			return nil
		}
		if snap.Status != nil && snap.Status.Error != nil && snap.Status.Error.Message != nil {
			return fmt.Errorf("snapshot %s failed: %s", name, *snap.Status.Error.Message)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// DeletePVC deletes a workspace PVC.
func (m *Manager) DeletePVC(ctx context.Context, pvcName string) error {
	err := m.K8sClient.CoreV1().PersistentVolumeClaims(m.Namespace).Delete(ctx, pvcName, metav1.DeleteOptions{})
	if err != nil {
		return fmt.Errorf("deleting PVC %s: %w", pvcName, err)
	}
	return nil
}

// GarbageCollect deletes snapshots older than the retention period.
// Returns the number of snapshots deleted.
func (m *Manager) GarbageCollect(ctx context.Context) (int, error) {
	selector := fmt.Sprintf("%s=%s", labelManagedBy, managerName)
	list, err := m.SnapshotClient.SnapshotV1().VolumeSnapshots(m.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector,
	})
	if err != nil {
		return 0, fmt.Errorf("listing snapshots for GC: %w", err)
	}

	cutoff := time.Now().AddDate(0, 0, -m.RetentionDays)
	deleted := 0
	for _, snap := range list.Items {
		if snap.CreationTimestamp.Time.Before(cutoff) {
			err := m.SnapshotClient.SnapshotV1().VolumeSnapshots(m.Namespace).Delete(ctx, snap.Name, metav1.DeleteOptions{})
			if err != nil {
				slog.Warn("failed to delete expired snapshot", "snapshot", snap.Name, "error", err)
				continue
			}
			slog.Info("deleted expired snapshot", "snapshot", snap.Name, "age_days", time.Since(snap.CreationTimestamp.Time).Hours()/24)
			deleted++
		}
	}
	return deleted, nil
}

// mergeLabels returns a single map with all entries from extra plus the
// always-set defaults. defaults win on key collision so callers can't
// accidentally clobber labelManagedBy.
func mergeLabels(extra, defaults map[string]string) map[string]string {
	out := make(map[string]string, len(extra)+len(defaults))
	for k, v := range extra {
		out[k] = v
	}
	for k, v := range defaults {
		out[k] = v
	}
	return out
}
