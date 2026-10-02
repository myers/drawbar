package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

type Config struct {
	Server   ServerConfig   `yaml:"server"`
	Runner   RunnerConfig   `yaml:"runner"`
	Cache    CacheConfig    `yaml:"cache"`
	Snapshot SnapshotConfig `yaml:"snapshot"`
	Log      LogConfig      `yaml:"log"`
}

type ServerConfig struct {
	URL               string `yaml:"url"`
	RegistrationToken string `yaml:"registration_token"`
	Insecure          bool   `yaml:"insecure"`
}

type RunnerConfig struct {
	Name            string        `yaml:"name"`
	Labels          []string      `yaml:"labels"`
	Capacity        int           `yaml:"capacity"`
	Ephemeral       bool          `yaml:"ephemeral"`
	FetchInterval   time.Duration `yaml:"fetch_interval"`
	FetchTimeout    time.Duration `yaml:"fetch_timeout"`
	Timeout         time.Duration `yaml:"timeout"`
	ShutdownTimeout time.Duration `yaml:"shutdown_timeout"`
	GitCloneURL     string        `yaml:"git_clone_url"`
	ActionsURL      string        `yaml:"actions_url"`
	// ActionsAllowedHosts, when set, are the only hosts ("github.com",
	// "gt.example.com:3000") `uses:` actions may be fetched from, whether a
	// workflow names the host or the default actions URL implies it. Empty
	// allows any http(s) host. Other URL schemes are always refused.
	ActionsAllowedHosts []string `yaml:"actions_allowed_hosts"`
	// ActionsRequireSHA refuses any action not pinned to a full commit SHA
	// (uses: org/repo@<40 hex>), GitHub's advice for third-party actions.
	ActionsRequireSHA bool `yaml:"actions_require_sha"`
	// ActionsRefreshInterval is how long a clone of an action's tag or
	// branch is reused before the ref is fetched again, since upstream can
	// move it. A commit SHA's clone is reused forever. Default: 1h.
	ActionsRefreshInterval time.Duration `yaml:"actions_refresh_interval"`
	ControllerImage        string        `yaml:"controller_image"`
	JobSecrets             []JobSecret   `yaml:"job_secrets"`
	AptProxyURL            string        `yaml:"apt_proxy_url"` // injected as http_proxy into job pods
	JobResources           JobResources  `yaml:"job_resources"`
	// ServiceResources caps each `services:` sidecar of a job pod. Without
	// it a workflow could run its load in a service container and step
	// around job_resources.
	ServiceResources JobResources `yaml:"service_resources"`
	// SeccompProfile is the seccomp profile type of every job pod:
	// RuntimeDefault (the default) or Unconfined. Unconfined is the
	// operator's opt-out for a runner whose workflows need syscalls the
	// runtime's default profile blocks (e.g. unshare for bwrap or rootless
	// podman in a step). The BuildKit service sidecar keeps its own
	// Unconfined profile either way.
	SeccompProfile string `yaml:"seccomp_profile"`
	// JobServiceAccount is the ServiceAccount of every job pod. Empty = the
	// job namespace's default account, whose imagePullSecrets every job pod
	// then inherits: any workflow could pull (and run) whatever those
	// credentials can read. Name an account with no pull secrets.
	JobServiceAccount string `yaml:"job_service_account"`
	// A job pod that can't make progress is given up on (#28): the task
	// fails with the kubelet's or scheduler's reason and its Job is
	// deleted, instead of holding its requests until the job timeout.
	// ImagePullTimeout is how long any container's image pull may keep
	// failing (default 2m). CrashLoopRestarts is how many restarts a
	// crash-looping container, such as a service, gets (default 3).
	// UnschedulableTimeout is how long the pod may wait unschedulable, or
	// the Job podless under a ResourceQuota (default 10m); keep it long
	// enough for another job's resources to free.
	ImagePullTimeout     time.Duration `yaml:"image_pull_timeout"`
	CrashLoopRestarts    int32         `yaml:"crash_loop_restarts"`
	UnschedulableTimeout time.Duration `yaml:"unschedulable_timeout"`
}

// JobResources caps a container of every job pod: runner.job_resources the
// runner container, where the workflow's steps run, and
// runner.service_resources each service sidecar. Empty fields mean no limit.
// Without a CPU limit a build sees every host CPU (cargo, make -j$(nproc)
// and test runners size themselves from the cgroup), which on a big shared
// host can drive it into memory pressure. Only limits are set; k8s copies
// them into requests.
//
// EphemeralStorage caps the container's writable layer and logs; on the
// runner it also becomes the sizeLimit of the /workspace emptyDir. Past
// either, the kubelet evicts the pod instead of letting it fill the node's
// disk and evict everything else.
type JobResources struct {
	CPU              string `yaml:"cpu"`               // e.g. "10" or "2500m"
	Memory           string `yaml:"memory"`            // e.g. "48Gi"
	EphemeralStorage string `yaml:"ephemeral_storage"` // e.g. "50Gi"
}

// Requirements converts the configured caps into the runner container's
// ResourceRequirements.
func (r JobResources) Requirements() (corev1.ResourceRequirements, error) {
	var req corev1.ResourceRequirements
	for _, f := range []struct {
		name  corev1.ResourceName
		value string
	}{
		{corev1.ResourceCPU, r.CPU},
		{corev1.ResourceMemory, r.Memory},
		{corev1.ResourceEphemeralStorage, r.EphemeralStorage},
	} {
		if f.value == "" {
			continue
		}
		q, err := resource.ParseQuantity(f.value)
		if err != nil {
			return req, fmt.Errorf("parsing %s: %w", f.name, err)
		}
		if q.Sign() <= 0 {
			return req, fmt.Errorf("%s must be > 0 (got %q)", f.name, f.value)
		}
		if req.Limits == nil {
			req.Limits = corev1.ResourceList{}
		}
		req.Limits[f.name] = q
	}
	return req, nil
}

type CacheConfig struct {
	Enabled bool   `yaml:"enabled"` // default: true
	Dir     string `yaml:"dir"`     // cache storage directory, default: /cache
	Port    uint16 `yaml:"port"`    // cache proxy listen port, default: 9300
	// ServiceName is the host job pods reach the cache server by: the cache
	// Service's DNS name, qualified with its namespace (the chart sets
	// "<release>-cache.<namespace>.svc" via CACHE_SERVICE_NAME). Unlike the
	// controller pod's IP it survives restarts. Empty falls back to the
	// controller's outbound IP, for running outside a cluster.
	ServiceName string `yaml:"service_name"`
	MaxJobBytes int64  `yaml:"max_job_bytes"` // per-job artifact-cache upload budget in bytes, default: 10 GiB
	// MinFreeBytes is the free space the artifact cache keeps on its volume
	// for the SQLite DB and the action clones next to the blobs. Uploads
	// evict least-recently-used entries to stay above it and are refused
	// when they can't. Default: 1 GiB.
	MinFreeBytes int64 `yaml:"min_free_bytes"`
	// AuthDir is a directory the controller and the cache server share, and
	// nothing else: the controller writes the key it signs job tokens with
	// ("key") and marks tokens revoked when their job ends ("revoked/"); the
	// cache server only reads it. In the chart it is an in-memory emptyDir
	// mounted read-only into the cache container. Default:
	// /run/drawbar/cache-auth.
	AuthDir string `yaml:"auth_dir"`
}

// KeyFile is where the key job tokens are signed with lives.
func (c CacheConfig) KeyFile() string { return filepath.Join(c.AuthDir, "key") }

// RevokeDir is where revoked job tokens are marked.
func (c CacheConfig) RevokeDir() string { return filepath.Join(c.AuthDir, "revoked") }

// SnapshotConfig controls ZFS-backed workspace caching via VolumeSnapshot CRD.
type SnapshotConfig struct {
	Enabled       bool   `yaml:"enabled"`        // default: false
	Class         string `yaml:"class"`          // VolumeSnapshotClass name
	StorageClass  string `yaml:"storage_class"`  // StorageClass for PVCs created from snapshots
	Size          string `yaml:"size"`           // PVC size (e.g., "10Gi"), default: "10Gi"
	RetentionDays int    `yaml:"retention_days"` // GC threshold, default: 7
}

type LogConfig struct {
	Level string `yaml:"level"`
}

// Default returns a Config with sensible defaults.
func Default() *Config {
	hostname, _ := os.Hostname()
	cfg := &Config{
		Runner: RunnerConfig{
			Name:          hostname,
			Labels:        []string{"ubuntu-latest:docker://node:22-bookworm"},
			Capacity:      1,
			FetchInterval: 2 * time.Second,
			// Forgejo's long-poll holds the connection ~50s when no tasks are
			// available, so a short FetchTimeout means every healthy poll
			// returns CodeDeadlineExceeded (client-side cancel). That signal
			// counts as a successful round trip in the heartbeat logic, which
			// is correct — but a timeout shorter than the h2 ReadIdleTimeout
			// (~15s) would also short-circuit the transport-wedge detection.
			// Match the Helm default of 30s.
			FetchTimeout:   30 * time.Second,
			Timeout:        3 * time.Hour,
			SeccompProfile: "RuntimeDefault",

			ActionsRefreshInterval: time.Hour,

			ImagePullTimeout:     2 * time.Minute,
			CrashLoopRestarts:    3,
			UnschedulableTimeout: 10 * time.Minute,
		},
		Cache: CacheConfig{
			Enabled:      true,
			Dir:          "/cache",
			Port:         9300,
			MaxJobBytes:  10 << 30,
			MinFreeBytes: 1 << 30,
			AuthDir:      "/run/drawbar/cache-auth",
		},
		Snapshot: SnapshotConfig{
			Size:          "10Gi",
			RetentionDays: 7,
		},
		Log: LogConfig{
			Level: "info",
		},
	}
	cfg.Runner.ShutdownTimeout = computeShutdownTimeoutDefault(cfg.Runner.Timeout, cfg.Runner.FetchTimeout)
	return cfg
}

// computeShutdownTimeoutDefault returns the default Runner.ShutdownTimeout:
// min(Runner.Timeout, 10*Runner.FetchTimeout), clamped to [30s, 5m]. Long
// enough to flush the final UpdateTask + Job delete; short enough that pod
// eviction during a node drain doesn't take hours.
func computeShutdownTimeoutDefault(timeout, fetchTimeout time.Duration) time.Duration {
	const (
		floor   = 30 * time.Second
		ceiling = 5 * time.Minute
	)
	d := min(timeout, 10*fetchTimeout)
	return max(floor, min(d, ceiling))
}

// Load reads a YAML config file and applies defaults and env overrides.
func Load(path string) (*Config, error) {
	cfg := Default()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// No config file — use defaults + env overrides.
			cfg.applyEnvOverrides()
			return cfg, nil
		}
		return nil, fmt.Errorf("reading config: %w", err)
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}

	// Re-apply defaults for zero values that weren't set in the file.
	defaults := Default()
	if cfg.Runner.Name == "" {
		cfg.Runner.Name = defaults.Runner.Name
	}
	if cfg.Runner.Capacity == 0 {
		cfg.Runner.Capacity = defaults.Runner.Capacity
	}
	if cfg.Runner.FetchInterval == 0 {
		cfg.Runner.FetchInterval = defaults.Runner.FetchInterval
	}
	if cfg.Runner.FetchTimeout == 0 {
		cfg.Runner.FetchTimeout = defaults.Runner.FetchTimeout
	}
	if cfg.Runner.Timeout == 0 {
		cfg.Runner.Timeout = defaults.Runner.Timeout
	}
	if cfg.Runner.ShutdownTimeout == 0 {
		cfg.Runner.ShutdownTimeout = computeShutdownTimeoutDefault(cfg.Runner.Timeout, cfg.Runner.FetchTimeout)
	}
	if cfg.Runner.SeccompProfile == "" {
		cfg.Runner.SeccompProfile = defaults.Runner.SeccompProfile
	}
	if cfg.Runner.ActionsRefreshInterval == 0 {
		cfg.Runner.ActionsRefreshInterval = defaults.Runner.ActionsRefreshInterval
	}
	if cfg.Runner.ImagePullTimeout == 0 {
		cfg.Runner.ImagePullTimeout = defaults.Runner.ImagePullTimeout
	}
	if cfg.Runner.CrashLoopRestarts == 0 {
		cfg.Runner.CrashLoopRestarts = defaults.Runner.CrashLoopRestarts
	}
	if cfg.Runner.UnschedulableTimeout == 0 {
		cfg.Runner.UnschedulableTimeout = defaults.Runner.UnschedulableTimeout
	}
	if cfg.Log.Level == "" {
		cfg.Log.Level = defaults.Log.Level
	}
	if cfg.Cache.Dir == "" {
		cfg.Cache.Dir = defaults.Cache.Dir
	}
	if cfg.Cache.Port == 0 {
		cfg.Cache.Port = defaults.Cache.Port
	}
	if cfg.Cache.MaxJobBytes == 0 {
		cfg.Cache.MaxJobBytes = defaults.Cache.MaxJobBytes
	}
	if cfg.Cache.MinFreeBytes == 0 {
		cfg.Cache.MinFreeBytes = defaults.Cache.MinFreeBytes
	}
	if cfg.Cache.AuthDir == "" {
		cfg.Cache.AuthDir = defaults.Cache.AuthDir
	}

	cfg.applyEnvOverrides()
	return cfg, nil
}

// validateGitCloneURL refuses a runner.git_clone_url that downgrades an https
// server.url to plaintext. Job pods get it as ACTIONS_RUNTIME_URL and
// ACTIONS_RESULTS_URL and send their runtime token to it, so plain http
// would put that token on the pod network in clear (#13). A forge that is
// plain http to begin with (a dev cluster) may keep an http clone URL.
func validateGitCloneURL(serverURL, cloneURL string) error {
	if cloneURL == "" {
		return nil
	}
	u, err := url.Parse(cloneURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("runner.git_clone_url: want an http(s) URL, got %q", cloneURL)
	}
	s, err := url.Parse(serverURL)
	if err == nil && s.Scheme == "https" && u.Scheme != "https" {
		return fmt.Errorf("runner.git_clone_url %q is plain http but server.url is https: "+
			"job pods would send their runtime token in clear; use an https URL or leave it unset to use server.url", cloneURL)
	}
	return nil
}

// Validate checks that required fields are set and values are sane.
func (c *Config) Validate() error {
	// Server.
	if c.Server.URL == "" {
		return fmt.Errorf("server.url is required (set via config or SERVER_URL)")
	}
	if err := validateGitCloneURL(c.Server.URL, c.Runner.GitCloneURL); err != nil {
		return err
	}

	// Runner.
	if len(c.Runner.Labels) == 0 {
		return fmt.Errorf("runner.labels must have at least one entry")
	}
	if c.Runner.Capacity < 1 {
		return fmt.Errorf("runner.capacity must be >= 1 (got %d)", c.Runner.Capacity)
	}
	if c.Runner.FetchInterval < 100*time.Millisecond {
		return fmt.Errorf("runner.fetch_interval must be >= 100ms (got %s)", c.Runner.FetchInterval)
	}
	if c.Runner.FetchTimeout < c.Runner.FetchInterval {
		return fmt.Errorf("runner.fetch_timeout (%s) must be >= fetch_interval (%s)", c.Runner.FetchTimeout, c.Runner.FetchInterval)
	}
	if c.Runner.Timeout < 1*time.Minute {
		return fmt.Errorf("runner.timeout must be >= 1m (got %s)", c.Runner.Timeout)
	}
	if c.Runner.ShutdownTimeout < 1*time.Second {
		return fmt.Errorf("runner.shutdown_timeout must be >= 1s (got %s)", c.Runner.ShutdownTimeout)
	}
	if c.Runner.ShutdownTimeout > c.Runner.Timeout {
		return fmt.Errorf("runner.shutdown_timeout (%s) must be <= runner.timeout (%s)", c.Runner.ShutdownTimeout, c.Runner.Timeout)
	}

	if c.Runner.ImagePullTimeout < 10*time.Second {
		return fmt.Errorf("runner.image_pull_timeout must be >= 10s (got %s)", c.Runner.ImagePullTimeout)
	}
	if c.Runner.CrashLoopRestarts < 1 {
		return fmt.Errorf("runner.crash_loop_restarts must be >= 1 (got %d)", c.Runner.CrashLoopRestarts)
	}
	if c.Runner.UnschedulableTimeout < 1*time.Minute {
		return fmt.Errorf("runner.unschedulable_timeout must be >= 1m (got %s)", c.Runner.UnschedulableTimeout)
	}
	if c.Runner.UnschedulableTimeout > c.Runner.Timeout || c.Runner.ImagePullTimeout > c.Runner.Timeout {
		return fmt.Errorf("runner.image_pull_timeout and runner.unschedulable_timeout must be <= runner.timeout (%s)", c.Runner.Timeout)
	}

	if _, err := c.Runner.JobResources.Requirements(); err != nil {
		return fmt.Errorf("runner.job_resources: %w", err)
	}
	if _, err := c.Runner.ServiceResources.Requirements(); err != nil {
		return fmt.Errorf("runner.service_resources: %w", err)
	}
	switch c.Runner.SeccompProfile {
	case "RuntimeDefault", "Unconfined":
		// valid
	default:
		return fmt.Errorf("runner.seccomp_profile must be RuntimeDefault or Unconfined (got %q)", c.Runner.SeccompProfile)
	}
	if sa := c.Runner.JobServiceAccount; sa != "" {
		if errs := validation.IsDNS1123Subdomain(sa); len(errs) > 0 {
			return fmt.Errorf("runner.job_service_account %q: %s", sa, strings.Join(errs, "; "))
		}
	}

	for _, h := range c.Runner.ActionsAllowedHosts {
		if h == "" || strings.ContainsAny(h, "/@ ") {
			return fmt.Errorf("runner.actions_allowed_hosts: want a host or host:port, got %q", h)
		}
	}
	// The cache keeps a ref's previous commit for jobs already resolved to
	// it, so a refresh must not come round faster than a job starts.
	if c.Runner.ActionsRefreshInterval < time.Minute {
		return fmt.Errorf("runner.actions_refresh_interval must be >= 1m (got %s)", c.Runner.ActionsRefreshInterval)
	}

	if err := validateJobSecrets(c.Runner.JobSecrets); err != nil {
		return err
	}

	// Cache.
	if c.Cache.Enabled && c.Cache.Dir == "" {
		return fmt.Errorf("cache.dir is required when cache is enabled")
	}
	if c.Cache.MaxJobBytes < 0 {
		return fmt.Errorf("cache.max_job_bytes must not be negative, got %d", c.Cache.MaxJobBytes)
	}
	if c.Cache.MinFreeBytes < 0 {
		return fmt.Errorf("cache.min_free_bytes must not be negative, got %d", c.Cache.MinFreeBytes)
	}
	if c.Cache.Enabled && c.Cache.AuthDir == "" {
		return fmt.Errorf("cache.auth_dir is required when cache is enabled")
	}

	// Snapshot.
	if c.Snapshot.Enabled {
		if c.Snapshot.Class == "" {
			return fmt.Errorf("snapshot.class is required when snapshot caching is enabled")
		}
		if c.Snapshot.StorageClass == "" {
			return fmt.Errorf("snapshot.storage_class is required when snapshot caching is enabled")
		}
		if c.Snapshot.RetentionDays < 1 {
			return fmt.Errorf("snapshot.retention_days must be >= 1 (got %d)", c.Snapshot.RetentionDays)
		}
	}

	// Log.
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
		// valid
	default:
		return fmt.Errorf("log.level must be one of: debug, info, warn, error (got %q)", c.Log.Level)
	}

	return nil
}

func (c *Config) applyEnvOverrides() {
	if v := os.Getenv("SERVER_URL"); v != "" {
		c.Server.URL = v
	}
	if v := os.Getenv("SERVER_REGISTRATION_TOKEN"); v != "" {
		c.Server.RegistrationToken = v
	}
	if v := os.Getenv("SERVER_INSECURE"); v != "" {
		c.Server.Insecure = v == "true" || v == "1"
	}
	if v := os.Getenv("RUNNER_NAME"); v != "" {
		c.Runner.Name = v
	}
	if v := os.Getenv("RUNNER_LABELS"); v != "" {
		c.Runner.Labels = strings.Split(v, ",")
	}
	if v := os.Getenv("RUNNER_CAPACITY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Runner.Capacity = n
		}
	}
	if v := os.Getenv("RUNNER_EPHEMERAL"); v != "" {
		c.Runner.Ephemeral = v == "true" || v == "1"
	}
	if v := os.Getenv("LOG_LEVEL"); v != "" {
		c.Log.Level = v
	}
	if v := os.Getenv("RUNNER_GIT_CLONE_URL"); v != "" {
		c.Runner.GitCloneURL = v
	}
	if v := os.Getenv("RUNNER_ACTIONS_URL"); v != "" {
		c.Runner.ActionsURL = v
	}
	if v := os.Getenv("RUNNER_ACTIONS_ALLOWED_HOSTS"); v != "" {
		c.Runner.ActionsAllowedHosts = strings.Split(v, ",")
	}
	if v := os.Getenv("RUNNER_ACTIONS_REQUIRE_SHA"); v != "" {
		c.Runner.ActionsRequireSHA = v == "true" || v == "1"
	}
	if v := os.Getenv("RUNNER_ACTIONS_REFRESH_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.Runner.ActionsRefreshInterval = d
		}
	}
	if v := os.Getenv("CONTROLLER_IMAGE"); v != "" {
		c.Runner.ControllerImage = v
	}
	if v := os.Getenv("RUNNER_APT_PROXY_URL"); v != "" {
		c.Runner.AptProxyURL = v
	}
	if v := os.Getenv("RUNNER_JOB_CPU"); v != "" {
		c.Runner.JobResources.CPU = v
	}
	if v := os.Getenv("RUNNER_JOB_MEMORY"); v != "" {
		c.Runner.JobResources.Memory = v
	}
	if v := os.Getenv("RUNNER_JOB_EPHEMERAL_STORAGE"); v != "" {
		c.Runner.JobResources.EphemeralStorage = v
	}
	if v := os.Getenv("RUNNER_SERVICE_CPU"); v != "" {
		c.Runner.ServiceResources.CPU = v
	}
	if v := os.Getenv("RUNNER_SERVICE_MEMORY"); v != "" {
		c.Runner.ServiceResources.Memory = v
	}
	if v := os.Getenv("RUNNER_SERVICE_EPHEMERAL_STORAGE"); v != "" {
		c.Runner.ServiceResources.EphemeralStorage = v
	}
	if v := os.Getenv("RUNNER_SECCOMP_PROFILE"); v != "" {
		c.Runner.SeccompProfile = v
	}
	if v := os.Getenv("RUNNER_JOB_SERVICE_ACCOUNT"); v != "" {
		c.Runner.JobServiceAccount = v
	}
	if v := os.Getenv("RUNNER_IMAGE_PULL_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.Runner.ImagePullTimeout = d
		}
	}
	if v := os.Getenv("RUNNER_CRASH_LOOP_RESTARTS"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 32); err == nil {
			c.Runner.CrashLoopRestarts = int32(n)
		}
	}
	if v := os.Getenv("RUNNER_UNSCHEDULABLE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.Runner.UnschedulableTimeout = d
		}
	}
	if v := os.Getenv("RUNNER_SHUTDOWN_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.Runner.ShutdownTimeout = d
		}
	}
	if v := os.Getenv("CACHE_ENABLED"); v != "" {
		c.Cache.Enabled = v == "true" || v == "1"
	}
	if v := os.Getenv("CACHE_DIR"); v != "" {
		c.Cache.Dir = v
	}
	if v := os.Getenv("CACHE_PORT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Cache.Port = uint16(n)
		}
	}
	if v := os.Getenv("CACHE_SERVICE_NAME"); v != "" {
		c.Cache.ServiceName = v
	}
	if v := os.Getenv("CACHE_MAX_JOB_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			c.Cache.MaxJobBytes = n
		}
	}
	if v := os.Getenv("CACHE_AUTH_DIR"); v != "" {
		c.Cache.AuthDir = v
	}
	if v := os.Getenv("CACHE_MIN_FREE_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			c.Cache.MinFreeBytes = n
		}
	}
	// Snapshot config.
	if v := os.Getenv("SNAPSHOT_ENABLED"); v != "" {
		c.Snapshot.Enabled = v == "true" || v == "1"
	}
	if v := os.Getenv("SNAPSHOT_CLASS"); v != "" {
		c.Snapshot.Class = v
	}
	if v := os.Getenv("SNAPSHOT_STORAGE_CLASS"); v != "" {
		c.Snapshot.StorageClass = v
	}
	if v := os.Getenv("SNAPSHOT_SIZE"); v != "" {
		c.Snapshot.Size = v
	}
	if v := os.Getenv("SNAPSHOT_RETENTION_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Snapshot.RetentionDays = n
		}
	}
}
