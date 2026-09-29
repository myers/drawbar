package snapshot

import (
	"context"
	"testing"
	"time"

	drawbark8s "github.com/myers/drawbar/pkg/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	snapshotfake "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned/fake"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func newTestManager() (*Manager, *fake.Clientset, *snapshotfake.Clientset) {
	k8s := fake.NewSimpleClientset()
	snap := snapshotfake.NewSimpleClientset()
	m := &Manager{
		K8sClient:      k8s,
		SnapshotClient: snap,
		Namespace:      "test-ns",
		SnapshotClass:  "openebs-zfs",
		StorageClass:   "openebs-zfs",
		PVCSize:        "10Gi",
		RetentionDays:  7,
	}
	return m, k8s, snap
}

func TestHashCacheKey(t *testing.T) {
	h := HashCacheKey("rust-target-abc123")
	assert.Len(t, h, 32)                                   // 16 bytes = 32 hex chars
	assert.Equal(t, h, HashCacheKey("rust-target-abc123")) // deterministic
	assert.NotEqual(t, h, HashCacheKey("different-key"))
}

func TestFindSnapshot_Miss(t *testing.T) {
	m, _, _ := newTestManager()
	snap, err := m.FindSnapshot(context.Background(), "myorg/myrepo", []string{"refs/heads/main"}, "some-key", nil)
	require.NoError(t, err)
	assert.Nil(t, snap)
}

// takeSnapshot writes a snapshot through SnapshotPVC (so it carries exactly
// the labels a real job's snapshot would) and backdates it by age.
func takeSnapshot(t *testing.T, m *Manager, name, repo, ref, key string, age time.Duration) {
	t.Helper()
	ctx := context.Background()
	s, err := m.SnapshotPVC(ctx, "pvc-"+name, name, repo, ref, key)
	require.NoError(t, err)
	s.CreationTimestamp = metav1.Time{Time: time.Now().Add(-age)}
	_, err = m.SnapshotClient.SnapshotV1().VolumeSnapshots(m.Namespace).Update(ctx, s, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func TestFindSnapshot_Hit(t *testing.T) {
	m, _, _ := newTestManager()
	takeSnapshot(t, m, "snap-1", "myorg/myrepo", "refs/heads/main", "my-cache-key", time.Hour)

	snap, err := m.FindSnapshot(context.Background(), "myorg/myrepo", []string{"refs/heads/main"}, "my-cache-key", nil)
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.Equal(t, "snap-1", snap.Name)
}

// A PR's snapshot must never be restored by main, by exact key or by prefix
// (issue #3: a PR could otherwise poison main's build inputs).
func TestFindSnapshot_MainNeverReadsPRSnapshot(t *testing.T) {
	m, _, _ := newTestManager()
	takeSnapshot(t, m, "snap-pr", "org/a", "refs/pull/7/head", "cargo-abc", time.Minute)

	main := []string{"refs/heads/main"}
	snap, err := m.FindSnapshot(context.Background(), "org/a", main, "cargo-abc", nil)
	require.NoError(t, err)
	assert.Nil(t, snap, "exact key must not cross refs")

	snap, err = m.FindSnapshot(context.Background(), "org/a", main, "cargo-zzz", []string{"cargo-"})
	require.NoError(t, err)
	assert.Nil(t, snap, "restore-key prefix must not cross refs")
}

// A PR reads its own ref first, then its base branch.
func TestFindSnapshot_PRFallsBackToBase(t *testing.T) {
	m, _, _ := newTestManager()
	takeSnapshot(t, m, "snap-main", "org/a", "refs/heads/main", "cargo-abc", time.Hour)
	pr := []string{"refs/pull/7/head", "refs/heads/main"}

	snap, err := m.FindSnapshot(context.Background(), "org/a", pr, "cargo-abc", nil)
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.Equal(t, "snap-main", snap.Name)

	// Once the PR has its own snapshot, it wins over main's even by prefix,
	// although main's is an exact match: own ref is searched fully first.
	takeSnapshot(t, m, "snap-pr", "org/a", "refs/pull/7/head", "cargo-old", 2*time.Hour)
	snap, err = m.FindSnapshot(context.Background(), "org/a", pr, "cargo-abc", []string{"cargo-"})
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.Equal(t, "snap-pr", snap.Name)
}

func TestFindSnapshot_OtherRepoInvisible(t *testing.T) {
	m, _, _ := newTestManager()
	// "org-a/b" and "org/a-b" sanitize to the same label value.
	takeSnapshot(t, m, "snap-other", "org-a/b", "refs/heads/main", "k", time.Minute)

	snap, err := m.FindSnapshot(context.Background(), "org/a-b", []string{"refs/heads/main"}, "k", []string{"k"})
	require.NoError(t, err)
	assert.Nil(t, snap)
}

// Snapshots taken before ref scoping have no ref label; nobody may restore them.
func TestFindSnapshot_UnscopedLegacySnapshotIgnored(t *testing.T) {
	m, _, snapClient := newTestManager()
	ctx := context.Background()
	_, err := snapClient.SnapshotV1().VolumeSnapshots("test-ns").Create(ctx, &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "legacy",
			Namespace: "test-ns",
			Labels: map[string]string{
				labelManagedBy:  managerName,
				labelRepository: drawbark8s.SanitizeLabelValue("myorg/myrepo"),
				labelCacheKey:   HashCacheKey("my-cache-key"),
			},
			Annotations: map[string]string{annotationKeyRaw: "my-cache-key"},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	snap, err := m.FindSnapshot(ctx, "myorg/myrepo", []string{"refs/heads/main"}, "my-cache-key", []string{"my-"})
	require.NoError(t, err)
	assert.Nil(t, snap)
}

func TestFindSnapshot_NoRefsNoHit(t *testing.T) {
	m, _, _ := newTestManager()
	takeSnapshot(t, m, "snap-1", "org/a", "refs/heads/main", "k", time.Minute)
	snap, err := m.FindSnapshot(context.Background(), "org/a", nil, "k", []string{"k"})
	require.NoError(t, err)
	assert.Nil(t, snap)
}

func TestCreatePVCFromSnapshot(t *testing.T) {
	m, k8sClient, snapClient := newTestManager()
	ctx := context.Background()

	// Create source snapshot.
	snap, err := snapClient.SnapshotV1().VolumeSnapshots("test-ns").Create(ctx, &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "source-snap", Namespace: "test-ns"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	pvc, err := m.CreatePVCFromSnapshot(ctx, snap, "workspace-42")
	require.NoError(t, err)
	assert.Equal(t, "workspace-42", pvc.Name)
	assert.Equal(t, "VolumeSnapshot", pvc.Spec.DataSource.Kind)
	assert.Equal(t, "source-snap", pvc.Spec.DataSource.Name)

	// Verify it exists in k8s.
	got, err := k8sClient.CoreV1().PersistentVolumeClaims("test-ns").Get(ctx, "workspace-42", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, managerName, got.Labels[labelManagedBy])
}

func TestCreatePVCFromSnapshot_WithLabel(t *testing.T) {
	m, k8sClient, snapClient := newTestManager()
	ctx := context.Background()

	snap, err := snapClient.SnapshotV1().VolumeSnapshots("test-ns").Create(ctx, &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "source-snap-2", Namespace: "test-ns"},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = m.CreatePVCFromSnapshot(ctx, snap, "workspace-43",
		WithLabel("drawbar.dev/task-id", "43"))
	require.NoError(t, err)

	got, err := k8sClient.CoreV1().PersistentVolumeClaims("test-ns").Get(ctx, "workspace-43", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, managerName, got.Labels[labelManagedBy])
	assert.Equal(t, "43", got.Labels["drawbar.dev/task-id"])
}

func TestCreateEmptyPVC(t *testing.T) {
	m, k8sClient, _ := newTestManager()
	ctx := context.Background()

	pvc, err := m.CreateEmptyPVC(ctx, "workspace-empty")
	require.NoError(t, err)
	assert.Equal(t, "workspace-empty", pvc.Name)
	assert.Nil(t, pvc.Spec.DataSource) // no snapshot source

	got, err := k8sClient.CoreV1().PersistentVolumeClaims("test-ns").Get(ctx, "workspace-empty", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, managerName, got.Labels[labelManagedBy])
}

func TestCreateEmptyPVC_MultipleWithLabel(t *testing.T) {
	// Two distinct WithLabel calls must produce two distinct labels —
	// neither overwrites the other, and both coexist with the always-set
	// labelManagedBy default.
	m, k8sClient, _ := newTestManager()
	ctx := context.Background()

	_, err := m.CreateEmptyPVC(ctx, "workspace-multi",
		WithLabel("drawbar.dev/task-id", "1"),
		WithLabel("drawbar.dev/run-id", "rid-7"))
	require.NoError(t, err)

	got, err := k8sClient.CoreV1().PersistentVolumeClaims("test-ns").Get(ctx, "workspace-multi", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "1", got.Labels["drawbar.dev/task-id"])
	assert.Equal(t, "rid-7", got.Labels["drawbar.dev/run-id"])
	assert.Equal(t, managerName, got.Labels[labelManagedBy])
}

func TestCreateEmptyPVC_WithLabelCannotClobberManagedBy(t *testing.T) {
	m, k8sClient, _ := newTestManager()
	ctx := context.Background()

	// Attempt to override the managed-by label via WithLabel — defaults win.
	_, err := m.CreateEmptyPVC(ctx, "workspace-clobber",
		WithLabel(labelManagedBy, "evil"),
		WithLabel("drawbar.dev/task-id", "99"))
	require.NoError(t, err)

	got, err := k8sClient.CoreV1().PersistentVolumeClaims("test-ns").Get(ctx, "workspace-clobber", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, managerName, got.Labels[labelManagedBy])
	assert.Equal(t, "99", got.Labels["drawbar.dev/task-id"])
}

func TestSnapshotPVC(t *testing.T) {
	m, _, snapClient := newTestManager()
	ctx := context.Background()

	snap, err := m.SnapshotPVC(ctx, "workspace-42", "snap-42", "myorg/myrepo", "refs/heads/main", "my-cache-key")
	require.NoError(t, err)
	assert.Equal(t, "snap-42", snap.Name)
	assert.Equal(t, managerName, snap.Labels[labelManagedBy])
	assert.Equal(t, drawbark8s.SanitizeLabelValue("myorg/myrepo"), snap.Labels[labelRepository])
	assert.Equal(t, HashCacheKey("my-cache-key"), snap.Labels[labelCacheKey])
	assert.Equal(t, "my-cache-key", snap.Annotations[annotationKeyRaw])
	assert.Equal(t, HashCacheKey("refs/heads/main"), snap.Labels[labelRef])
	assert.Equal(t, "refs/heads/main", snap.Annotations[annotationRefRaw])
	assert.Equal(t, "myorg/myrepo", snap.Annotations[annotationRepoRaw])

	// Verify in fake client.
	got, err := snapClient.SnapshotV1().VolumeSnapshots("test-ns").Get(ctx, "snap-42", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "workspace-42", *got.Spec.Source.PersistentVolumeClaimName)
}

func TestDeletePVC(t *testing.T) {
	m, k8sClient, _ := newTestManager()
	ctx := context.Background()

	// Create then delete.
	_, err := m.CreateEmptyPVC(ctx, "to-delete")
	require.NoError(t, err)

	err = m.DeletePVC(ctx, "to-delete")
	require.NoError(t, err)

	// Should be gone.
	_, err = k8sClient.CoreV1().PersistentVolumeClaims("test-ns").Get(ctx, "to-delete", metav1.GetOptions{})
	assert.Error(t, err)
}

func TestGarbageCollect(t *testing.T) {
	m, _, snapClient := newTestManager()
	m.RetentionDays = 7
	ctx := context.Background()

	// Create an old snapshot (10 days ago) and a recent one.
	old := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "old-snap",
			Namespace:         "test-ns",
			Labels:            map[string]string{labelManagedBy: managerName},
			CreationTimestamp: metav1.Time{Time: time.Now().AddDate(0, 0, -10)},
		},
	}
	recent := &snapshotv1.VolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "recent-snap",
			Namespace:         "test-ns",
			Labels:            map[string]string{labelManagedBy: managerName},
			CreationTimestamp: metav1.Time{Time: time.Now().AddDate(0, 0, -1)},
		},
	}
	_, err := snapClient.SnapshotV1().VolumeSnapshots("test-ns").Create(ctx, old, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = snapClient.SnapshotV1().VolumeSnapshots("test-ns").Create(ctx, recent, metav1.CreateOptions{})
	require.NoError(t, err)

	deleted, err := m.GarbageCollect(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)

	// Recent should still exist.
	_, err = snapClient.SnapshotV1().VolumeSnapshots("test-ns").Get(ctx, "recent-snap", metav1.GetOptions{})
	assert.NoError(t, err)

	// Old should be gone.
	_, err = snapClient.SnapshotV1().VolumeSnapshots("test-ns").Get(ctx, "old-snap", metav1.GetOptions{})
	assert.Error(t, err)
}

// Each job namespace has its own snapshot cache, and GC in one namespace
// leaves the others alone (#18).
func TestInNamespace(t *testing.T) {
	ctx := context.Background()
	m, _, _ := newTestManager()
	old := m.InNamespace("old-jobs")
	assert.Equal(t, "old-jobs", old.Namespace)
	assert.Equal(t, "test-ns", m.Namespace, "InNamespace must not change the original")

	takeSnapshot(t, old, "snap-old", "myorg/myrepo", "refs/heads/main", "k", 30*24*time.Hour)
	takeSnapshot(t, m, "snap-new", "myorg/myrepo", "refs/heads/main", "k", 30*24*time.Hour)

	snap, err := m.FindSnapshot(ctx, "myorg/myrepo", []string{"refs/heads/main"}, "k", nil)
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.Equal(t, "snap-new", snap.Name, "a namespace only restores its own snapshots")

	deleted, err := old.GarbageCollect(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	list, err := m.SnapshotClient.SnapshotV1().VolumeSnapshots("test-ns").List(ctx, metav1.ListOptions{})
	require.NoError(t, err)
	assert.Len(t, list.Items, 1, "GC of old-jobs left test-ns alone")
}
