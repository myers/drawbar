package k8s

import (
	"encoding/base64"
	"encoding/json"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// ContainerUser is a container's --user, as the uid (and gid) a pod can
// run it as.
type ContainerUser struct {
	UID int64
	GID *int64 // nil = the image's
}

// WorkflowMount is a volume from a workflow's volumes: or -v option (#27).
// Every mount with the same Volume key shares one emptyDir: a named volume
// is keyed by its name so the job container and services can share it, an
// anonymous one by its container and position.
type WorkflowMount struct {
	Volume   string
	Path     string
	ReadOnly bool
}

// RegistryAuth is one credentials: block (#27), keyed by the registry of
// the image it is for, as a dockerconfigjson "auths" entry.
type RegistryAuth struct {
	Registry string
	Username string
	Password string
}

// DockerHubAuthKey is Docker Hub's key in a dockerconfigjson "auths" map.
const DockerHubAuthKey = "https://index.docker.io/v1/"

// PullSecretName is the name of the Secret carrying cfg.PullAuths[i].
func PullSecretName(taskID int64, i int) string {
	return fmt.Sprintf("drawbar-pull-%d-%d", taskID, i)
}

// BuildPullSecrets returns a kubernetes.io/dockerconfigjson Secret per
// cfg.PullAuths entry, which BuildJob's pod lists in its imagePullSecrets.
// Like the manifest Secret they have no owner yet: CreateJob makes them
// dependents of the created Job. The job ServiceAccount is never given
// pull secrets (#8): these belong to the one pod whose workflow supplied
// them.
func BuildPullSecrets(cfg JobConfig) ([]*corev1.Secret, error) {
	out := make([]*corev1.Secret, 0, len(cfg.PullAuths))
	for i, a := range cfg.PullAuths {
		type entry struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Auth     string `json:"auth"`
		}
		data, err := json.Marshal(map[string]map[string]entry{"auths": {a.Registry: {
			Username: a.Username,
			Password: a.Password,
			Auth:     base64.StdEncoding.EncodeToString([]byte(a.Username + ":" + a.Password)),
		}}})
		if err != nil {
			return nil, fmt.Errorf("marshaling pull secret for %s: %w", a.Registry, err)
		}
		out = append(out, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      PullSecretName(cfg.TaskID, i),
				Namespace: cfg.Namespace,
				Labels:    jobLabels(cfg),
			},
			Type:      corev1.SecretTypeDockerConfigJson,
			Immutable: ptr.To(true),
			Data:      map[string][]byte{corev1.DockerConfigJsonKey: data},
		})
	}
	return out, nil
}

// withUser returns a copy of sc running as user (sc itself when user is
// nil), so a shared hardened context is never modified.
func withUser(sc *corev1.SecurityContext, user *ContainerUser) *corev1.SecurityContext {
	if user == nil {
		return sc
	}
	out := sc.DeepCopy()
	out.RunAsUser = ptr.To(user.UID)
	if user.GID != nil {
		out.RunAsGroup = ptr.To(*user.GID)
	}
	return out
}

// workflowVolumes names the emptyDir behind each distinct WorkflowMount
// key, in the order the runner and then the services mount them.
type workflowVolumes struct {
	names map[string]string
	order []string
}

func (w *workflowVolumes) name(key string) string {
	if w.names == nil {
		w.names = map[string]string{}
	}
	if n, ok := w.names[key]; ok {
		return n
	}
	n := fmt.Sprintf("workflow-volume-%d", len(w.order))
	w.names[key] = n
	w.order = append(w.order, n)
	return n
}

func (w *workflowVolumes) mounts(ms []WorkflowMount) []corev1.VolumeMount {
	var out []corev1.VolumeMount
	for _, m := range ms {
		out = append(out, corev1.VolumeMount{Name: w.name(m.Volume), MountPath: m.Path, ReadOnly: m.ReadOnly})
	}
	return out
}
