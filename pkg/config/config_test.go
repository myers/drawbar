package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestDefault(t *testing.T) {
	cfg := Default()
	assert.Equal(t, 1, cfg.Runner.Capacity)
	assert.Equal(t, 2*time.Second, cfg.Runner.FetchInterval)
	assert.Equal(t, 3*time.Hour, cfg.Runner.Timeout)
	assert.Equal(t, "info", cfg.Log.Level)
	assert.NotEmpty(t, cfg.Runner.Labels)
}

func TestLoad_NoFile(t *testing.T) {
	cfg, err := Load("/nonexistent/config.yaml")
	require.NoError(t, err)
	assert.Equal(t, Default().Runner.Capacity, cfg.Runner.Capacity)
}

func TestLoad_ValidFile(t *testing.T) {
	t.Setenv("RUNNER_NAME", "")
	content := `
server:
  url: http://localhost:3000
  insecure: true
runner:
  name: test-runner
  labels:
    - "linux:docker://ubuntu:22.04"
  capacity: 4
log:
  level: debug
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, "http://localhost:3000", cfg.Server.URL)
	assert.True(t, cfg.Server.Insecure)
	assert.Equal(t, "test-runner", cfg.Runner.Name)
	assert.Equal(t, 4, cfg.Runner.Capacity)
	assert.Equal(t, "debug", cfg.Log.Level)
	assert.Equal(t, []string{"linux:docker://ubuntu:22.04"}, cfg.Runner.Labels)
}

func TestLoad_EnvOverrides(t *testing.T) {
	t.Setenv("SERVER_URL", "http://env-override:3000")
	t.Setenv("RUNNER_NAME", "env-runner")
	t.Setenv("LOG_LEVEL", "debug")

	cfg, err := Load("/nonexistent/config.yaml")
	require.NoError(t, err)
	assert.Equal(t, "http://env-override:3000", cfg.Server.URL)
	assert.Equal(t, "env-runner", cfg.Runner.Name)
	assert.Equal(t, "debug", cfg.Log.Level)
}

func TestLoad_AllEnvOverrides(t *testing.T) {
	t.Setenv("SERVER_URL", "http://server:3000")
	t.Setenv("SERVER_REGISTRATION_TOKEN", "reg-tok")
	t.Setenv("SERVER_INSECURE", "true")
	t.Setenv("RUNNER_NAME", "my-runner")
	t.Setenv("RUNNER_LABELS", "linux:docker://ubuntu:22.04,arm:docker://arm64v8/ubuntu:22.04")
	t.Setenv("RUNNER_CAPACITY", "8")
	t.Setenv("RUNNER_GIT_CLONE_URL", "http://internal:3000")
	t.Setenv("RUNNER_ACTIONS_URL", "http://actions:3000")
	t.Setenv("CONTROLLER_IMAGE", "myregistry/runner:v1")
	t.Setenv("LOG_LEVEL", "error")
	t.Setenv("CACHE_ENABLED", "1")
	t.Setenv("CACHE_DIR", "/data/cache")
	t.Setenv("CACHE_PORT", "9400")
	t.Setenv("CACHE_SERVICE_NAME", "cache-svc")
	t.Setenv("CACHE_MAX_JOB_BYTES", "1048576")

	cfg, err := Load("/nonexistent/config.yaml")
	require.NoError(t, err)

	assert.Equal(t, "http://server:3000", cfg.Server.URL)
	assert.Equal(t, "reg-tok", cfg.Server.RegistrationToken)
	assert.True(t, cfg.Server.Insecure)
	assert.Equal(t, "my-runner", cfg.Runner.Name)
	assert.Equal(t, []string{"linux:docker://ubuntu:22.04", "arm:docker://arm64v8/ubuntu:22.04"}, cfg.Runner.Labels)
	assert.Equal(t, 8, cfg.Runner.Capacity)
	assert.Equal(t, "http://internal:3000", cfg.Runner.GitCloneURL)
	assert.Equal(t, "http://actions:3000", cfg.Runner.ActionsURL)
	assert.Equal(t, "myregistry/runner:v1", cfg.Runner.ControllerImage)
	assert.Equal(t, "error", cfg.Log.Level)
	assert.True(t, cfg.Cache.Enabled)
	assert.Equal(t, "/data/cache", cfg.Cache.Dir)
	assert.Equal(t, uint16(9400), cfg.Cache.Port)
	assert.Equal(t, "cache-svc", cfg.Cache.ServiceName)
	assert.Equal(t, int64(1048576), cfg.Cache.MaxJobBytes)
}

func TestCacheMaxJobBytes_DefaultAndValidate(t *testing.T) {
	assert.Equal(t, int64(10<<30), Default().Cache.MaxJobBytes)

	cfg := Default()
	cfg.Server.URL = "http://localhost:3000"
	cfg.Cache.MaxJobBytes = -1
	assert.ErrorContains(t, cfg.Validate(), "max_job_bytes")
}

func TestLoad_EnvOverrides_InvalidCapacity(t *testing.T) {
	t.Setenv("RUNNER_CAPACITY", "not-a-number")
	cfg, err := Load("/nonexistent/config.yaml")
	require.NoError(t, err)
	// Should keep default, not crash.
	assert.Equal(t, 1, cfg.Runner.Capacity)
}

func TestLoad_EnvOverrides_InsecureFalse(t *testing.T) {
	t.Setenv("SERVER_INSECURE", "false")
	cfg, err := Load("/nonexistent/config.yaml")
	require.NoError(t, err)
	assert.False(t, cfg.Server.Insecure)
}

func TestValidate(t *testing.T) {
	cfg := Default()
	assert.Error(t, cfg.Validate(), "should fail without URL")

	cfg.Server.URL = "http://localhost:3000"
	assert.NoError(t, cfg.Validate())

	cfg.Runner.Labels = nil
	assert.Error(t, cfg.Validate(), "should fail without labels")
}

func TestValidate_GitCloneURL(t *testing.T) {
	for _, tc := range []struct {
		server, clone, errPart string
	}{
		{"https://gt.example.com", "", ""},
		{"https://gt.example.com", "https://gt.example.com", ""},
		{"https://gt.example.com", "https://gitea.gitea.svc:3443/", ""},
		{"http://gitea.gitea.svc:80", "http://gitea.gitea.svc:80", ""},
		{"https://gt.example.com", "http://gitea.gitea.svc:3000", "plain http"},
		{"https://gt.example.com", "HTTP://gitea.gitea.svc:3000", "plain http"},
		{"https://gt.example.com", "gitea.gitea.svc:3000", "want an http(s) URL"},
		{"https://gt.example.com", "ssh://git@gt.example.com", "want an http(s) URL"},
	} {
		cfg := validConfig()
		cfg.Server.URL = tc.server
		cfg.Runner.GitCloneURL = tc.clone
		err := cfg.Validate()
		if tc.errPart == "" {
			assert.NoError(t, err, "%s + %s", tc.server, tc.clone)
		} else {
			assert.ErrorContains(t, err, tc.errPart, "%s + %s", tc.server, tc.clone)
		}
	}
}

func TestValidate_Capacity(t *testing.T) {
	cfg := validConfig()
	cfg.Runner.Capacity = 0
	assert.ErrorContains(t, cfg.Validate(), "capacity")
}

func TestValidate_FetchInterval(t *testing.T) {
	cfg := validConfig()
	cfg.Runner.FetchInterval = 10 * time.Millisecond
	assert.ErrorContains(t, cfg.Validate(), "fetch_interval")
}

func TestValidate_FetchTimeout(t *testing.T) {
	cfg := validConfig()
	cfg.Runner.FetchTimeout = 1 * time.Millisecond // less than fetch_interval
	assert.ErrorContains(t, cfg.Validate(), "fetch_timeout")
}

func TestValidate_Timeout(t *testing.T) {
	cfg := validConfig()
	cfg.Runner.Timeout = 30 * time.Second
	assert.ErrorContains(t, cfg.Validate(), "timeout")
}

func TestValidate_CacheDir(t *testing.T) {
	cfg := validConfig()
	cfg.Cache.Enabled = true
	cfg.Cache.Dir = ""
	assert.ErrorContains(t, cfg.Validate(), "cache.dir")
}

func TestValidate_SnapshotClass(t *testing.T) {
	cfg := validConfig()
	cfg.Snapshot.Enabled = true
	cfg.Snapshot.Class = ""
	assert.ErrorContains(t, cfg.Validate(), "snapshot.class")
}

func TestValidate_SnapshotStorageClass(t *testing.T) {
	cfg := validConfig()
	cfg.Snapshot.Enabled = true
	cfg.Snapshot.Class = "zfs"
	cfg.Snapshot.StorageClass = ""
	assert.ErrorContains(t, cfg.Validate(), "snapshot.storage_class")
}

func TestValidate_SnapshotRetention(t *testing.T) {
	cfg := validConfig()
	cfg.Snapshot.Enabled = true
	cfg.Snapshot.Class = "zfs"
	cfg.Snapshot.StorageClass = "openebs-zfs"
	cfg.Snapshot.RetentionDays = 0
	assert.ErrorContains(t, cfg.Validate(), "retention_days")
}

func TestValidate_LogLevel(t *testing.T) {
	cfg := validConfig()
	cfg.Log.Level = "trace"
	assert.ErrorContains(t, cfg.Validate(), "log.level")

	for _, level := range []string{"debug", "info", "warn", "error"} {
		cfg.Log.Level = level
		assert.NoError(t, cfg.Validate(), "level %q should be valid", level)
	}
}

func validConfig() *Config {
	cfg := Default()
	cfg.Server.URL = "http://localhost:3000"
	return cfg
}

func TestConfig_AptProxyURL_FromEnv(t *testing.T) {
	t.Setenv("RUNNER_APT_PROXY_URL", "http://apt-cache.gitea.svc:3142")
	t.Setenv("SERVER_URL", "https://example")
	cfg, err := Load("/nonexistent")
	require.NoError(t, err)
	assert.Equal(t, "http://apt-cache.gitea.svc:3142", cfg.Runner.AptProxyURL)
}

func TestConfig_AptProxyURL_FromYAML(t *testing.T) {
	tmp, err := os.CreateTemp("", "drawbar-cfg-*.yaml")
	require.NoError(t, err)
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(`
server:
  url: https://example
runner:
  apt_proxy_url: http://apt-cache.gitea.svc:3142
  labels: ["x:docker://alpine"]
`)
	require.NoError(t, err)
	tmp.Close()

	cfg, err := Load(tmp.Name())
	require.NoError(t, err)
	assert.Equal(t, "http://apt-cache.gitea.svc:3142", cfg.Runner.AptProxyURL)
}

func TestDefault_ShutdownTimeout(t *testing.T) {
	cfg := Default()
	// With default Runner.Timeout=3h and FetchTimeout=30s,
	// min(3h, 10*30s)=5m, clamped to [30s, 5m] = 5m.
	assert.Equal(t, 5*time.Minute, cfg.Runner.ShutdownTimeout)
}

func TestLoad_ShutdownTimeout_FromYAML(t *testing.T) {
	t.Setenv("RUNNER_NAME", "")
	content := `
server:
  url: http://localhost:3000
runner:
  labels: ["x:docker://alpine"]
  shutdown_timeout: 90s
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, cfg.Runner.ShutdownTimeout)
}

func TestLoad_ShutdownTimeout_DefaultAppliedForZero(t *testing.T) {
	// YAML omits shutdown_timeout entirely — Load should fall back to Default.
	t.Setenv("RUNNER_NAME", "")
	content := `
server:
  url: http://localhost:3000
runner:
  labels: ["x:docker://alpine"]
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, 5*time.Minute, cfg.Runner.ShutdownTimeout)
}

func TestLoad_ShutdownTimeout_FromEnv(t *testing.T) {
	t.Setenv("SERVER_URL", "http://server:3000")
	t.Setenv("RUNNER_SHUTDOWN_TIMEOUT", "2m")
	cfg, err := Load("/nonexistent/config.yaml")
	require.NoError(t, err)
	assert.Equal(t, 2*time.Minute, cfg.Runner.ShutdownTimeout)
}

func TestValidate_ShutdownTimeout_TooSmall(t *testing.T) {
	cfg := validConfig()
	cfg.Runner.ShutdownTimeout = 500 * time.Millisecond
	assert.ErrorContains(t, cfg.Validate(), "shutdown_timeout")
}

func TestValidate_ShutdownTimeout_LargerThanTimeout(t *testing.T) {
	cfg := validConfig()
	cfg.Runner.Timeout = 2 * time.Minute
	cfg.Runner.ShutdownTimeout = 5 * time.Minute
	assert.ErrorContains(t, cfg.Validate(), "shutdown_timeout")
}

func TestDefault_ShutdownTimeout_ClampLow(t *testing.T) {
	// Construct a config where 10*FetchTimeout would be below 30s and verify
	// the clamp floor kicks in. Since Default() uses the global defaults, we
	// exercise the helper directly rather than via Default().
	got := computeShutdownTimeoutDefault(1*time.Hour, 1*time.Second)
	assert.Equal(t, 30*time.Second, got)
}

func TestDefault_ShutdownTimeout_ClampHigh(t *testing.T) {
	got := computeShutdownTimeoutDefault(3*time.Hour, 10*time.Minute)
	assert.Equal(t, 5*time.Minute, got)
}

func TestDefault_ShutdownTimeout_PicksMin(t *testing.T) {
	// Runner.Timeout is the lower bound — short jobs get short drain.
	got := computeShutdownTimeoutDefault(45*time.Second, 30*time.Second)
	// min(45s, 10*30s) = 45s, clamped to [30s, 5m] = 45s.
	assert.Equal(t, 45*time.Second, got)
}

func TestConfig_JobResources_FromYAML(t *testing.T) {
	tmp, err := os.CreateTemp("", "drawbar-cfg-*.yaml")
	require.NoError(t, err)
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(`
server:
  url: https://example
runner:
  labels: ["x:docker://alpine"]
  job_resources:
    cpu: "10"
    memory: 48Gi
`)
	require.NoError(t, err)
	tmp.Close()

	cfg, err := Load(tmp.Name())
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, "10", cfg.Runner.JobResources.CPU)
	assert.Equal(t, "48Gi", cfg.Runner.JobResources.Memory)
}

func TestConfig_JobResources_FromEnv(t *testing.T) {
	t.Setenv("SERVER_URL", "https://example")
	t.Setenv("RUNNER_JOB_CPU", "10")
	t.Setenv("RUNNER_JOB_MEMORY", "48Gi")
	cfg, err := Load("/nonexistent")
	require.NoError(t, err)
	assert.Equal(t, "10", cfg.Runner.JobResources.CPU)
	assert.Equal(t, "48Gi", cfg.Runner.JobResources.Memory)
}

func TestDefault_JobResourcesUnset(t *testing.T) {
	req, err := Default().Runner.JobResources.Requirements()
	require.NoError(t, err)
	assert.Empty(t, req.Limits, "no limits unless configured")
	assert.Empty(t, req.Requests)
}

func TestJobResources_Requirements(t *testing.T) {
	req, err := JobResources{CPU: "10", Memory: "48Gi"}.Requirements()
	require.NoError(t, err)
	cpu := req.Limits[corev1.ResourceCPU]
	mem := req.Limits[corev1.ResourceMemory]
	assert.Equal(t, int64(10), cpu.Value())
	assert.Equal(t, int64(48)<<30, mem.Value())
	assert.Empty(t, req.Requests, "requests are left to k8s, which copies the limits")

	req, err = JobResources{CPU: "10"}.Requirements()
	require.NoError(t, err)
	assert.Len(t, req.Limits, 1, "an unset memory limit stays unset")
}

func TestValidate_JobResources(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  JobResources
	}{
		{"unparseable cpu", JobResources{CPU: "ten"}},
		{"zero cpu", JobResources{CPU: "0"}},
		{"negative memory", JobResources{Memory: "-1Gi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.Runner.JobResources = tc.res
			assert.Error(t, cfg.Validate())
		})
	}
}

func TestJobResources_EphemeralStorage(t *testing.T) {
	req, err := JobResources{EphemeralStorage: "50Gi"}.Requirements()
	require.NoError(t, err)
	eph := req.Limits[corev1.ResourceEphemeralStorage]
	assert.Equal(t, int64(50)<<30, eph.Value())
	assert.Len(t, req.Limits, 1)
}

func TestConfig_ServiceResourcesAndEphemeral_FromYAML(t *testing.T) {
	tmp, err := os.CreateTemp("", "drawbar-cfg-*.yaml")
	require.NoError(t, err)
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(`
server:
  url: https://example
runner:
  labels: ["x:docker://alpine"]
  job_resources:
    ephemeral_storage: 50Gi
  service_resources:
    cpu: "4"
    memory: 8Gi
    ephemeral_storage: 10Gi
cache:
  min_free_bytes: 2147483648
`)
	require.NoError(t, err)
	tmp.Close()

	cfg, err := Load(tmp.Name())
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, "50Gi", cfg.Runner.JobResources.EphemeralStorage)
	assert.Equal(t, JobResources{CPU: "4", Memory: "8Gi", EphemeralStorage: "10Gi"}, cfg.Runner.ServiceResources)
	assert.Equal(t, int64(2)<<30, cfg.Cache.MinFreeBytes)
}

func TestConfig_ServiceResourcesAndEphemeral_FromEnv(t *testing.T) {
	t.Setenv("SERVER_URL", "https://example")
	t.Setenv("RUNNER_JOB_EPHEMERAL_STORAGE", "50Gi")
	t.Setenv("RUNNER_SERVICE_CPU", "4")
	t.Setenv("RUNNER_SERVICE_MEMORY", "8Gi")
	t.Setenv("RUNNER_SERVICE_EPHEMERAL_STORAGE", "10Gi")
	t.Setenv("CACHE_MIN_FREE_BYTES", "2147483648")
	cfg, err := Load("/nonexistent")
	require.NoError(t, err)
	assert.Equal(t, "50Gi", cfg.Runner.JobResources.EphemeralStorage)
	assert.Equal(t, JobResources{CPU: "4", Memory: "8Gi", EphemeralStorage: "10Gi"}, cfg.Runner.ServiceResources)
	assert.Equal(t, int64(2)<<30, cfg.Cache.MinFreeBytes)
}

func TestCacheAuthDir(t *testing.T) {
	d := Default().Cache
	assert.Equal(t, "/run/drawbar/cache-auth/key", d.KeyFile())
	assert.Equal(t, "/run/drawbar/cache-auth/revoked", d.RevokeDir())

	t.Setenv("SERVER_URL", "https://example")
	t.Setenv("CACHE_AUTH_DIR", "/tmp/auth")
	cfg, err := Load("/nonexistent")
	require.NoError(t, err)
	assert.Equal(t, "/tmp/auth", cfg.Cache.AuthDir)

	cfg = validConfig()
	cfg.Cache.Enabled = true
	cfg.Cache.AuthDir = ""
	assert.Error(t, cfg.Validate())
}

func TestDefault_CacheMinFreeBytes(t *testing.T) {
	assert.Equal(t, int64(1)<<30, Default().Cache.MinFreeBytes)
}

func TestValidate_ServiceResourcesAndMinFree(t *testing.T) {
	cfg := validConfig()
	cfg.Runner.ServiceResources = JobResources{Memory: "lots"}
	err := cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "runner.service_resources")

	cfg = validConfig()
	cfg.Runner.JobResources = JobResources{EphemeralStorage: "0"}
	assert.Error(t, cfg.Validate())

	cfg = validConfig()
	cfg.Cache.MinFreeBytes = -1
	assert.Error(t, cfg.Validate())
}

func TestSeccompProfile_DefaultsToRuntimeDefault(t *testing.T) {
	assert.Equal(t, "RuntimeDefault", Default().Runner.SeccompProfile)

	tmp, err := os.CreateTemp("", "drawbar-cfg-*.yaml")
	require.NoError(t, err)
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString("server:\n  url: https://example\nrunner:\n  labels: [\"x:docker://alpine\"]\n")
	require.NoError(t, err)
	tmp.Close()
	cfg, err := Load(tmp.Name())
	require.NoError(t, err)
	assert.Equal(t, "RuntimeDefault", cfg.Runner.SeccompProfile, "a config file without the key keeps the default")
}

func TestSeccompProfile_OptOut(t *testing.T) {
	tmp, err := os.CreateTemp("", "drawbar-cfg-*.yaml")
	require.NoError(t, err)
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString("server:\n  url: https://example\nrunner:\n  labels: [\"x:docker://alpine\"]\n  seccomp_profile: Unconfined\n")
	require.NoError(t, err)
	tmp.Close()
	cfg, err := Load(tmp.Name())
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, "Unconfined", cfg.Runner.SeccompProfile)

	t.Setenv("RUNNER_SECCOMP_PROFILE", "RuntimeDefault")
	cfg, err = Load(tmp.Name())
	require.NoError(t, err)
	assert.Equal(t, "RuntimeDefault", cfg.Runner.SeccompProfile, "env overrides the file")
}

func TestValidate_SeccompProfile(t *testing.T) {
	cfg := Default()
	cfg.Server.URL = "http://localhost:3000"
	for _, bad := range []string{"", "Localhost", "runtimedefault", "unconfined "} {
		cfg.Runner.SeccompProfile = bad
		assert.ErrorContains(t, cfg.Validate(), "runner.seccomp_profile", "%q", bad)
	}
}

func TestJobServiceAccount(t *testing.T) {
	assert.Empty(t, Default().Runner.JobServiceAccount, "unset keeps the namespace default account")

	tmp, err := os.CreateTemp("", "drawbar-cfg-*.yaml")
	require.NoError(t, err)
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString("server:\n  url: https://example\nrunner:\n  labels: [\"x:docker://alpine\"]\n  job_service_account: drawbar-job\n")
	require.NoError(t, err)
	tmp.Close()
	cfg, err := Load(tmp.Name())
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, "drawbar-job", cfg.Runner.JobServiceAccount)

	t.Setenv("RUNNER_JOB_SERVICE_ACCOUNT", "other-job")
	cfg, err = Load(tmp.Name())
	require.NoError(t, err)
	assert.Equal(t, "other-job", cfg.Runner.JobServiceAccount, "env overrides the file")
}

func TestValidate_JobServiceAccount(t *testing.T) {
	cfg := Default()
	cfg.Server.URL = "http://localhost:3000"
	for _, bad := range []string{"Drawbar-Job", "drawbar_job", "-job"} {
		cfg.Runner.JobServiceAccount = bad
		assert.ErrorContains(t, cfg.Validate(), "runner.job_service_account", "%q", bad)
	}
}

func TestActionSourcePolicy(t *testing.T) {
	d := Default().Runner
	assert.Empty(t, d.ActionsAllowedHosts, "by default any http(s) host is allowed")
	assert.False(t, d.ActionsRequireSHA)
	assert.Equal(t, time.Hour, d.ActionsRefreshInterval)

	tmp, err := os.CreateTemp("", "drawbar-cfg-*.yaml")
	require.NoError(t, err)
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString("server:\n  url: https://example\nrunner:\n  labels: [\"x:docker://alpine\"]\n" +
		"  actions_allowed_hosts: [github.com, \"gt.example:3000\"]\n  actions_require_sha: true\n  actions_refresh_interval: 15m\n")
	require.NoError(t, err)
	tmp.Close()
	cfg, err := Load(tmp.Name())
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, []string{"github.com", "gt.example:3000"}, cfg.Runner.ActionsAllowedHosts)
	assert.True(t, cfg.Runner.ActionsRequireSHA)
	assert.Equal(t, 15*time.Minute, cfg.Runner.ActionsRefreshInterval)

	t.Setenv("RUNNER_ACTIONS_ALLOWED_HOSTS", "code.forgejo.org")
	t.Setenv("RUNNER_ACTIONS_REQUIRE_SHA", "false")
	t.Setenv("RUNNER_ACTIONS_REFRESH_INTERVAL", "2h")
	cfg, err = Load(tmp.Name())
	require.NoError(t, err)
	assert.Equal(t, []string{"code.forgejo.org"}, cfg.Runner.ActionsAllowedHosts)
	assert.False(t, cfg.Runner.ActionsRequireSHA)
	assert.Equal(t, 2*time.Hour, cfg.Runner.ActionsRefreshInterval)
}

func TestValidate_ActionSourcePolicy(t *testing.T) {
	cfg := Default()
	cfg.Server.URL = "http://localhost:3000"
	for _, bad := range []string{"", "https://github.com", "github.com/actions", "u@github.com"} {
		cfg.Runner.ActionsAllowedHosts = []string{bad}
		assert.ErrorContains(t, cfg.Validate(), "runner.actions_allowed_hosts", "%q", bad)
	}
	cfg.Runner.ActionsAllowedHosts = nil
	cfg.Runner.ActionsRefreshInterval = 30 * time.Second
	assert.ErrorContains(t, cfg.Validate(), "runner.actions_refresh_interval")
}

// Thresholds for giving up on a job pod that can't make progress (#28).
func TestStuckPodThresholds(t *testing.T) {
	d := Default().Runner
	assert.Equal(t, 2*time.Minute, d.ImagePullTimeout)
	assert.Equal(t, int32(3), d.CrashLoopRestarts)
	assert.Equal(t, 10*time.Minute, d.UnschedulableTimeout)

	tmp, err := os.CreateTemp("", "drawbar-cfg-*.yaml")
	require.NoError(t, err)
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString("server:\n  url: https://example\nrunner:\n  labels: [\"x:docker://alpine\"]\n" +
		"  image_pull_timeout: 5m\n  crash_loop_restarts: 5\n  unschedulable_timeout: 20m\n")
	require.NoError(t, err)
	tmp.Close()
	cfg, err := Load(tmp.Name())
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, 5*time.Minute, cfg.Runner.ImagePullTimeout)
	assert.Equal(t, int32(5), cfg.Runner.CrashLoopRestarts)
	assert.Equal(t, 20*time.Minute, cfg.Runner.UnschedulableTimeout)

	t.Setenv("RUNNER_IMAGE_PULL_TIMEOUT", "90s")
	t.Setenv("RUNNER_CRASH_LOOP_RESTARTS", "2")
	t.Setenv("RUNNER_UNSCHEDULABLE_TIMEOUT", "15m")
	cfg, err = Load(tmp.Name())
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, cfg.Runner.ImagePullTimeout)
	assert.Equal(t, int32(2), cfg.Runner.CrashLoopRestarts)
	assert.Equal(t, 15*time.Minute, cfg.Runner.UnschedulableTimeout)
}

func TestValidate_StuckPodThresholds(t *testing.T) {
	base := func() *Config {
		cfg := Default()
		cfg.Server.URL = "http://localhost:3000"
		return cfg
	}
	cfg := base()
	cfg.Runner.ImagePullTimeout = time.Second
	assert.ErrorContains(t, cfg.Validate(), "runner.image_pull_timeout")
	cfg = base()
	cfg.Runner.CrashLoopRestarts = -1
	assert.ErrorContains(t, cfg.Validate(), "runner.crash_loop_restarts")
	cfg = base()
	cfg.Runner.UnschedulableTimeout = 10 * time.Second
	assert.ErrorContains(t, cfg.Validate(), "runner.unschedulable_timeout")
	cfg = base()
	cfg.Runner.UnschedulableTimeout = 4 * time.Hour
	assert.ErrorContains(t, cfg.Validate(), "runner.unschedulable_timeout")
}
