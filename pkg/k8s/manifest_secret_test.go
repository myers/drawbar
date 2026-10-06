package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/myers/drawbar/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func manifestTestConfig() JobConfig {
	return JobConfig{
		TaskID:          7,
		Namespace:       "ns",
		Image:           "alpine",
		ControllerImage: "runner:latest",
		Steps:           []types.StepSpec{{ID: "x", Script: "true"}},
	}
}

func TestCreateJob_SecretOwnedByJob(t *testing.T) {
	client := fake.NewSimpleClientset()
	// The fake clientset leaves UID empty; give the Job one as the API would.
	client.PrependReactor("create", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		a.(k8stesting.CreateAction).GetObject().(metav1.Object).SetUID(k8stypes.UID("job-uid"))
		return false, nil, nil
	})
	cfg := manifestTestConfig()
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	secret, err := BuildManifestSecret(cfg)
	require.NoError(t, err)

	created, err := CreateJob(context.Background(), client, job, secret)
	require.NoError(t, err)
	assert.Equal(t, "drawbar-run-7", created.Name)

	got, err := client.CoreV1().Secrets("ns").Get(context.Background(), "drawbar-manifest-7", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, got.OwnerReferences, 1)
	ref := got.OwnerReferences[0]
	assert.Equal(t, "batch/v1", ref.APIVersion)
	assert.Equal(t, "Job", ref.Kind)
	assert.Equal(t, "drawbar-run-7", ref.Name)
	assert.Equal(t, k8stypes.UID("job-uid"), ref.UID)
	// blockOwnerDeletion would need update on jobs/finalizers; leave it unset.
	assert.Nil(t, ref.BlockOwnerDeletion)
	assert.NotEmpty(t, got.Data[ManifestKey])
}

func TestCreateJob_SecretFailureDeletesJob(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "drawbar-manifest-7", errors.New("rbac"))
	})
	cfg := manifestTestConfig()
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	secret, err := BuildManifestSecret(cfg)
	require.NoError(t, err)

	_, err = CreateJob(context.Background(), client, job, secret)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "creating secret drawbar-manifest-7")

	jobs, err := client.BatchV1().Jobs("ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Items, "a Job whose manifest Secret failed must not be left waiting on it")
}

func TestCreateJob_JobFailureCreatesNoSecret(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("create", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("boom")
	})
	cfg := manifestTestConfig()
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	secret, err := BuildManifestSecret(cfg)
	require.NoError(t, err)

	_, err = CreateJob(context.Background(), client, job, secret)
	require.Error(t, err)
	secrets, err := client.CoreV1().Secrets("ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, secrets.Items)
}

// A service's SecretEnv reaches its container by secretKeyRef into the
// task's manifest Secret; the value itself is never in the Job (#26).
func TestBuildJob_ServiceSecretEnvFromManifestSecret(t *testing.T) {
	cfg := manifestTestConfig()
	cfg.Services = []ServiceSpec{
		{Name: "db", Image: "postgres:16", Env: map[string]string{"PLAIN": "p"},
			SecretEnv: map[string]string{"POSTGRES_PASSWORD": "hunter2-db", "B": "hunter2-b"}},
		{Name: "cache", Image: "redis:7", SecretEnv: map[string]string{"TOKEN": "hunter2-cache"}},
	}
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	secret, err := BuildManifestSecret(cfg)
	require.NoError(t, err)

	jobJSON, err := json.Marshal(job)
	require.NoError(t, err)
	for _, v := range []string{"hunter2-db", "hunter2-b", "hunter2-cache"} {
		assert.NotContains(t, string(jobJSON), v)
	}

	got := map[string]string{}
	for _, c := range job.Spec.Template.Spec.InitContainers {
		for _, e := range c.Env {
			if e.ValueFrom == nil {
				assert.Equal(t, "PLAIN", e.Name)
				assert.Equal(t, "p", e.Value)
				continue
			}
			ref := e.ValueFrom.SecretKeyRef
			require.NotNil(t, ref, "%s/%s", c.Name, e.Name)
			assert.Equal(t, "drawbar-manifest-7", ref.Name)
			assert.Empty(t, e.Value)
			got[c.Name+"/"+e.Name] = string(secret.Data[ref.Key])
		}
	}
	assert.Equal(t, map[string]string{
		"svc-db/POSTGRES_PASSWORD": "hunter2-db",
		"svc-db/B":                 "hunter2-b",
		"svc-cache/TOKEN":          "hunter2-cache",
	}, got)
}

// A service's SubIDs replace its /etc/subuid and /etc/subgid (#41). They
// come from the task's manifest Secret through a volume that projects only
// that key, so the service never sees the manifest or other services' env.
func TestBuildJob_ServiceSubIDsFromManifestSecret(t *testing.T) {
	cfg := manifestTestConfig()
	cfg.Services = []ServiceSpec{
		{Name: "db", Image: "postgres:16", SecretEnv: map[string]string{"POSTGRES_PASSWORD": "hunter2-db"}},
		{Name: "bk", Image: "moby/buildkit:rootless", SubIDs: "user:1:999\nuser:1001:64535\n"},
	}
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	secret, err := BuildManifestSecret(cfg)
	require.NoError(t, err)

	containers := map[string]corev1.Container{}
	for _, c := range job.Spec.Template.Spec.InitContainers {
		containers[c.Name] = c
	}
	for _, m := range containers["svc-db"].VolumeMounts {
		assert.NotContains(t, []string{"/etc/subuid", "/etc/subgid"}, m.MountPath, "a service without SubIDs keeps the image's")
	}

	volumes := map[string]corev1.Volume{}
	for _, v := range job.Spec.Template.Spec.Volumes {
		volumes[v.Name] = v
	}
	mounted := map[string]bool{}
	for _, m := range containers["svc-bk"].VolumeMounts {
		if m.MountPath != "/etc/subuid" && m.MountPath != "/etc/subgid" {
			continue
		}
		mounted[m.MountPath] = true
		assert.True(t, m.ReadOnly, m.MountPath)
		v, ok := volumes[m.Name]
		require.True(t, ok, "volume %s", m.Name)
		require.NotNil(t, v.Secret, m.Name)
		assert.Equal(t, "drawbar-manifest-7", v.Secret.SecretName)
		require.Len(t, v.Secret.Items, 1, "the volume must project only the SubIDs key")
		assert.Equal(t, v.Secret.Items[0].Path, m.SubPath)
		assert.Equal(t, "user:1:999\nuser:1001:64535\n", string(secret.Data[v.Secret.Items[0].Key]))
		require.NotNil(t, v.Secret.DefaultMode)
		assert.Equal(t, int32(0o444), *v.Secret.DefaultMode, "newuidmap runs as the image's user")
	}
	assert.Equal(t, map[string]bool{"/etc/subuid": true, "/etc/subgid": true}, mounted)
}
