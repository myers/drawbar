package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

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
	data := map[string][]byte{ManifestKey: manifestJSON}
	for i, svc := range cfg.Services {
		for _, e := range serviceSecretEnv(i, svc) {
			data[e.key] = []byte(e.value)
		}
		if svc.SubIDs != "" {
			data[serviceSubIDsKey(i)] = []byte(svc.SubIDs)
		}
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ManifestSecretName(cfg.TaskID),
			Namespace: cfg.Namespace,
			Labels:    jobLabels(cfg),
		},
		Type:      corev1.SecretTypeOpaque,
		Immutable: ptr.To(true),
		Data:      data,
	}, nil
}

// secretEnvVar is one service SecretEnv entry and its key in the manifest
// Secret.
type secretEnvVar struct {
	name, key, value string
}

// serviceSecretEnv lists the SecretEnv of cfg.Services[i], sorted by name,
// with the manifest Secret key each is stored under. Env names may hold
// characters a Secret key can't, so the key is positional:
// service-<i>-env-<j>.
func serviceSecretEnv(i int, svc ServiceSpec) []secretEnvVar {
	names := make([]string, 0, len(svc.SecretEnv))
	for name := range svc.SecretEnv {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]secretEnvVar, len(names))
	for j, name := range names {
		out[j] = secretEnvVar{name: name, key: fmt.Sprintf("service-%d-env-%d", i, j), value: svc.SecretEnv[name]}
	}
	return out
}

// serviceSubIDsKey is the manifest Secret key holding cfg.Services[i].SubIDs.
func serviceSubIDsKey(i int) string {
	return fmt.Sprintf("service-%d-subids", i)
}

// CreateJob creates job, then each of secrets (the pull Secrets and the
// manifest Secret, manifest last) owned by it.
//
// The Job goes first because the owner reference needs its UID; its pod
// waits in ContainerCreating until the manifest Secret volume can be
// mounted, which is the moment the last Secret below lands. The kubelet
// mounts volumes before it pulls images, so the pull Secrets, created
// before the manifest, are there by the first pull. Owning the Secrets by
// the Job means the controller never deletes a Secret: the garbage
// collector removes them when the Job goes (TTL, teardown or orphan
// cleanup), so the controller needs only `create` on secrets. If a Secret
// cannot be created the Job is deleted, taking any created ones with it,
// and the error returned.
func CreateJob(ctx context.Context, client kubernetes.Interface, job *batchv1.Job, secrets ...*corev1.Secret) (*batchv1.Job, error) {
	created, err := client.BatchV1().Jobs(job.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("creating job: %w", err)
	}
	for _, secret := range secrets {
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
				return nil, fmt.Errorf("creating secret %s: %w (and deleting job %s: %v)", secret.Name, err, created.Name, delErr)
			}
			return nil, fmt.Errorf("creating secret %s: %w", secret.Name, err)
		}
	}
	return created, nil
}
