package k8s

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

func podContainer(t *testing.T, spec corev1.PodSpec, name string) corev1.Container {
	t.Helper()
	for _, c := range append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...) {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no container %q", name)
	return corev1.Container{}
}

// The job container's and services' --user and --workdir options reach
// their containers (#27).
func TestBuildJob_ContainerUserAndWorkingDir(t *testing.T) {
	cfg := manifestTestConfig()
	cfg.RunnerUser = &ContainerUser{UID: 1000}
	cfg.RunnerWorkingDir = "/tmp"
	cfg.Services = []ServiceSpec{{
		Name: "db", Image: "busybox",
		User:       &ContainerUser{UID: 70, GID: ptr.To[int64](71)},
		WorkingDir: "/srv",
	}}
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	spec := job.Spec.Template.Spec

	runner := podContainer(t, spec, "runner")
	assert.Equal(t, "/tmp", runner.WorkingDir)
	assert.Equal(t, ptr.To[int64](1000), runner.SecurityContext.RunAsUser)
	assert.Nil(t, runner.SecurityContext.RunAsGroup)
	// The hardened context is otherwise kept.
	assert.Equal(t, ptr.To(false), runner.SecurityContext.AllowPrivilegeEscalation)
	assert.Equal(t, []corev1.Capability{"ALL"}, runner.SecurityContext.Capabilities.Drop)

	svc := podContainer(t, spec, "svc-db")
	assert.Equal(t, "/srv", svc.WorkingDir)
	assert.Equal(t, ptr.To[int64](70), svc.SecurityContext.RunAsUser)
	assert.Equal(t, ptr.To[int64](71), svc.SecurityContext.RunAsGroup)
	// The shared hardened context is copied, not modified.
	assert.Equal(t, []corev1.Capability{"ALL"}, svc.SecurityContext.Capabilities.Drop)
	assert.NotSame(t, runner.SecurityContext, svc.SecurityContext)
}

// Without the options, the runner keeps /workspace and the image's USER.
func TestBuildJob_ContainerDefaultsUnchanged(t *testing.T) {
	job, err := BuildJob(manifestTestConfig())
	require.NoError(t, err)
	runner := podContainer(t, job.Spec.Template.Spec, "runner")
	assert.Equal(t, "/workspace", runner.WorkingDir)
	assert.Nil(t, runner.SecurityContext.RunAsUser)
}

// A named volume is one emptyDir shared by every container that mounts
// it; an anonymous one is its own (#27).
func TestBuildJob_WorkflowVolumes(t *testing.T) {
	cfg := manifestTestConfig()
	cfg.RunnerResources = corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceEphemeralStorage: resource.MustParse("2Gi"),
	}}
	cfg.RunnerMounts = []WorkflowMount{
		{Volume: "named/data", Path: "/data"},
		{Volume: "anon/container/0", Path: "/scratch"},
	}
	cfg.Services = []ServiceSpec{{
		Name: "db", Image: "busybox",
		Mounts: []WorkflowMount{{Volume: "named/data", Path: "/var/data", ReadOnly: true}},
	}}
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	spec := job.Spec.Template.Spec

	vols := map[string]corev1.Volume{}
	for _, v := range spec.Volumes {
		vols[v.Name] = v
	}
	runner := podContainer(t, spec, "runner")
	svc := podContainer(t, spec, "svc-db")
	mountOf := func(c corev1.Container, path string) corev1.VolumeMount {
		for _, m := range c.VolumeMounts {
			if m.MountPath == path {
				return m
			}
		}
		t.Fatalf("%s has no mount at %s", c.Name, path)
		return corev1.VolumeMount{}
	}
	data := mountOf(runner, "/data")
	scratch := mountOf(runner, "/scratch")
	svcData := mountOf(svc, "/var/data")
	assert.Equal(t, data.Name, svcData.Name, "a named volume is shared")
	assert.NotEqual(t, data.Name, scratch.Name)
	assert.True(t, svcData.ReadOnly)
	assert.False(t, data.ReadOnly)
	for _, name := range []string{data.Name, scratch.Name} {
		v, ok := vols[name]
		require.True(t, ok, name)
		require.NotNil(t, v.EmptyDir, name)
		require.NotNil(t, v.EmptyDir.SizeLimit, name)
		assert.Equal(t, "2Gi", v.EmptyDir.SizeLimit.String())
	}
}

// A service's own resources (from --cpus/--memory) replace the configured
// ones for that service only.
func TestBuildJob_ServiceResourcesOverride(t *testing.T) {
	cfg := manifestTestConfig()
	cfg.ServiceResources = corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceMemory: resource.MustParse("1Gi"),
	}}
	own := corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceMemory: resource.MustParse("256Mi"),
	}}
	cfg.Services = []ServiceSpec{
		{Name: "a", Image: "busybox", Resources: &own},
		{Name: "b", Image: "busybox"},
	}
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	spec := job.Spec.Template.Spec
	a := podContainer(t, spec, "svc-a").Resources.Limits[corev1.ResourceMemory]
	b := podContainer(t, spec, "svc-b").Resources.Limits[corev1.ResourceMemory]
	assert.Equal(t, "256Mi", a.String())
	assert.Equal(t, "1Gi", b.String())
}

// credentials: become per-task dockerconfigjson Secrets the pod references
// by imagePullSecrets; the values are never in the Job (#27).
func TestBuildJob_PullSecrets(t *testing.T) {
	cfg := manifestTestConfig()
	cfg.PullAuths = []RegistryAuth{
		{Registry: "fj.example.net", Username: "bot", Password: "hunter2-pull"},
		{Registry: DockerHubAuthKey, Username: "hubuser", Password: "hunter2-hub"},
	}
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	assert.Equal(t, []corev1.LocalObjectReference{
		{Name: "drawbar-pull-7-0"}, {Name: "drawbar-pull-7-1"},
	}, job.Spec.Template.Spec.ImagePullSecrets)

	jobJSON, err := json.Marshal(job)
	require.NoError(t, err)
	for _, v := range []string{"hunter2-pull", "hunter2-hub"} {
		assert.NotContains(t, string(jobJSON), v)
		assert.NotContains(t, string(jobJSON), base64.StdEncoding.EncodeToString([]byte(v)))
	}

	secrets, err := BuildPullSecrets(cfg)
	require.NoError(t, err)
	require.Len(t, secrets, 2)
	s := secrets[0]
	assert.Equal(t, "drawbar-pull-7-0", s.Name)
	assert.Equal(t, "ns", s.Namespace)
	assert.Equal(t, corev1.SecretTypeDockerConfigJson, s.Type)
	assert.Equal(t, "7", s.Labels["drawbar.dev/task-id"])
	var cfgJSON struct {
		Auths map[string]struct {
			Username, Password, Auth string
		} `json:"auths"`
	}
	require.NoError(t, json.Unmarshal(s.Data[corev1.DockerConfigJsonKey], &cfgJSON))
	auth := cfgJSON.Auths["fj.example.net"]
	assert.Equal(t, "bot", auth.Username)
	assert.Equal(t, "hunter2-pull", auth.Password)
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("bot:hunter2-pull")), auth.Auth)
	require.NoError(t, json.Unmarshal(secrets[1].Data[corev1.DockerConfigJsonKey], &cfgJSON))
	assert.Contains(t, cfgJSON.Auths, DockerHubAuthKey)
}

func TestBuildJob_NoPullSecretsByDefault(t *testing.T) {
	cfg := manifestTestConfig()
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	assert.Empty(t, job.Spec.Template.Spec.ImagePullSecrets)
	secrets, err := BuildPullSecrets(cfg)
	require.NoError(t, err)
	assert.Empty(t, secrets)
}

// Every Secret CreateJob is given is owned by the Job, so the garbage
// collector removes pull secrets with it.
func TestCreateJob_PullSecretsOwnedByJob(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		a.(k8stesting.CreateAction).GetObject().(metav1.Object).SetUID(k8stypes.UID("job-uid"))
		return false, nil, nil
	})
	cfg := manifestTestConfig()
	cfg.PullAuths = []RegistryAuth{{Registry: "r.example", Username: "u", Password: "p"}}
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	manifest, err := BuildManifestSecret(cfg)
	require.NoError(t, err)
	pull, err := BuildPullSecrets(cfg)
	require.NoError(t, err)

	_, err = CreateJob(context.Background(), client, job, append(pull, manifest)...)
	require.NoError(t, err)
	for _, name := range []string{"drawbar-pull-7-0", "drawbar-manifest-7"} {
		got, err := client.CoreV1().Secrets("ns").Get(context.Background(), name, metav1.GetOptions{})
		require.NoError(t, err, name)
		require.Len(t, got.OwnerReferences, 1, name)
		assert.Equal(t, k8stypes.UID("job-uid"), got.OwnerReferences[0].UID, name)
	}
}
