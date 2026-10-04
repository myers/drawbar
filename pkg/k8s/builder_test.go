package k8s

import (
	"encoding/json"
	"testing"

	"github.com/myers/drawbar/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

func TestBuildJob_SingleContainer(t *testing.T) {
	cfg := JobConfig{
		TaskID:          42,
		RunID:           "7",
		JobName:         "build",
		Namespace:       "drawbar",
		Image:           "node:24-trixie",
		ControllerImage: "ghcr.io/myers/drawbar:latest",
		Steps: []types.StepSpec{
			{ID: "greet", Name: "Greet", Script: `echo "hello world"`},
			{ID: "build", Name: "Build", Shell: "bash", Script: "make build"},
		},
		BaseEnv: map[string]string{"CI": "true"},
	}

	job, err := BuildJob(cfg)
	require.NoError(t, err)

	assert.Equal(t, "drawbar-run-42", job.Name)
	assert.Equal(t, "drawbar", job.Namespace)
	assert.Equal(t, "drawbar", job.Labels["app.kubernetes.io/managed-by"])

	// Init containers: setup-shim then state-agent (native sidecar).
	initCs := job.Spec.Template.Spec.InitContainers
	require.Len(t, initCs, 2)
	assert.Equal(t, "setup-shim", initCs[0].Name)
	assert.Equal(t, "ghcr.io/myers/drawbar:latest", initCs[0].Image)
	assert.Equal(t, "state-agent", initCs[1].Name)
	assert.Equal(t, "ghcr.io/myers/drawbar:latest", initCs[1].Image)
	require.NotNil(t, initCs[1].RestartPolicy)
	assert.Equal(t, corev1.ContainerRestartPolicyAlways, *initCs[1].RestartPolicy,
		"state-agent must be a native sidecar (RestartPolicy=Always)")
	assert.Equal(t, []string{"/shim/entrypoint", "tail", "/shim/state.jsonl"}, initCs[1].Command)

	// Main container: runner.
	containers := job.Spec.Template.Spec.Containers
	require.Len(t, containers, 1)
	assert.Equal(t, "runner", containers[0].Name)
	assert.Equal(t, "node:24-trixie", containers[0].Image)
	assert.Equal(t, []string{"/shim/entrypoint", "run", "/shim/manifest.json"}, containers[0].Command)
	assert.Equal(t, "/workspace", containers[0].WorkingDir)

	// Volumes: workspace + shim + actions + the manifest Secret.
	require.Len(t, job.Spec.Template.Spec.Volumes, 4)
	assert.Equal(t, "workspace", job.Spec.Template.Spec.Volumes[0].Name)
	assert.Equal(t, "shim", job.Spec.Template.Spec.Volumes[1].Name)
	assert.Equal(t, "actions", job.Spec.Template.Spec.Volumes[2].Name)
	assert.Equal(t, "drawbar-manifest", job.Spec.Template.Spec.Volumes[3].Name)

	// Job config.
	assert.Equal(t, int32(0), *job.Spec.BackoffLimit)
}

func TestBuildJob_WithServices(t *testing.T) {
	cfg := JobConfig{
		TaskID:          1,
		Namespace:       "default",
		Image:           "node:24-trixie",
		ControllerImage: "runner:latest",
		Services: []ServiceSpec{
			{Name: "postgres", Image: "postgres:16", Ports: []int32{5432}},
		},
		Steps: []types.StepSpec{
			{ID: "test", Name: "Test", Script: "echo test"},
		},
	}

	job, err := BuildJob(cfg)
	require.NoError(t, err)

	initCs := job.Spec.Template.Spec.InitContainers
	// svc-postgres (sidecar) + wait-for-services + setup-shim + state-agent (sidecar)
	require.Len(t, initCs, 4)

	assert.Equal(t, "svc-postgres", initCs[0].Name)
	require.NotNil(t, initCs[0].RestartPolicy)
	assert.Equal(t, corev1.ContainerRestartPolicyAlways, *initCs[0].RestartPolicy)

	assert.Equal(t, "wait-for-services", initCs[1].Name)
	assert.Equal(t, "setup-shim", initCs[2].Name)
	assert.Equal(t, "state-agent", initCs[3].Name)
	require.NotNil(t, initCs[3].RestartPolicy)
	assert.Equal(t, corev1.ContainerRestartPolicyAlways, *initCs[3].RestartPolicy)
}

func TestBuildJob_ActionsEmptyDirAndManifestActions(t *testing.T) {
	cfg := JobConfig{
		TaskID:          1,
		Namespace:       "default",
		Image:           "node:24-trixie",
		ControllerImage: "runner:latest",
		Steps: []types.StepSpec{
			{ID: "checkout", Name: "actions/checkout", Args: []string{"node", "/actions/actions-checkout-v4/dist/index.js"}, ActionDir: "actions-checkout-v4"},
		},
		Actions: []types.ActionFetch{
			{Dir: "actions-checkout-v4", URL: "http://drawbar-cache:9300/_apis/actions/actions-checkout-v4/tar"},
		},
	}

	job, err := BuildJob(cfg)
	require.NoError(t, err)

	// Pod should have an `actions` emptyDir volume and NO actions-cache PVC.
	var actionsVol *corev1.Volume
	for i := range job.Spec.Template.Spec.Volumes {
		v := &job.Spec.Template.Spec.Volumes[i]
		if v.Name == "actions" {
			actionsVol = v
		}
		assert.NotEqual(t, "actions-cache", v.Name, "actions-cache PVC must not be present in the pod spec")
	}
	require.NotNil(t, actionsVol, "actions emptyDir volume must be present")
	require.NotNil(t, actionsVol.EmptyDir, "actions volume must be emptyDir, not PVC")

	// Setup-shim init container must mount /actions (write).
	var setupShim *corev1.Container
	for i := range job.Spec.Template.Spec.InitContainers {
		c := &job.Spec.Template.Spec.InitContainers[i]
		if c.Name == "setup-shim" {
			setupShim = c
		}
	}
	require.NotNil(t, setupShim, "setup-shim init container must exist")
	foundShimMount := false
	for _, m := range setupShim.VolumeMounts {
		if m.Name == "actions" && m.MountPath == "/actions" {
			foundShimMount = true
			assert.False(t, m.ReadOnly, "setup-shim must mount /actions read-write")
		}
	}
	assert.True(t, foundShimMount, "setup-shim must mount /actions")

	// Runner must mount /actions read-only.
	runner := job.Spec.Template.Spec.Containers[0]
	foundRunnerMount := false
	for _, m := range runner.VolumeMounts {
		if m.Name == "actions" && m.MountPath == "/actions" {
			foundRunnerMount = true
			assert.True(t, m.ReadOnly, "runner must mount /actions read-only")
		}
		assert.NotEqual(t, "actions-cache", m.Name, "runner must not have actions-cache mounts")
	}
	assert.True(t, foundRunnerMount, "runner must mount /actions")

	// The manifest (in its Secret) must contain the Actions field.
	secret, err := BuildManifestSecret(cfg)
	require.NoError(t, err)
	manifest := string(secret.Data[ManifestKey])
	assert.Contains(t, manifest, `"actions":[`)
	assert.Contains(t, manifest, "actions-checkout-v4")
	assert.Contains(t, manifest, "/_apis/actions/actions-checkout-v4/tar")

	// Setup-shim must invoke `entrypoint setup`.
	require.NotEmpty(t, setupShim.Args, "setup-shim must have args (the setup shell)")
	assert.Contains(t, setupShim.Args[0], "/shim/entrypoint setup /shim/manifest.json")
}

// The manifest carries secrets and tokens, so it must not be in the Job
// spec. setup-shim mounts it from the task's Secret and copies it into /shim
// (#7).
func TestBuildJob_ManifestFromSecret(t *testing.T) {
	cfg := JobConfig{
		TaskID:          1,
		Namespace:       "default",
		Image:           "node:24-trixie",
		ControllerImage: "runner:latest",
		Steps: []types.StepSpec{
			{ID: "hello", Name: "Hello", Script: "echo hi", Shell: "sh"},
		},
		BaseEnv:     map[string]string{"GITHUB_TOKEN": "tok-in-base-env"},
		EvalContext: &types.EvalContext{Secrets: map[string]string{"S": "secret-in-context"}},
	}

	job, err := BuildJob(cfg)
	require.NoError(t, err)

	jobJSON, err := json.Marshal(job)
	require.NoError(t, err)
	assert.NotContains(t, string(jobJSON), "tok-in-base-env")
	assert.NotContains(t, string(jobJSON), "secret-in-context")
	assert.NotContains(t, string(jobJSON), `"id":"hello"`)

	// The pod mounts the task's manifest Secret, read-only, in setup-shim only.
	var vol *corev1.Volume
	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Name == manifestVolume {
			vol = &job.Spec.Template.Spec.Volumes[i]
		}
	}
	require.NotNil(t, vol)
	require.NotNil(t, vol.Secret)
	assert.Equal(t, "drawbar-manifest-1", vol.Secret.SecretName)

	setupShim := findContainer(t, job, "setup-shim")
	assert.Contains(t, setupShim.VolumeMounts, corev1.VolumeMount{Name: manifestVolume, MountPath: manifestMountPath, ReadOnly: true})
	require.Len(t, setupShim.Args, 1)
	assert.Contains(t, setupShim.Args[0], "cp /drawbar-manifest/manifest.json /shim/manifest.json")
	for _, name := range []string{"state-agent", "runner"} {
		for _, m := range findContainer(t, job, name).VolumeMounts {
			assert.NotEqual(t, manifestVolume, m.Name, "%s must not mount the manifest Secret", name)
		}
	}

	secret, err := BuildManifestSecret(cfg)
	require.NoError(t, err)
	assert.Equal(t, "drawbar-manifest-1", secret.Name)
	assert.Equal(t, "default", secret.Namespace)
	assert.Equal(t, job.Labels, secret.Labels)
	assert.True(t, *secret.Immutable)
	var m types.Manifest
	require.NoError(t, json.Unmarshal(secret.Data[ManifestKey], &m))
	assert.Equal(t, "hello", m.Steps[0].ID)
	assert.Equal(t, "tok-in-base-env", m.BaseEnv["GITHUB_TOKEN"])
	assert.Equal(t, "secret-in-context", m.Context.Secrets["S"])
}

func TestBuildJob_Timeout(t *testing.T) {
	cfg := JobConfig{
		TaskID:          1,
		Namespace:       "default",
		Image:           "alpine",
		ControllerImage: "runner:latest",
		Steps:           []types.StepSpec{{ID: "x", Script: "true"}},
		Timeout:         3600,
	}

	job, err := BuildJob(cfg)
	require.NoError(t, err)
	require.NotNil(t, job.Spec.ActiveDeadlineSeconds)
	assert.Equal(t, int64(3600), *job.Spec.ActiveDeadlineSeconds)
}

func TestParseContainerPort(t *testing.T) {
	tests := []struct {
		input    string
		expected int32
		wantErr  bool
	}{
		{"5432", 5432, false},
		{"5432:5432", 5432, false},
		{"8080:80", 80, false},
		{"5432/tcp", 5432, false},
		{"abc", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			port, err := ParseContainerPort(tt.input)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expected, port)
			}
		})
	}
}

func TestGenerateWaitScript(t *testing.T) {
	assert.Equal(t, "", generateWaitScript(nil))
	script := generateWaitScript([]ServiceSpec{
		{Name: "pg", Ports: []int32{5432}},
	})
	assert.Contains(t, script, "5432")
}

func TestBuildJob_ServiceSecurityOverride(t *testing.T) {
	// A service with a custom SecurityContext (e.g., BuildKit needing
	// unconfined seccomp) should use that context, while the runner
	// container retains the default hardened context.
	buildkitSC := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(true),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
			Add:  []corev1.Capability{"SETUID", "SETGID"},
		},
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeUnconfined,
		},
	}

	cfg := JobConfig{
		TaskID:          99,
		Namespace:       "default",
		Image:           "node:24-trixie",
		ControllerImage: "runner:latest",
		Services: []ServiceSpec{
			{
				Name:            "buildkit",
				Image:           "moby/buildkit:rootless",
				Ports:           []int32{1234},
				SecurityContext: buildkitSC,
			},
		},
		Steps: []types.StepSpec{
			{ID: "build", Name: "Build", Script: "buildctl build"},
		},
	}

	job, err := BuildJob(cfg)
	require.NoError(t, err)

	initCs := job.Spec.Template.Spec.InitContainers
	// svc-buildkit + wait-for-services + setup-shim + state-agent
	require.Len(t, initCs, 4)

	// Sidecar should have the custom SecurityContext with unconfined seccomp.
	sidecar := initCs[0]
	assert.Equal(t, "svc-buildkit", sidecar.Name)
	require.NotNil(t, sidecar.SecurityContext)
	require.NotNil(t, sidecar.SecurityContext.SeccompProfile)
	assert.Equal(t, corev1.SeccompProfileTypeUnconfined, sidecar.SecurityContext.SeccompProfile.Type)

	// Runner container should NOT have unconfined seccomp (default hardened).
	runner := job.Spec.Template.Spec.Containers[0]
	assert.Equal(t, "runner", runner.Name)
	assert.Nil(t, runner.SecurityContext.SeccompProfile)
}

func TestBuildJob_SnapshotCacheMountsAtSiblingPath(t *testing.T) {
	cfg := JobConfig{
		TaskID:          77,
		JobName:         "build",
		Namespace:       "drawbar",
		Image:           "node:24",
		ControllerImage: "ghcr.io/myers/drawbar:latest",
		Steps: []types.StepSpec{
			{ID: "noop", Name: "noop", Script: ":"},
		},
		SnapshotPVCName: "cache-77",
		SnapshotPaths:   []string{"target", "node_modules"},
	}

	job, err := BuildJob(cfg)
	require.NoError(t, err)

	// Volumes include snapshot-cache.
	var volNames []string
	for _, v := range job.Spec.Template.Spec.Volumes {
		volNames = append(volNames, v.Name)
	}
	assert.Contains(t, volNames, "snapshot-cache")

	// Runner has exactly one snapshot-cache mount, at /cache, with no subPath.
	runner := job.Spec.Template.Spec.Containers[0]
	var cacheMounts []corev1.VolumeMount
	for _, m := range runner.VolumeMounts {
		if m.Name == "snapshot-cache" {
			cacheMounts = append(cacheMounts, m)
		}
	}
	require.Len(t, cacheMounts, 1, "expected exactly one /cache mount, not per-path mounts")
	assert.Equal(t, "/cache", cacheMounts[0].MountPath)
	assert.Empty(t, cacheMounts[0].SubPath, "must not subPath into /workspace — that EBUSYs against actions/checkout")

	// No mounts under /workspace/<path> from the snapshot PVC.
	for _, m := range runner.VolumeMounts {
		assert.NotContains(t, m.MountPath, "/workspace/target")
		assert.NotContains(t, m.MountPath, "/workspace/node_modules")
	}
}

func TestBuildJob_NoSnapshotMountWithoutPVC(t *testing.T) {
	// Even if SnapshotPaths is set, no PVC means no mount.
	cfg := JobConfig{
		TaskID:        78,
		JobName:       "build",
		Namespace:     "drawbar",
		Image:         "node:24",
		Steps:         []types.StepSpec{{ID: "x", Name: "x", Script: ":"}},
		SnapshotPaths: []string{"target"},
	}
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	for _, v := range job.Spec.Template.Spec.Volumes {
		assert.NotEqual(t, "snapshot-cache", v.Name)
	}
}

func TestBuildJob_ManifestCarriesCachePaths(t *testing.T) {
	cfg := JobConfig{
		TaskID:          79,
		JobName:         "build",
		Namespace:       "drawbar",
		Image:           "node:24",
		ControllerImage: "ghcr.io/myers/drawbar:latest",
		Steps: []types.StepSpec{
			{ID: "noop", Name: "noop", Script: ":"},
		},
		SnapshotPVCName: "cache-79",
		SnapshotPaths:   []string{"target"},
	}

	manifest := buildManifest(cfg)
	assert.Equal(t, []string{"target"}, manifest.CachePaths)
}

func TestBuildJob_NoCachePathsWithoutPVC(t *testing.T) {
	cfg := JobConfig{
		TaskID:        80,
		JobName:       "build",
		Namespace:     "drawbar",
		Image:         "node:24",
		Steps:         []types.StepSpec{{ID: "x", Name: "x", Script: ":"}},
		SnapshotPaths: []string{"target"},
	}
	manifest := buildManifest(cfg)
	assert.Empty(t, manifest.CachePaths)
}

func TestBuildJob_PodHasHostUsersFalse(t *testing.T) {
	job, err := BuildJob(JobConfig{
		TaskID:    1,
		JobName:   "j",
		Namespace: "gitea",
		Image:     "node:24-trixie",
	})
	require.NoError(t, err)
	require.NotNil(t, job.Spec.Template.Spec.HostUsers, "PodSpec.HostUsers must be set explicitly")
	assert.False(t, *job.Spec.Template.Spec.HostUsers, "drawbar job pods must run with userns (HostUsers: false)")
}

func TestBuildJob_RunnerContainerDoesNotPinUID(t *testing.T) {
	// We rely on the image's USER directive (typically root) and on userns
	// to make in-container root harmless on the host. Pinning RunAsUser or
	// RunAsNonRoot would break apt-get etc. inside common CI images.
	job, err := BuildJob(JobConfig{
		TaskID:    1,
		JobName:   "j",
		Namespace: "gitea",
		Image:     "node:24-trixie",
	})
	require.NoError(t, err)
	var runner *corev1.Container
	for i := range job.Spec.Template.Spec.Containers {
		if job.Spec.Template.Spec.Containers[i].Name == "runner" {
			runner = &job.Spec.Template.Spec.Containers[i]
		}
	}
	require.NotNil(t, runner)
	require.NotNil(t, runner.SecurityContext)
	assert.Nil(t, runner.SecurityContext.RunAsUser, "runner container must not pin RunAsUser")
	assert.Nil(t, runner.SecurityContext.RunAsGroup, "runner container must not pin RunAsGroup")
	assert.Nil(t, runner.SecurityContext.RunAsNonRoot, "runner container must not set RunAsNonRoot")
}

func TestBuildJob_PodHasHostUsersFalseWithSnapshotPVC(t *testing.T) {
	job, err := BuildJob(JobConfig{
		TaskID:          1,
		JobName:         "j",
		Namespace:       "gitea",
		Image:           "node:24-trixie",
		SnapshotPVCName: "cache-1",
		SnapshotPaths:   []string{"target"},
	})
	require.NoError(t, err)
	require.NotNil(t, job.Spec.Template.Spec.HostUsers)
	assert.False(t, *job.Spec.Template.Spec.HostUsers,
		"snapshot-cache jobs MUST run with userns so PVC writes land as mapped uids on the host")
}

func TestBuildJob_RunnerContainerHasUsernsCapabilities(t *testing.T) {
	// Inside a userns'd pod, dropping ALL caps and adding back nothing
	// breaks apt-get, dpkg, tar -xz with chown semantics, etc. We add a
	// minimal set that covers package-manager and tarball-extraction
	// needs while staying scoped to the namespace.
	job, err := BuildJob(JobConfig{
		TaskID:    1,
		JobName:   "j",
		Namespace: "gitea",
		Image:     "node:24-trixie",
	})
	require.NoError(t, err)
	var runner *corev1.Container
	for i := range job.Spec.Template.Spec.Containers {
		if job.Spec.Template.Spec.Containers[i].Name == "runner" {
			runner = &job.Spec.Template.Spec.Containers[i]
		}
	}
	require.NotNil(t, runner)
	require.NotNil(t, runner.SecurityContext)
	require.NotNil(t, runner.SecurityContext.Capabilities)
	assert.ElementsMatch(t, []corev1.Capability{"ALL"}, runner.SecurityContext.Capabilities.Drop)
	assert.ElementsMatch(t,
		[]corev1.Capability{"SETUID", "SETGID", "CHOWN", "FOWNER", "DAC_OVERRIDE"},
		runner.SecurityContext.Capabilities.Add)
}

// TestBuildJob_RunIDLabelSanitized covers the defensive sanitization at
// builder.go's run-id label assignment. A malformed run_id from the forge
// runner protocol must not produce an invalid k8s label value.
func TestBuildJob_RunIDLabelSanitized(t *testing.T) {
	baseCfg := func(runID string) JobConfig {
		return JobConfig{
			TaskID:          1,
			RunID:           runID,
			JobName:         "build",
			Namespace:       "drawbar",
			Image:           "node:24-trixie",
			ControllerImage: "ghcr.io/myers/drawbar:latest",
			Steps:           []types.StepSpec{{ID: "x", Name: "x", Script: "true"}},
		}
	}

	t.Run("clean numeric run_id passes through", func(t *testing.T) {
		job, err := BuildJob(baseCfg("12345"))
		require.NoError(t, err)
		assert.Equal(t, "12345", job.Labels["drawbar.dev/run-id"])
		assert.Equal(t, "12345", job.Spec.Template.Labels["drawbar.dev/run-id"])
	})

	t.Run("leading underscore is stripped", func(t *testing.T) {
		job, err := BuildJob(baseCfg("_bad"))
		require.NoError(t, err)
		assert.Equal(t, "bad", job.Labels["drawbar.dev/run-id"])
	})

	t.Run("invalid chars become dashes", func(t *testing.T) {
		job, err := BuildJob(baseCfg("run/42:abc"))
		require.NoError(t, err)
		assert.Equal(t, "run-42-abc", job.Labels["drawbar.dev/run-id"])
	})

	t.Run("all-invalid input drops the label entirely", func(t *testing.T) {
		job, err := BuildJob(baseCfg(":::"))
		require.NoError(t, err)
		_, ok := job.Labels["drawbar.dev/run-id"]
		assert.False(t, ok, "run-id label should be omitted when input has no valid chars")
	})

	t.Run("empty run_id stays absent", func(t *testing.T) {
		job, err := BuildJob(baseCfg(""))
		require.NoError(t, err)
		_, ok := job.Labels["drawbar.dev/run-id"]
		assert.False(t, ok)
	})
}

func TestBuildJob_RunnerResources(t *testing.T) {
	cfg := JobConfig{
		TaskID:          1,
		Image:           "node:24-trixie",
		ControllerImage: "drawbar:test",
		RunnerResources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10")},
		},
	}
	job, err := BuildJob(cfg)
	require.NoError(t, err)

	runner := job.Spec.Template.Spec.Containers[0]
	cpu := runner.Resources.Limits[corev1.ResourceCPU]
	assert.Equal(t, int64(10), cpu.Value(), "steps run in the runner container, so it carries the cap")

	for _, c := range job.Spec.Template.Spec.InitContainers {
		got := c.Resources.Limits[corev1.ResourceCPU]
		assert.NotEqual(t, int64(10), got.Value(), "init container %s must not inherit the job cap", c.Name)
	}
}

// Every container drawbar adds around the steps gets its own small cap, so
// none of them is an uncapped hole beside the runner.
func TestBuildJob_HelperContainersCapped(t *testing.T) {
	job, err := BuildJob(JobConfig{
		TaskID:          1,
		Image:           "node:24-trixie",
		ControllerImage: "drawbar:test",
		Services:        []ServiceSpec{{Name: "db", Image: "postgres:17", Ports: []int32{5432}}},
	})
	require.NoError(t, err)

	helpers := map[string]bool{}
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name == "svc-db" {
			continue
		}
		helpers[c.Name] = true
		for _, r := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
			limit, ok := c.Resources.Limits[r]
			assert.True(t, ok, "%s has no %s limit", c.Name, r)
			req := c.Resources.Requests[r]
			assert.True(t, req.Cmp(limit) <= 0, "%s: %s request above limit", c.Name, r)
		}
		mem := c.Resources.Limits[corev1.ResourceMemory]
		assert.LessOrEqual(t, mem.Value(), int64(512)<<20, "%s is a helper, its cap stays small", c.Name)
	}
	assert.Equal(t, map[string]bool{"wait-for-services": true, "setup-shim": true, "state-agent": true}, helpers)
}

func TestBuildJob_ServiceResources(t *testing.T) {
	svcRes := corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("4"),
		corev1.ResourceMemory: resource.MustParse("8Gi"),
	}}
	job, err := BuildJob(JobConfig{
		TaskID:           1,
		Image:            "node:24-trixie",
		ControllerImage:  "drawbar:test",
		Services:         []ServiceSpec{{Name: "db", Image: "postgres:17"}, {Name: "cache", Image: "redis:8"}},
		ServiceResources: svcRes,
	})
	require.NoError(t, err)

	n := 0
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name == "svc-db" || c.Name == "svc-cache" {
			n++
			assert.Equal(t, svcRes, c.Resources, "%s carries the service cap", c.Name)
		}
	}
	assert.Equal(t, 2, n)
}

func TestBuildJob_EmptyDirSizeLimits(t *testing.T) {
	sizeLimits := func(job *batchv1.Job) map[string]*resource.Quantity {
		m := map[string]*resource.Quantity{}
		for _, v := range job.Spec.Template.Spec.Volumes {
			if v.EmptyDir != nil {
				m[v.Name] = v.EmptyDir.SizeLimit
			}
		}
		return m
	}

	job, err := BuildJob(JobConfig{
		TaskID:          1,
		Image:           "node:24-trixie",
		ControllerImage: "drawbar:test",
		RunnerResources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceEphemeralStorage: resource.MustParse("50Gi"),
		}},
	})
	require.NoError(t, err)
	limits := sizeLimits(job)
	require.Len(t, limits, 3)
	for name, q := range limits {
		require.NotNil(t, q, "emptyDir %s has no sizeLimit", name)
	}
	assert.Equal(t, int64(50)<<30, limits["workspace"].Value(), "the workspace takes the runner's ephemeral-storage cap")

	// Without a runner ephemeral-storage cap the workspace stays unbounded;
	// shim and actions are drawbar's own and always capped.
	job, err = BuildJob(JobConfig{TaskID: 1, Image: "node:24-trixie", ControllerImage: "drawbar:test"})
	require.NoError(t, err)
	limits = sizeLimits(job)
	assert.Nil(t, limits["workspace"])
	assert.NotNil(t, limits["shim"])
	assert.NotNil(t, limits["actions"])
}

func TestBuildJob_NoRunnerResourcesByDefault(t *testing.T) {
	job, err := BuildJob(JobConfig{TaskID: 1, Image: "node:24-trixie", ControllerImage: "drawbar:test"})
	require.NoError(t, err)
	assert.Empty(t, job.Spec.Template.Spec.Containers[0].Resources.Limits)
}

// findContainer returns the named container or init container of the job.
func findContainer(t *testing.T, job *batchv1.Job, name string) *corev1.Container {
	t.Helper()
	spec := &job.Spec.Template.Spec
	for i := range spec.InitContainers {
		if spec.InitContainers[i].Name == name {
			return &spec.InitContainers[i]
		}
	}
	for i := range spec.Containers {
		if spec.Containers[i].Name == name {
			return &spec.Containers[i]
		}
	}
	t.Fatalf("container %q not found", name)
	return nil
}

func TestBuildJob_PodSeccompRuntimeDefault(t *testing.T) {
	// kubelet seccompDefault is off on gir, so an unset profile means
	// Unconfined. The pod must ask for RuntimeDefault itself (#6).
	job, err := BuildJob(JobConfig{TaskID: 1, JobName: "j", Namespace: "gitea", Image: "node:24-trixie"})
	require.NoError(t, err)
	psc := job.Spec.Template.Spec.SecurityContext
	require.NotNil(t, psc)
	require.NotNil(t, psc.SeccompProfile)
	assert.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, psc.SeccompProfile.Type)
	// Containers inherit it: none of drawbar's own set a profile.
	for _, name := range []string{"setup-shim", "state-agent", "runner"} {
		c := findContainer(t, job, name)
		if c.SecurityContext != nil {
			assert.Nil(t, c.SecurityContext.SeccompProfile, "%s must inherit the pod profile", name)
		}
	}
}

func TestBuildJob_PodSeccompOptOut(t *testing.T) {
	job, err := BuildJob(JobConfig{
		TaskID: 1, JobName: "j", Namespace: "gitea", Image: "node:24-trixie",
		SeccompProfile: corev1.SeccompProfileTypeUnconfined,
	})
	require.NoError(t, err)
	psc := job.Spec.Template.Spec.SecurityContext
	require.NotNil(t, psc)
	require.NotNil(t, psc.SeccompProfile)
	assert.Equal(t, corev1.SeccompProfileTypeUnconfined, psc.SeccompProfile.Type)
}

func TestBuildJob_BuildKitSidecarKeepsItsOverride(t *testing.T) {
	// A container-level profile wins over the pod-level one, so the
	// BuildKit sidecar's Unconfined survives the RuntimeDefault default.
	job, err := BuildJob(JobConfig{
		TaskID: 1, JobName: "j", Namespace: "gitea", Image: "node:24-trixie",
		Services: []ServiceSpec{{
			Name: "buildkit", Image: "moby/buildkit:rootless", Ports: []int32{1234},
			SecurityContext: &corev1.SecurityContext{
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
			},
		}},
	})
	require.NoError(t, err)
	svc := findContainer(t, job, "svc-buildkit")
	require.NotNil(t, svc.SecurityContext.SeccompProfile)
	assert.Equal(t, corev1.SeccompProfileTypeUnconfined, svc.SecurityContext.SeccompProfile.Type)
}

func TestBuildJob_NoServiceAccountTokenOrServiceLinks(t *testing.T) {
	job, err := BuildJob(JobConfig{TaskID: 1, JobName: "j", Namespace: "gitea", Image: "node:24-trixie"})
	require.NoError(t, err)
	spec := job.Spec.Template.Spec
	require.NotNil(t, spec.AutomountServiceAccountToken)
	assert.False(t, *spec.AutomountServiceAccountToken, "steps must not get a k8s API token")
	require.NotNil(t, spec.EnableServiceLinks)
	assert.False(t, *spec.EnableServiceLinks, "steps must not see *_SERVICE_HOST env for the namespace's Services")
}

func TestBuildJob_DrawbarHelpersRunNonRootReadOnly(t *testing.T) {
	// setup-shim and state-agent run drawbar's own image (USER 1000) and
	// write only to the shim/actions emptyDirs, so they need no root, no
	// capabilities and no writable root filesystem.
	job, err := BuildJob(JobConfig{TaskID: 1, JobName: "j", Namespace: "gitea", Image: "node:24-trixie"})
	require.NoError(t, err)
	for _, name := range []string{"setup-shim", "state-agent"} {
		c := findContainer(t, job, name)
		sc := c.SecurityContext
		require.NotNil(t, sc, name)
		assert.Equal(t, ptr.To(true), sc.RunAsNonRoot, name)
		assert.Equal(t, ptr.To[int64](1000), sc.RunAsUser, name)
		assert.Equal(t, ptr.To[int64](1000), sc.RunAsGroup, name)
		assert.Equal(t, ptr.To(true), sc.ReadOnlyRootFilesystem, name)
		assert.Equal(t, ptr.To(false), sc.AllowPrivilegeEscalation, name)
		require.NotNil(t, sc.Capabilities, name)
		assert.Equal(t, []corev1.Capability{"ALL"}, sc.Capabilities.Drop, name)
		assert.Empty(t, sc.Capabilities.Add, name)
	}
	// The containers that run the job's image keep the userns cap set.
	for _, name := range []string{"runner"} {
		sc := findContainer(t, job, name).SecurityContext
		assert.Nil(t, sc.RunAsNonRoot, name)
		assert.Nil(t, sc.ReadOnlyRootFilesystem, name)
	}
}

func TestBuildJob_StateStreamWritableByAnyRunnerUID(t *testing.T) {
	// setup-shim creates state.jsonl as uid 1000; a runner image with a
	// USER other than 0 or 1000 must still be able to append to it.
	job, err := BuildJob(JobConfig{TaskID: 1, JobName: "j", Namespace: "gitea", Image: "node:24-trixie"})
	require.NoError(t, err)
	setup := findContainer(t, job, "setup-shim")
	require.Len(t, setup.Args, 1)
	assert.Contains(t, setup.Args[0], "chmod 666 /shim/state.jsonl")
}

func TestBuildJob_PullPolicies(t *testing.T) {
	// #8: under IfNotPresent a workflow could run a private image another
	// pod left on the node. Workflow-named images are always pulled; images
	// the operator configured are not.
	base := JobConfig{
		TaskID: 1, JobName: "j", Namespace: "gitea", Image: "node:24-trixie",
		ControllerImage: "fj.example/drawbar:main",
		Services:        []ServiceSpec{{Name: "db", Image: "postgres:16", Ports: []int32{5432}}},
	}
	for _, tc := range []struct {
		name         string
		fromWorkflow bool
		runner       corev1.PullPolicy
	}{
		{"label image", false, corev1.PullIfNotPresent},
		{"container: image", true, corev1.PullAlways},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			cfg.ImageFromWorkflow = tc.fromWorkflow
			job, err := BuildJob(cfg)
			require.NoError(t, err)
			assert.Equal(t, tc.runner, findContainer(t, job, "runner").ImagePullPolicy)
			assert.Equal(t, tc.runner, findContainer(t, job, "wait-for-services").ImagePullPolicy,
				"wait-for-services runs the runner's image")
			assert.Equal(t, corev1.PullAlways, findContainer(t, job, "svc-db").ImagePullPolicy,
				"services are always workflow-chosen")
			for _, name := range []string{"setup-shim", "state-agent"} {
				assert.Equal(t, corev1.PullIfNotPresent, findContainer(t, job, name).ImagePullPolicy,
					"%s runs drawbar's own image", name)
			}
		})
	}
}

func TestBuildJob_ServiceAccount(t *testing.T) {
	job, err := BuildJob(JobConfig{TaskID: 1, JobName: "j", Namespace: "gitea", Image: "node:24-trixie"})
	require.NoError(t, err)
	assert.Empty(t, job.Spec.Template.Spec.ServiceAccountName, "unset = namespace default")
	assert.Empty(t, job.Spec.Template.Spec.ImagePullSecrets)

	job, err = BuildJob(JobConfig{TaskID: 1, JobName: "j", Namespace: "gitea", Image: "node:24-trixie",
		ServiceAccountName: "drawbar-job"})
	require.NoError(t, err)
	assert.Equal(t, "drawbar-job", job.Spec.Template.Spec.ServiceAccountName)
}

// A local action step reaches the entrypoint with its path and inputs (#20).
func TestBuildJob_ManifestCarriesLocalAction(t *testing.T) {
	manifest := buildManifest(JobConfig{
		Steps: []types.StepSpec{{ID: "s", Name: "s", LocalAction: ".github/actions/hello", With: map[string]string{"who": "x"}}},
	})
	require.Len(t, manifest.Steps, 1)
	assert.Equal(t, ".github/actions/hello", manifest.Steps[0].LocalAction)
	assert.Equal(t, map[string]string{"who": "x"}, manifest.Steps[0].With)
}

// Composite frames reach the manifest by ID, parents included, and each
// spec names its frame, part ID and part if: (#21).
func TestBuildManifest_CompositeFrames(t *testing.T) {
	outer := &types.CompositeFrame{StepID: "comp", Inputs: map[string]string{"who": "${{ steps.a.outputs.x }}"},
		Outputs: map[string]string{"y": "${{ steps.p.outputs.y }}"}}
	inner := &types.CompositeFrame{Parent: outer, StepID: "nested", If: "inputs.go"}
	manifest := buildManifest(JobConfig{Steps: []types.StepSpec{
		{ID: "a", Script: "true"},
		{ID: "comp", Script: "echo ${{ inputs.who }}", Frame: outer, FrameStepID: "p", PartIf: "true"},
		{ID: "comp-1", Script: "true", Frame: inner, FrameStepID: "__0"},
	}})
	require.Len(t, manifest.Steps, 3)
	assert.Empty(t, manifest.Steps[0].Frame)
	assert.Equal(t, "echo ${{ inputs.who }}", manifest.Steps[1].Command)
	assert.Equal(t, "p", manifest.Steps[1].FrameStepID)
	assert.Equal(t, "true", manifest.Steps[1].PartIf)
	o, i := manifest.Steps[1].Frame, manifest.Steps[2].Frame
	require.NotEmpty(t, o)
	require.NotEqual(t, o, i)
	assert.Equal(t, types.ManifestFrame{StepID: "comp", Inputs: outer.Inputs, Outputs: outer.Outputs}, manifest.Frames[o])
	assert.Equal(t, types.ManifestFrame{Parent: o, StepID: "nested", If: "inputs.go"}, manifest.Frames[i])
	assert.Nil(t, buildManifest(JobConfig{Steps: []types.StepSpec{{ID: "a"}}}).Frames)
}

// A step's working-directory reaches the entrypoint raw, the workspace
// staying its WorkDir (#23).
func TestBuildManifest_WorkingDirectory(t *testing.T) {
	manifest := buildManifest(JobConfig{Steps: []types.StepSpec{
		{ID: "a", Script: "pwd", Shell: "sh -e {0}", WorkingDirectory: "sub/${{ github.sha }}"},
	}})
	require.Len(t, manifest.Steps, 1)
	assert.Equal(t, "/workspace", manifest.Steps[0].WorkDir)
	assert.Equal(t, "sub/${{ github.sha }}", manifest.Steps[0].WorkingDirectory)
	assert.Equal(t, "sh -e {0}", manifest.Steps[0].Shell)
}

// Services are reached by name through hostAliases to the pod's loopback,
// since they share its network namespace (#29).
func TestBuildJob_ServiceHostAliases(t *testing.T) {
	cfg := JobConfig{
		TaskID:          1,
		Namespace:       "default",
		Image:           "node:24-trixie",
		ControllerImage: "runner:latest",
		Services: []ServiceSpec{
			{Name: "postgres", Hostname: "postgres", Image: "postgres:16", Ports: []int32{5432}},
			{Name: "db.internal", Image: "mysql"},
			{Name: "My_Cache", Hostname: "my-cache", Image: "redis"},
		},
		Steps: []types.StepSpec{{ID: "test", Name: "Test", Script: "echo test"}},
	}
	job, err := BuildJob(cfg)
	require.NoError(t, err)
	assert.Equal(t, []corev1.HostAlias{{IP: "127.0.0.1", Hostnames: []string{"postgres", "my-cache"}}},
		job.Spec.Template.Spec.HostAliases)

	cfg.Services = nil
	job, err = BuildJob(cfg)
	require.NoError(t, err)
	assert.Empty(t, job.Spec.Template.Spec.HostAliases)
}

// A name: with expressions reaches the entrypoint raw, marked for
// evaluation there (#35).
func TestBuildManifest_NameExpr(t *testing.T) {
	manifest := buildManifest(JobConfig{Steps: []types.StepSpec{
		{ID: "a", Name: "Build for ${{ matrix.os }}", NameExpr: true, Script: "make"},
		{ID: "b", Name: "Run echo ${{ matrix.os }}", Script: "echo ${{ matrix.os }}"},
	}})
	require.Len(t, manifest.Steps, 2)
	assert.Equal(t, "Build for ${{ matrix.os }}", manifest.Steps[0].Name)
	assert.True(t, manifest.Steps[0].NameExpr)
	assert.False(t, manifest.Steps[1].NameExpr)
}
