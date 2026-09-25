package k8s

import (
	"context"
	"encoding/json"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
)

// The job manifest holds the task's secrets, GITHUB_TOKEN and
// ACTIONS_RUNTIME_TOKEN. It travels in a per-task Secret, never in the Job
// or pod spec, so reading jobs or pods does not reveal it (#7). setup-shim
// mounts the Secret and copies the manifest into /shim for the runner.
const (
	// ManifestKey is the manifest's key in the Secret and its file name in
	// the Secret volume.
	ManifestKey       = "manifest.json"
	manifestVolume    = "drawbar-manifest"
	manifestMountPath = "/drawbar-manifest"
)

// ManifestSecretName is the name of the Secret carrying a task's manifest.
func ManifestSecretName(taskID int64) string {
	return fmt.Sprintf("drawbar-manifest-%d", taskID)
}

// BuildManifestSecret returns the Secret BuildJob's pod mounts the manifest
// from. It has no owner yet: CreateJob makes it a dependent of the created
// Job, so it is garbage-collected with the Job.
func BuildManifestSecret(cfg JobConfig) (*corev1.Secret, error) {
	manifestJSON, err := json.Marshal(buildManifest(cfg))
	if err != nil {
		return nil, fmt.Errorf("marshaling manifest: %w", err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ManifestSecretName(cfg.TaskID),
			Namespace: cfg.Namespace,
			Labels:    jobLabels(cfg),
		},
		Type:      corev1.SecretTypeOpaque,
		Immutable: ptr.To(true),
		Data:      map[string][]byte{ManifestKey: manifestJSON},
	}, nil
}

// CreateJob creates job, then its manifest Secret owned by it.
//
// The Job goes first because the owner reference needs its UID; its pod
// waits in ContainerCreating until the Secret volume can be mounted, which
// is the moment the Secret below lands. Owning the Secret by the Job means
// the controller never deletes a Secret: the garbage collector removes it
// when the Job goes (TTL, teardown or orphan cleanup), so the controller
// needs only `create` on secrets. If the Secret cannot be created the Job
// is deleted and the error returned.
func CreateJob(ctx context.Context, client kubernetes.Interface, job *batchv1.Job, secret *corev1.Secret) (*batchv1.Job, error) {
	created, err := client.BatchV1().Jobs(job.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating job: %w", err)
	}
	secret = secret.DeepCopy()
	secret.Namespace = created.Namespace
	secret.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "batch/v1",
		Kind:       "Job",
		Name:       created.Name,
		UID:        created.UID,
		Controller: ptr.To(true),
	}}
	if _, err := client.CoreV1().Secrets(secret.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		propagation := metav1.DeletePropagationBackground
		if delErr := client.BatchV1().Jobs(created.Namespace).Delete(ctx, created.Name, metav1.DeleteOptions{
			PropagationPolicy: &propagation,
		}); delErr != nil {
			return nil, fmt.Errorf("creating manifest secret: %w (and deleting job %s: %v)", err, created.Name, delErr)
		}
		return nil, fmt.Errorf("creating manifest secret: %w", err)
	}
	return created, nil
}
