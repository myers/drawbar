package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"connectrpc.com/connect"
	"github.com/nektos/act/pkg/common"
	"github.com/nektos/act/pkg/exprparser"

	snapshotclient "github.com/kubernetes-csi/external-snapshotter/client/v8/clientset/versioned"

	"github.com/myers/drawbar/pkg/actions"
	"github.com/myers/drawbar/pkg/cache"
	"github.com/myers/drawbar/pkg/config"
	"github.com/myers/drawbar/pkg/expressions"
	"github.com/myers/drawbar/pkg/k8s"
	"github.com/myers/drawbar/pkg/labels"
	"github.com/myers/drawbar/pkg/reporter"
	"github.com/myers/drawbar/pkg/server"
	"github.com/myers/drawbar/pkg/snapshot"
	"github.com/myers/drawbar/pkg/types"

	"github.com/myers/drawbar/pkg/version"
	"github.com/myers/drawbar/pkg/workflow"

	"google.golang.org/protobuf/types/known/structpb"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
)

// cliFlags holds the parsed command-line flags.
type cliFlags struct {
	ConfigPath      string
	CredentialFile  string
	SecretName      string
	SecretNamespace string
	Kubeconfig      string
	JobNamespace    string
	// BuildKitJobNamespace, when set, is where jobs with a moby/buildkit
	// service run: the one job shape that needs an exception to Pod
	// Security baseline (#18).
	BuildKitJobNamespace string
	// LegacyJobNamespaces are namespaces jobs used to run in. The
	// controller never creates anything there; it only sweeps orphaned
	// jobs at startup and garbage-collects old snapshots, so a move to a
	// new job namespace leaves nothing behind.
	LegacyJobNamespaces []string
}

// parseFlags registers and parses flags on the given FlagSet.
func parseFlags(fs *flag.FlagSet, args []string) (*cliFlags, error) {
	f := &cliFlags{}
	fs.StringVar(&f.ConfigPath, "config", "config.yaml", "path to config file")
	fs.StringVar(&f.CredentialFile, "credential-file", "", "path to credential file (local dev; omit for k8s Secret)")
	fs.StringVar(&f.SecretName, "secret-name", "drawbar", "k8s Secret name for credentials")
	fs.StringVar(&f.SecretNamespace, "secret-namespace", "", "k8s namespace for credential Secret (default: current namespace)")
	fs.StringVar(&f.Kubeconfig, "kubeconfig", "", "path to kubeconfig (for out-of-cluster dev)")
	fs.StringVar(&f.JobNamespace, "job-namespace", "", "k8s namespace for job pods (default: same as credential namespace)")
	fs.StringVar(&f.BuildKitJobNamespace, "buildkit-job-namespace", "", "k8s namespace for jobs with a moby/buildkit service (default: the job namespace)")
	legacy := fs.String("legacy-job-namespaces", "", "comma-separated namespaces jobs used to run in; only swept for orphaned jobs and expired snapshots")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	f.LegacyJobNamespaces = splitNamespaces(*legacy)
	return f, nil
}

// splitNamespaces splits a comma-separated namespace list, dropping blanks.
func splitNamespaces(s string) []string {
	var out []string
	for _, ns := range strings.Split(s, ",") {
		if ns = strings.TrimSpace(ns); ns != "" {
			out = append(out, ns)
		}
	}
	return out
}

// jobNamespaces is the controller's namespace layout (#18): Jobs go to
// Default, or to BuildKit when they carry a moby/buildkit service; Legacy
// namespaces only ever see cleanup.
type jobNamespaces struct {
	Default  string
	BuildKit string
	Legacy   []string
}

// forServices returns the namespace a job with these services runs in.
func (n jobNamespaces) forServices(services []k8s.ServiceSpec) string {
	if n.BuildKit == "" {
		return n.Default
	}
	for _, s := range services {
		if isBuildKitImage(s.Image) {
			return n.BuildKit
		}
	}
	return n.Default
}

// all lists every namespace to sweep: where jobs run, then legacy ones,
// without duplicates.
func (n jobNamespaces) all() []string {
	var out []string
	seen := map[string]bool{}
	for _, ns := range append([]string{n.Default, n.BuildKit}, n.Legacy...) {
		if ns == "" || seen[ns] {
			continue
		}
		seen[ns] = true
		out = append(out, ns)
	}
	return out
}

// resolveNamespace returns explicit if non-empty, otherwise fallback.
func resolveNamespace(explicit, fallback string) string {
	if explicit != "" {
		return explicit
	}
	return fallback
}

// createStore builds the appropriate credential store based on flags.
func createStore(credFile string, k8sClient kubernetes.Interface, namespace, secretName string) server.CredentialStore {
	if credFile != "" {
		slog.Info("using file credential store", "path", credFile)
		return &server.FileStore{Path: credFile}
	}
	slog.Info("using k8s secret credential store", "namespace", namespace, "name", secretName)
	return &server.SecretStore{
		Client:    k8sClient,
		Namespace: namespace,
		Name:      secretName,
	}
}

func main() {
	flags, err := parseFlags(flag.CommandLine, os.Args[1:])
	if err != nil {
		slog.Error("failed to parse flags", "error", err)
		os.Exit(1)
	}

	// Load config.
	cfg, err := config.Load(flags.ConfigPath)
	if err != nil {
		slog.Error("failed to load config", "error", err)
		os.Exit(1)
	}

	// Set up structured logging.
	logger := setupLogging(cfg.Log.Level)

	slog.Info("starting drawbar", "version", version.Full())

	if err := cfg.Validate(); err != nil {
		slog.Error("config validation failed", "error", err)
		os.Exit(1)
	}

	// Parse labels.
	parsedLabels, err := parseLabels(cfg.Runner.Labels)
	if err != nil {
		slog.Error("invalid label", "error", err)
		os.Exit(1)
	}
	slog.Info("labels configured", "labels", parsedLabels.Strings())

	// Create k8s client.
	k8sClient, restConfig, k8sNamespace, err := k8s.NewClient(flags.Kubeconfig, flags.SecretNamespace)
	if err != nil {
		slog.Error("failed to create k8s client", "error", err)
		os.Exit(1)
	}

	jobNS := resolveNamespace(flags.JobNamespace, k8sNamespace)
	buildkitNS := resolveNamespace(flags.BuildKitJobNamespace, jobNS)
	store := createStore(flags.CredentialFile, k8sClient, k8sNamespace, flags.SecretName)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	if err := run(ctx, cfg, runDeps{
		k8sClient:  k8sClient,
		restConfig: restConfig,
		store:      store,
		labels:     parsedLabels,
		namespace:  jobNS,
		namespaces: jobNamespaces{Default: jobNS, BuildKit: buildkitNS, Legacy: flags.LegacyJobNamespaces},
		logger:     logger,
	}); err != nil {
		slog.Error("fatal error", "error", err)
		os.Exit(1)
	}
}

// runDeps holds pre-built dependencies that main() creates but run() consumes.
type runDeps struct {
	k8sClient  kubernetes.Interface
	restConfig *rest.Config
	store      server.CredentialStore
	labels     labels.Labels
	namespace  string
	// namespaces, when its Default is set, overrides namespace with the
	// full layout (BuildKit and legacy namespaces).
	namespaces jobNamespaces
	logger     *slog.Logger
	watchCfg   k8s.WatchConfig // optional; zero value uses defaults
}

// run is the core controller loop, testable without flag parsing or signal setup.
func run(ctx context.Context, cfg *config.Config, deps runDeps) error {
	// The cache server runs in its own container (cmd/cache), apart from
	// the runner credentials and this pod's Kubernetes token (#17); the
	// controller only signs each job's cache token. The key comes first,
	// before registration: the cache container waits for it to start.
	// A nil *cache.Issuer in the interface would read as "cache on".
	var cacheIssuer cacheRegistrar
	if cfg.Cache.Enabled {
		iss, err := newCacheIssuer(cfg.Cache, cfg.Runner.Timeout)
		if err != nil {
			return fmt.Errorf("setting up cache tokens: %w", err)
		}
		cacheIssuer = iss
	}

	nss := deps.namespaces
	if nss.Default == "" {
		nss = jobNamespaces{Default: deps.namespace}
	}

	// Register or reconnect.
	serverClient, err := server.EnsureRegistered(ctx, server.RegisterConfig{
		Endpoint:          cfg.Server.URL,
		Insecure:          cfg.Server.Insecure,
		RegistrationToken: cfg.Server.RegistrationToken,
		Name:              cfg.Runner.Name,
		Labels:            deps.labels.Names(),
		Version:           version.Full(),
		FetchInterval:     cfg.Runner.FetchInterval,
		HTTPTimeout:       cfg.Runner.FetchTimeout,
		Store:             deps.store,
	})
	if err != nil {
		return fmt.Errorf("registration failed: %w", err)
	}

	// Set up action repo cache.
	actionCache := actions.NewActionCache(cfg.Cache.Dir)
	actionCache.SetPolicy(actionPolicy(cfg))
	slog.Info("action source policy",
		"allowed_hosts", cfg.Runner.ActionsAllowedHosts,
		"require_sha", cfg.Runner.ActionsRequireSHA,
		"refresh_interval", cfg.Runner.ActionsRefreshInterval)

	// The tasks this controller is running: a cache PVC of any other task
	// has leaked (#40).
	runningTasks := newTaskSet()

	// Set up snapshot manager if enabled.
	var snapMgr *snapshot.Manager
	if cfg.Snapshot.Enabled && deps.restConfig != nil {
		snapClient, err := snapshotclient.NewForConfig(deps.restConfig)
		if err != nil {
			return fmt.Errorf("creating snapshot client: %w", err)
		}
		snapMgr = &snapshot.Manager{
			K8sClient:      deps.k8sClient,
			SnapshotClient: snapClient,
			Namespace:      nss.Default,
			SnapshotClass:  cfg.Snapshot.Class,
			StorageClass:   cfg.Snapshot.StorageClass,
			PVCSize:        cfg.Snapshot.Size,
			RetentionDays:  cfg.Snapshot.RetentionDays,
		}
		slog.Info("ZFS snapshot cache enabled",
			"class", cfg.Snapshot.Class,
			"storage_class", cfg.Snapshot.StorageClass,
			"size", cfg.Snapshot.Size,
			"retention_days", cfg.Snapshot.RetentionDays,
		)

		// Start GC goroutine: expired snapshots, and leaked cache PVCs (#40).
		go func() {
			ticker := time.NewTicker(1 * time.Hour)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					// Legacy namespaces too: their snapshots age out
					// by the same retention once no job writes there.
					for _, ns := range nss.all() {
						deleted, err := snapMgr.InNamespace(ns).GarbageCollect(ctx)
						if err != nil {
							slog.Warn("snapshot GC error", "namespace", ns, "error", err)
						} else if deleted > 0 {
							slog.Info("snapshot GC completed", "namespace", ns, "deleted", deleted)
						}
						reapCachePVCs(ctx, deps.k8sClient, ns, runningTasks)
					}
				}
			}
		}()
	}

	// Shared counter for active jobs (exposed via /metrics/active-jobs for KEDA).
	var activeJobs atomic.Int64

	// Validated at startup, so this cannot fail here.
	runnerResources, err := cfg.Runner.JobResources.Requirements()
	if err != nil {
		return fmt.Errorf("building job resources: %w", err)
	}
	serviceResources, err := cfg.Runner.ServiceResources.Requirements()
	if err != nil {
		return fmt.Errorf("building service resources: %w", err)
	}
	if len(runnerResources.Limits) > 0 {
		slog.Info("job pods capped", "cpu", cfg.Runner.JobResources.CPU, "memory", cfg.Runner.JobResources.Memory,
			"ephemeral_storage", cfg.Runner.JobResources.EphemeralStorage)
	}
	slog.Info("job pod seccomp profile", "profile", cfg.Runner.SeccompProfile)
	for _, s := range cfg.Runner.JobSecrets {
		slog.Info("job secret configured", "name", s.Name, "mount_path", s.MountPath, "repos", s.Repos,
			"refs", s.Refs, "events", s.Events, "allow_forks", s.AllowForks)
		if s.MountPath == "" {
			slog.Warn("job secret is injected as environment variables, which child processes inherit; prefer mount_path", "name", s.Name)
		}
	}
	if len(cfg.Runner.JobSecrets) == 0 {
		slog.Info("no job secrets configured")
	}
	if cfg.Runner.JobServiceAccount != "" {
		slog.Info("job pod service account", "name", cfg.Runner.JobServiceAccount)
	} else {
		slog.Warn("job pods use the namespace's default service account and inherit its image pull secrets; set runner.job_service_account")
	}
	if len(serviceResources.Limits) > 0 {
		slog.Info("job services capped", "cpu", cfg.Runner.ServiceResources.CPU, "memory", cfg.Runner.ServiceResources.Memory,
			"ephemeral_storage", cfg.Runner.ServiceResources.EphemeralStorage)
	}

	// Create task handler.
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:        deps.k8sClient,
		ServerClient:     serverClient,
		Labels:           deps.labels,
		Namespace:        nss.Default,
		Timeout:          cfg.Runner.Timeout,
		GitCloneURL:      cfg.Runner.GitCloneURL,
		ActionsURL:       cfg.Runner.ActionsURL,
		ControllerImage:  cfg.Runner.ControllerImage,
		CacheHandler:     cacheIssuer,
		JobSecrets:       cfg.Runner.JobSecrets,
		ActionCache:      actionCache,
		WatchConfig:      watchConfig(deps.watchCfg, cfg.Runner),
		SnapshotManager:  snapMgr,
		ActiveJobs:       &activeJobs,
		AptProxyURL:      cfg.Runner.AptProxyURL,
		RunnerResources:  runnerResources,
		ServiceResources: serviceResources,
		SeccompProfile:   corev1.SeccompProfileType(cfg.Runner.SeccompProfile),

		JobServiceAccount: cfg.Runner.JobServiceAccount,
		BuildKitNamespace: nss.BuildKit,
		RunningTasks:      runningTasks,
	})

	// Create poller.
	poller := server.NewPoller(
		serverClient,
		handler,
		int64(cfg.Runner.Capacity),
		cfg.Runner.FetchTimeout,
		cfg.Runner.Ephemeral,
		deps.logger,
	)

	// Clean up orphaned jobs, in every namespace jobs run or used to run
	// in: after a move, jobs a previous controller left in the old one are
	// orphans too.
	for _, ns := range nss.all() {
		cleanupOrphanedJobs(ctx, deps.k8sClient, ns, serverClient)
		if snapMgr != nil {
			reapCachePVCs(ctx, deps.k8sClient, ns, runningTasks)
		}
	}

	// Start health server. Liveness reflects poll-loop liveness so kubelet
	// can restart the pod if Run() wedges (see bug 007).
	var registered atomic.Bool
	registered.Store(true)
	pollStaleness := pollStalenessThreshold(cfg.Runner.FetchInterval)
	successFetchStaleness := successFetchStalenessThreshold(cfg.Runner.FetchInterval)
	go startHealthServer(
		&registered, &activeJobs, int64(cfg.Runner.Capacity),
		poller.LastPollAt, poller.LastSuccessfulFetchAt,
		poller.InFlight, poller.InBackoff,
		pollStaleness, successFetchStaleness,
	)

	slog.Info("runner is online, polling for tasks",
		"job_namespace", nss.Default,
		"buildkit_job_namespace", nss.BuildKit,
		"legacy_job_namespaces", nss.Legacy,
		"poll_staleness_threshold", pollStaleness,
		"success_fetch_staleness_threshold", successFetchStaleness,
		"shutdown_timeout", cfg.Runner.ShutdownTimeout,
	)
	poller.Run(ctx)
	slog.Info("poller stopped, draining in-flight tasks", "timeout", cfg.Runner.ShutdownTimeout)
	shutCtx, cancel := context.WithTimeout(context.Background(), cfg.Runner.ShutdownTimeout)
	defer cancel()
	if err := poller.Shutdown(shutCtx); err != nil {
		slog.Warn("shutdown drain ended early", "error", err)
	}
	slog.Info("runner shut down")
	return nil
}

func setupLogging(level string) *slog.Logger {
	var logLevel slog.Level
	switch level {
	case "debug":
		logLevel = slog.LevelDebug
	case "warn":
		logLevel = slog.LevelWarn
	case "error":
		logLevel = slog.LevelError
	default:
		logLevel = slog.LevelInfo
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
	slog.SetDefault(logger)
	return logger
}

func parseLabels(rawLabels []string) (labels.Labels, error) {
	var parsed labels.Labels
	for _, l := range rawLabels {
		label, err := labels.Parse(l)
		if err != nil {
			return nil, fmt.Errorf("invalid label %q: %w", l, err)
		}
		parsed = append(parsed, label)
	}
	return parsed, nil
}

// taskProber asks the forge where a task stands: UpdateTask with an
// unspecified result and no steps changes nothing on Gitea or Forgejo, and
// the reply carries the task's result (unspecified while it runs).
type taskProber interface {
	UpdateTask(context.Context, *connect.Request[runnerv1.UpdateTaskRequest]) (*connect.Response[runnerv1.UpdateTaskResponse], error)
}

// cleanupOrphanedJobs sweeps Jobs left over from a previous controller
// process that died mid-task (controller restart while a task was running).
// Jobs are matched by managed-by label; each unfinished orphan is deleted,
// along with any snapshot-cache PVC tagged with the same drawbar.dev/task-id —
// without the PVC sweep, every controller restart-during-task leaks one PVC.
// Unfinished means no Complete or Failed condition, whether or not a pod is
// active: a pod blocked by quota or stuck before it starts holds its Job
// open too. No controller watches an orphan any more, so it goes whatever
// the forge says of its task; forge (optional) is asked only so the log
// says whether the task was cancelled or done there, or is left running
// until the forge's zombie-task cleanup (#30).
func cleanupOrphanedJobs(ctx context.Context, client kubernetes.Interface, namespace string, forge taskProber) {
	jobs, err := client.BatchV1().Jobs(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/managed-by=drawbar",
	})
	if err != nil {
		slog.Warn("failed to list orphaned jobs", "error", err)
		return
	}

	propagation := metav1.DeletePropagationBackground
	for _, job := range jobs.Items {
		if jobFinished(&job) {
			continue
		}
		taskID := job.Labels["drawbar.dev/task-id"]
		slog.Info("cleaning up orphaned job", "job", job.Name, "namespace", namespace,
			"task_id", taskID, "forge_result", probeTaskResult(ctx, forge, taskID))
		if err := client.BatchV1().Jobs(namespace).Delete(ctx, job.Name, metav1.DeleteOptions{
			PropagationPolicy: &propagation,
		}); err != nil {
			slog.Warn("failed to delete orphaned job", "job", job.Name, "error", err)
		}
		if taskID == "" {
			continue
		}
		cleanupOrphanedCachePVCs(ctx, client, namespace, taskID)
	}
}

// jobFinished reports whether a Job has reached a terminal condition.
func jobFinished(job *batchv1.Job) bool {
	for _, c := range job.Status.Conditions {
		if (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// probeTaskResult returns the forge's result for a task ("RESULT_CANCELLED",
// "RESULT_UNSPECIFIED" while it runs), or why it couldn't tell.
func probeTaskResult(ctx context.Context, forge taskProber, taskID string) string {
	if forge == nil || taskID == "" {
		return "unknown"
	}
	id, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil {
		return "unknown"
	}
	resp, err := forge.UpdateTask(ctx, connect.NewRequest(&runnerv1.UpdateTaskRequest{
		State: &runnerv1.TaskState{Id: id},
	}))
	if err != nil {
		return "unknown: " + err.Error()
	}
	return resp.Msg.GetState().GetResult().String()
}

// cleanupOrphanedCachePVCs deletes any PVC tagged with the given task-id.
// Called for each orphaned Job so the snapshot-cache PVC bound to that job
// (cache-<taskID>, see makeTaskHandler) does not survive a controller
// restart and accumulate over time.
//
// The Job above is deleted with DeletePropagationBackground, so the pod is
// reaped asynchronously. The PVC delete request lands while the pod still
// mounts the PVC, leaving the PVC in Terminating until the
// kubernetes.io/pvc-protection finalizer clears once the pod stops mounting
// it — at which point the queued PVC delete proceeds. We don't block
// waiting for that here.
func cleanupOrphanedCachePVCs(ctx context.Context, client kubernetes.Interface, namespace, taskID string) {
	selector := fmt.Sprintf("app.kubernetes.io/managed-by=drawbar,drawbar.dev/task-id=%s", taskID)
	pvcs, err := client.CoreV1().PersistentVolumeClaims(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector,
	})
	if err != nil {
		slog.Warn("failed to list orphaned cache PVCs", "task_id", taskID, "error", err)
		return
	}
	for _, pvc := range pvcs.Items {
		slog.Info("cleaning up orphaned cache PVC", "pvc", pvc.Name, "task_id", taskID)
		if err := client.CoreV1().PersistentVolumeClaims(namespace).Delete(ctx, pvc.Name, metav1.DeleteOptions{}); err != nil {
			slog.Warn("failed to delete orphaned cache PVC", "pvc", pvc.Name, "task_id", taskID, "error", err)
		}
	}
}

func startHealthServer(
	registered *atomic.Bool,
	activeJobs *atomic.Int64,
	capacity int64,
	lastPoll func() time.Time,
	lastSuccessfulFetch func() time.Time,
	inFlight func() int64,
	inBackoff func() bool,
	pollStaleness time.Duration,
	successFetchStaleness time.Duration,
) {
	mux := newHealthMux(
		healthzHandler(
			lastPoll, lastSuccessfulFetch,
			inFlight, inBackoff,
			pollStaleness, successFetchStaleness, capacity,
			dumpGoroutinesToStderr,
		),
		readyzHandler(registered),
		metricsHandler(activeJobs, capacity),
	)
	go startPprofServer()
	slog.Info("health server listening", "addr", healthAddr)
	if err := http.ListenAndServe(healthAddr, mux); err != nil {
		slog.Error("health server error", "error", err)
	}
}

const (
	// healthAddr listens on every interface: kubelet probes come from the
	// node, not from inside the pod.
	healthAddr = ":8081"
	// pprofAddr is loopback-only. Job pods share the controller's pod
	// network and could otherwise pull stack traces and profiles, or burn
	// its CPU with expensive ones (#1). Reach it with
	// `kubectl port-forward <pod> 6060` (port-forward connects inside the
	// pod's network namespace, so loopback works).
	pprofAddr = "127.0.0.1:6060"
)

// newHealthMux serves the probe and metrics endpoints. It deliberately
// carries no /debug/pprof/: see pprofAddr.
func newHealthMux(healthz, readyz, metrics http.HandlerFunc) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz)
	mux.HandleFunc("/readyz", readyz)
	mux.HandleFunc("/metrics/active-jobs", metrics)
	return mux
}

// newPprofMux mounts net/http/pprof on its own mux rather than serving
// http.DefaultServeMux, which the package's init also registers on.
func newPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return mux
}

func startPprofServer() {
	slog.Info("pprof server listening", "addr", pprofAddr)
	if err := http.ListenAndServe(pprofAddr, newPprofMux()); err != nil {
		slog.Error("pprof server error", "error", err)
	}
}

// healthzHandler returns OK while the poll loop is making progress and 503
// once either heartbeat is too stale:
//
//   - lastPoll catches "ticker dead" (the poll goroutine is not running). The
//     zero value is treated as "starting up" and is always OK. The check is
//     suppressed while inFlight() > 0 (the loop is legitimately blocked on
//     capacity acquisition while a handler runs — bug 013) or while
//     inBackoff() is true (the loop is sleeping inside waitBackoff and will
//     resume when the timer fires — bug 015).
//   - lastSuccessfulFetch catches "transport dead but goroutine alive" — RPCs
//     are returning errors but no real server response in a long time
//     (h2 conn half-dead, server-side throttling, ...). The zero value is
//     ignored on purpose: if the server has been down since the runner
//     started, /readyz handles that — /healthz should not page. The check is
//     suppressed when inFlight() == capacity: every slot is held, so the
//     poller is structurally unable to issue a new FetchTask and
//     lastSuccessfulFetch cannot advance through no fault of the transport
//     (bug 014). Below capacity (one slot free) the check is live again.
//
// onWedge fires exactly once across the lifetime of the handler the first
// time either condition trips, so callers can capture diagnostics (a goroutine
// dump) before the kubelet restarts the pod and destroys the evidence.
// The kind parameter identifies which check tripped ("poll loop" or
// "successful fetch").
func healthzHandler(
	lastPoll func() time.Time,
	lastSuccessfulFetch func() time.Time,
	inFlight func() int64,
	inBackoff func() bool,
	pollStaleness time.Duration,
	successFetchStaleness time.Duration,
	capacity int64,
	onWedge func(kind string, since, threshold time.Duration),
) http.HandlerFunc {
	var dumpOnce sync.Once
	return func(w http.ResponseWriter, _ *http.Request) {
		// Poll-staleness: only meaningful when the loop is neither holding a
		// slot for an in-flight handler nor sleeping inside waitBackoff.
		if inFlight() == 0 && !inBackoff() {
			if t := lastPoll(); !t.IsZero() {
				if since := time.Since(t); since > pollStaleness {
					if onWedge != nil {
						dumpOnce.Do(func() { onWedge("poll loop", since, pollStaleness) })
					}
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprintf(w, "poll loop stale: last poll %s ago (threshold %s)", since, pollStaleness)
					return
				}
			}
		}
		// Successful-fetch: only meaningful when at least one slot is free for
		// the poller to actually attempt a new FetchTask. At inFlight ==
		// capacity, the loop is blocked on the semaphore and the heartbeat
		// cannot advance through any path that "transport health" would help.
		if inFlight() < capacity {
			if t := lastSuccessfulFetch(); !t.IsZero() {
				if since := time.Since(t); since > successFetchStaleness {
					if onWedge != nil {
						dumpOnce.Do(func() { onWedge("successful fetch", since, successFetchStaleness) })
					}
					w.WriteHeader(http.StatusServiceUnavailable)
					fmt.Fprintf(w, "successful fetch stale: last successful fetch %s ago (threshold %s)", since, successFetchStaleness)
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	}
}

// dumpGoroutinesToStderr writes a loud header plus a full goroutine stack
// dump to stderr. Called once when /healthz first detects a wedged poll loop
// or transport (see bug 007 / 010). Stderr is separate from the JSON log
// stream so the dump is readable as-is via `kubectl logs --previous`.
//
// kind describes which staleness check tripped — "poll loop" or "successful fetch".
func dumpGoroutinesToStderr(kind string, since, threshold time.Duration) {
	slog.Error(strings.ToUpper(kind)+" WEDGED — dumping goroutines to stderr",
		"kind", kind,
		"since", since,
		"threshold", threshold,
	)
	buf := make([]byte, 1<<20) // 1 MiB; truncates if more
	n := runtime.Stack(buf, true)
	fmt.Fprintf(os.Stderr,
		"\n=== %s WEDGED (last contact %s ago, threshold %s) ===\n%s\n=== END GOROUTINE DUMP ===\n",
		strings.ToUpper(kind), since, threshold, buf[:n],
	)
}

// pollStalenessThreshold returns how long the poller is allowed to stay
// silent before /healthz starts failing. At least 30s so transient stalls
// don't trip the probe; otherwise 10× the configured fetch interval.
func pollStalenessThreshold(fetchInterval time.Duration) time.Duration {
	const floor = 30 * time.Second
	t := fetchInterval * 10
	if t < floor {
		return floor
	}
	return t
}

// successFetchStalenessThreshold returns how long the poller is allowed to
// go without a real server response before /healthz starts failing. Slower
// than pollStalenessThreshold because brief server outages are normal — we
// only want to restart the pod when the transport itself is wedged. At
// least 2 minutes; otherwise 10× the configured fetch interval.
func successFetchStalenessThreshold(fetchInterval time.Duration) time.Duration {
	const floor = 2 * time.Minute
	t := fetchInterval * 10
	if t < floor {
		return floor
	}
	return t
}

func metricsHandler(activeJobs *atomic.Int64, capacity int64) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"active":%d,"capacity":%d}`, activeJobs.Load(), capacity)
	}
}

func readyzHandler(registered *atomic.Bool) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if registered.Load() {
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("ok"))
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte("not ready"))
		}
	}
}

// cacheTokenSlack is how long a job's cache token outlives the job's
// deadline (runner.timeout), for the release at task end to arrive first.
const cacheTokenSlack = 10 * time.Minute

// newCacheIssuer sets up signing of job cache tokens: it creates the
// shared key and the revocation directory in cfg.AuthDir (or reuses them,
// after a controller restart), for the cache container to read. Tokens
// reach the cache at its Service and live until the job's deadline.
func newCacheIssuer(cfg config.CacheConfig, jobTimeout time.Duration) (*cache.Issuer, error) {
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating cache dir %s: %w", cfg.Dir, err)
	}
	if err := os.MkdirAll(cfg.RevokeDir(), 0o755); err != nil {
		return nil, fmt.Errorf("creating cache token revocation dir: %w", err)
	}
	key, err := cache.LoadOrCreateKey(cfg.KeyFile())
	if err != nil {
		return nil, err
	}
	host := cfg.ServiceName
	if host == "" {
		slog.Warn("cache.service_name is not set; jobs will reach the cache at this pod's IP, which changes on every restart")
		ip := common.GetOutboundIP()
		if ip == nil {
			return nil, fmt.Errorf("unable to determine outbound IP address for the cache URL")
		}
		host = ip.String()
	}
	baseURL := "http://" + net.JoinHostPort(host, strconv.Itoa(int(cfg.Port)))
	slog.Info("cache tokens issued for the cache container", "url", baseURL, "auth_dir", cfg.AuthDir)
	return cache.NewIssuer(key, baseURL, jobTimeout+cacheTokenSlack, cfg.RevokeDir()), nil
}

// actionPolicy is the action source policy from the config. The forge's
// own hosts (server.url, runner.git_clone_url) are the only ones a job's
// token is sent to when fetching an action.
func actionPolicy(cfg *config.Config) actions.Policy {
	p := actions.Policy{
		AllowedHosts: cfg.Runner.ActionsAllowedHosts,
		RequireSHA:   cfg.Runner.ActionsRequireSHA,
		RefreshAfter: cfg.Runner.ActionsRefreshInterval,
	}
	for _, raw := range []string{cfg.Server.URL, cfg.Runner.GitCloneURL} {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			p.TokenHosts = append(p.TokenHosts, u.Host)
		}
	}
	return p
}

// cacheScope derives a job's artifact-cache scope from its task context: it
// writes under its own repository and ref, and restores from that ref, then
// the PR base branch, then the repository's default branch.
func cacheScope(taskCtx map[string]*structpb.Value) cache.Scope {
	defaultBranch := ""
	if ev := taskCtx["event"].GetStructValue(); ev != nil {
		defaultBranch = ev.GetFields()["repository"].GetStructValue().GetFields()["default_branch"].GetStringValue()
	}
	return cache.NewScope(
		taskCtx["repository"].GetStringValue(),
		taskCtx["ref"].GetStringValue(),
		taskCtx["base_ref"].GetStringValue(),
		defaultBranch,
	)
}

// logResolvedActions writes, at the top of the job's log, the source and
// commit each action resolved to: tags and branches move, so the log is the
// record of what code the job ran (#9).
func logResolvedActions(rep *reporter.Reporter, metas []*actions.ActionMeta) {
	seen := map[string]bool{}
	for _, m := range metas {
		if m == nil || m.Magic || m.Commit == "" || seen[m.Dir] {
			continue
		}
		seen[m.Dir] = true
		rep.AddLog(fmt.Sprintf("Action %s: %s at commit %s", m.Ref.String(), m.Source, m.Commit))
	}
}

// cacheRegistrar admits a job to the artifact cache: cache.Issuer, or an
// in-process cache.Handler in tests.
type cacheRegistrar interface {
	RegisterJob(scope cache.Scope, actionDirs ...string) (string, func())
}

// TaskHandlerConfig holds all dependencies for the task handler.
type TaskHandlerConfig struct {
	K8sClient       kubernetes.Interface
	ServerClient    *server.Client
	Labels          labels.Labels
	Namespace       string
	Timeout         time.Duration
	GitCloneURL     string
	ActionsURL      string
	ControllerImage string
	CacheHandler    cacheRegistrar
	JobSecrets      []config.JobSecret
	ActionCache     *actions.ActionCache
	WatchConfig     k8s.WatchConfig             // optional; zero value uses defaults
	SnapshotManager *snapshot.Manager           // optional; nil = no ZFS snapshot cache
	ActiveJobs      *atomic.Int64               // shared counter for metrics endpoint
	AptProxyURL     string                      // injected as http_proxy/HTTP_PROXY into job pods
	RunnerResources corev1.ResourceRequirements // limits for each job's runner container
	// ServiceResources caps each job's service sidecars.
	ServiceResources corev1.ResourceRequirements
	// SeccompProfile is each job pod's seccomp profile type (empty =
	// RuntimeDefault).
	SeccompProfile corev1.SeccompProfileType
	// JobServiceAccount is each job pod's ServiceAccount (empty = the
	// namespace default).
	JobServiceAccount string
	// BuildKitNamespace is where jobs with a moby/buildkit service run
	// (empty = Namespace). BuildKit needs Unconfined seccomp, which Pod
	// Security baseline rejects, so the namespace for everything else can
	// enforce baseline (#18).
	BuildKitNamespace string
	// RunningTasks, when set, tracks the tasks this controller is running,
	// so a cache PVC whose task isn't among them can be reaped (#40).
	RunningTasks *taskSet
}

// makeTaskHandler returns a TaskHandler that executes workflow jobs as k8s Jobs.
func makeTaskHandler(cfg TaskHandlerConfig) server.TaskHandler {
	return func(ctx context.Context, task *runnerv1.Task) {
		if cfg.ActiveJobs != nil {
			cfg.ActiveJobs.Add(1)
			defer cfg.ActiveJobs.Add(-1)
		}
		if cfg.RunningTasks != nil {
			cfg.RunningTasks.add(task.GetId())
			defer cfg.RunningTasks.remove(task.GetId())
		}
		slog.Info("executing task", "id", task.GetId())

		// Parse workflow.
		parsed, err := workflow.ParseTask(task)
		if err != nil {
			slog.Error("failed to parse workflow", "task_id", task.GetId(), "error", err)
			reportFailure(ctx, cfg.ServerClient, task, fmt.Sprintf("Failed to parse workflow: %v", err))
			return
		}

		slog.Info("parsed workflow",
			"task_id", task.GetId(),
			"job_id", parsed.JobID,
			"steps", len(parsed.Steps),
			"runs_on", parsed.RunsOn,
		)

		// The controller evaluates expressions only for what it reads
		// itself: the job's container: and services: (#26) and the
		// snapshot cache's key and paths. Steps' scripts, env:, with: and
		// if: are evaluated by the entrypoint as each step runs (#21).
		evalCtx := buildEvalContext(task, parsed)
		eval := expressions.NewEvaluator(evalCtx.BuildEvalEnv())

		// container: and services: are interpolated and mapped onto the
		// pod before anything else is done for the job, so a bad
		// expression or a refused option fails it before any Job or PVC
		// exists (#26, #27).
		var setup containerSetup
		container, err := interpolateJobContainer(parsed.Container, eval, cfg.RunnerResources, &setup)
		if err != nil {
			slog.Error("failed to set up the job's container", "task_id", task.GetId(), "error", err)
			reportFailure(ctx, cfg.ServerClient, task, fmt.Sprintf("Failed to set up the job container: %v", err))
			return
		}
		services, err := convertServices(parsed.Services, eval, cfg.ServiceResources, &setup)
		if err != nil {
			slog.Error("failed to set up the job's services", "task_id", task.GetId(), "error", err)
			reportFailure(ctx, cfg.ServerClient, task, fmt.Sprintf("Failed to set up the job's services: %v", err))
			return
		}
		runner := jobContainer{Resources: cfg.RunnerResources}
		if container != nil {
			runner = *container
		}

		image, imageFromWorkflow := resolveJobImage(cfg.Labels, parsed.RunsOn, runner.Image)
		slog.Info("resolved image", "image", image, "from_workflow", imageFromWorkflow)

		// Task context fields (used for action URL resolution, cache, etc.)
		taskCtx := task.GetContext().GetFields()
		var actionsToClone []*actions.ActionMeta

		// Resolve actions URL and token for action loading.
		resolvedActionsURL := cfg.ActionsURL
		if resolvedActionsURL == "" {
			resolvedActionsURL = taskCtx["gitea_default_actions_url"].GetStringValue()
		}
		if resolvedActionsURL == "" {
			resolvedActionsURL = "https://github.com"
		}
		actionToken := taskCtx["token"].GetStringValue()
		ectx := actions.NewExpandCtx(cfg.ActionCache, resolvedActionsURL, actionToken)

		// Build step specs — all steps are included, with raw if: expressions.
		load := func(ref *actions.ActionRef) (*actions.ActionMeta, error) {
			return cfg.ActionCache.LoadAction(ref, resolvedActionsURL, actionToken)
		}
		workflowSteps, fetched, err := expandWorkflowSteps(parsed.Steps, parsed.RunDefaults, load, ectx)
		if err != nil {
			slog.Error("failed to expand steps", "task_id", task.GetId(), "error", err)
			reportFailure(ctx, cfg.ServerClient, task, "Failed "+err.Error())
			return
		}
		actionsToClone = append(actionsToClone, fetched...)

		// Pre specs run first and post specs last, and each spec carries the
		// Gitea step it reports against: Gitea sees only the workflow's steps.
		steps := orderStepPhases(workflowSteps)
		if len(steps) == 0 {
			slog.Warn("no executable steps", "task_id", task.GetId())
			reportFailure(ctx, cfg.ServerClient, task, "No executable steps found")
			return
		}

		// Create reporter with secret masking.
		rep := reporter.New(cfg.ServerClient, task.GetId(), len(workflowSteps), 1*time.Second)
		rep.SetSecrets(collectSecrets(task))
		for _, v := range setup.masks {
			rep.AddSecret(v)
		}
		rep.RunDaemon(ctx)
		// A run or job cancelled on the forge comes back in the reply to
		// the reporter's next UpdateTask; it ends the watch, and the Job
		// is deleted below (#30).
		watchCtx, stopWatch := context.WithCancel(ctx)
		defer stopWatch()
		go func() {
			select {
			case <-rep.Cancelled():
				stopWatch()
			case <-watchCtx.Done():
			}
		}()
		logResolvedActions(rep, actionsToClone)
		// Whatever of container: and services: drawbar doesn't map is said
		// in the job log, never dropped silently (#27).
		for _, w := range setup.warnings {
			rep.AddLog("Warning: " + w)
		}

		// Build k8s Job.
		runID := ""
		if task.GetContext() != nil {
			runID = task.GetContext().GetFields()["run_id"].GetStringValue()
		}

		var timeoutSecs int64
		if cfg.Timeout > 0 {
			timeoutSecs = int64(cfg.Timeout.Seconds())
		}

		if len(services) > 0 {
			slog.Info("configured services", "count", len(services))
		}

		// Where this job runs: a BuildKit job goes to its own namespace,
		// everything else to the one that can enforce Pod Security
		// baseline (#18). The job's secrets, snapshots and cache PVC live
		// there with it.
		ns := jobNamespaces{Default: cfg.Namespace, BuildKit: cfg.BuildKitNamespace}.forServices(services)
		snapMgr := cfg.SnapshotManager
		if snapMgr != nil {
			snapMgr = snapMgr.InNamespace(ns)
		}

		// Build base env (shared across all steps via manifest).
		baseEnv := make(map[string]string)

		// The job container's env (container.env, options' --env) is set
		// for every step, below the job's env:, as on GitHub. It travels
		// in the manifest Secret, never the pod spec (#27).
		for k, v := range runner.Env {
			baseEnv[k] = v
		}

		// Propagate job-level env: vars so they are available as real
		// environment variables in every step (not just for expression interpolation).
		for k, v := range parsed.Env {
			baseEnv[k] = v
		}

		// Debug mode (#39): RUNNER_DEBUG=1 in every step, as on GitHub.
		debugEnabled := types.DebugEnabled(task.GetSecrets(), task.GetVars())
		if debugEnabled {
			baseEnv["RUNNER_DEBUG"] = "1"
		}

		// Inject a per-job cache URL if cache is enabled. The URL carries a
		// random token that scopes the job to its repo and ref and is revoked
		// when the task ends.
		// The same token lets the job's setup-shim download the action
		// sources resolved for it, and no others (#9).
		var actionFetches []types.ActionFetch
		if cfg.CacheHandler != nil {
			var actionDirs []string
			seen := map[string]bool{}
			for _, m := range actionsToClone {
				if m == nil || m.Dir == "" || m.Magic || seen[m.Dir] {
					continue
				}
				seen[m.Dir] = true
				actionDirs = append(actionDirs, m.Dir)
			}
			scope := cacheScope(taskCtx)
			cacheURL, releaseCache := cfg.CacheHandler.RegisterJob(scope, actionDirs...)
			defer releaseCache()
			rep.AddSecret(cacheURL)
			for _, dir := range actionDirs {
				actionFetches = append(actionFetches, types.ActionFetch{Dir: dir, URL: cache.ActionURL(cacheURL, dir)})
			}
			if scope.Repo != "" && scope.Ref != "" {
				baseEnv["ACTIONS_CACHE_URL"] = cacheURL
				slog.Info("cache URL injected", "repo", scope.Repo, "ref", scope.Ref)
			} else {
				slog.Warn("no repository or ref in task context; artifact cache disabled for this job", "task_id", task.GetId())
			}
			if runtimeToken := taskCtx["gitea_runtime_token"].GetStringValue(); runtimeToken != "" {
				baseEnv["ACTIONS_RUNTIME_TOKEN"] = runtimeToken
			}
		}

		// Apt-cacher-ng pass-through proxy. Only HTTP — apt-cacher-ng cannot
		// MITM TLS, so HTTPS stays direct.
		var serviceHosts []string
		for _, svc := range services {
			if svc.Hostname != "" {
				serviceHosts = append(serviceHosts, svc.Hostname)
			}
		}
		buildAptProxyEnv(baseEnv, cfg.AptProxyURL, serviceHosts)
		if cfg.AptProxyURL != "" {
			slog.Info("apt proxy injected", "url", cfg.AptProxyURL)
		}

		// Standard GITHUB_* env vars from task context. Actions like
		// upload-artifact and download-artifact depend on these to construct
		// API paths. Also used by user scripts via $GITHUB_REPOSITORY etc.
		buildGitHubEnv(baseEnv, taskCtx)

		// Artifact server URL (Forgejo handles artifacts server-side).
		buildArtifactEnv(baseEnv, taskCtx["server_url"].GetStringValue(), cfg.GitCloneURL)

		// Job secrets go only to the jobs their scope names (#11).
		secretScope := jobSecretScope(taskCtx)
		secretMounts, grantedSecrets, withheldSecrets := selectJobSecrets(cfg.JobSecrets, secretScope)
		if len(cfg.JobSecrets) > 0 {
			slog.Info("job secrets", "task_id", task.GetId(), "repo", secretScope.Repo, "ref", secretScope.Ref,
				"event", secretScope.Event, "fork", secretScope.Fork, "granted", grantedSecrets, "withheld", withheldSecrets)
		} else {
			slog.Debug("job secrets: none configured", "task_id", task.GetId())
		}
		// The job can print what it was given, so its values are masked like
		// the forge's secrets (#14). A secret the controller cannot read is
		// one it cannot mask: fail the job rather than run it unmasked.
		if err := maskJobSecrets(ctx, cfg.K8sClient, ns, secretMounts, rep); err != nil {
			slog.Error("failed to read job secrets for log masking", "task_id", task.GetId(), "error", err)
			rep.AddLog(fmt.Sprintf("Failed to read job secrets for log masking: %v", err))
			rep.Close(ctx, runnerv1.Result_RESULT_FAILURE)
			return
		}

		// ZFS snapshot cache: create PVC for cached paths (bind-mounted into /workspace).
		snapshotPVCName := ""
		var snapshotCacheKey string
		var snapshotPaths []string
		// Snapshots are scoped like the artifact cache: restore from the
		// job's own ref, then the PR base, then the default branch; write
		// only under the job's own ref, so a PR never feeds main (issue #3).
		snapScope := cacheScope(taskCtx)
		if snapMgr != nil {
			var restoreKeys []string
			var extractErr error
			snapshotCacheKey, snapshotPaths, restoreKeys, extractErr = extractCacheInfo(interpolateCacheInputs(steps, eval))
			if extractErr != nil {
				slog.Error("invalid cache path", "task_id", task.GetId(), "error", extractErr)
				reportFailure(ctx, cfg.ServerClient, task, fmt.Sprintf("Invalid cache path: %v", extractErr))
				return
			}
			if snapshotCacheKey != "" && len(snapshotPaths) > 0 && (snapScope.Repo == "" || snapScope.Ref == "") {
				slog.Warn("no repository or ref in task context; snapshot cache disabled for this job", "task_id", task.GetId())
			} else if snapshotCacheKey != "" && len(snapshotPaths) > 0 {
				pvcName := fmt.Sprintf("cache-%d", task.GetId())
				// A leaked cache PVC holds a quota slot this one may need (#40).
				if cfg.RunningTasks != nil {
					reapCachePVCs(ctx, cfg.K8sClient, ns, cfg.RunningTasks)
				}
				// A job that can't have its cache fails rather than run cold:
				// a cold run passed off as warm is worse than a red one (#40).
				snap, err := snapMgr.FindSnapshot(ctx, snapScope.Repo, snapScope.ReadRefs, snapshotCacheKey, restoreKeys)
				if err != nil {
					slog.Error("snapshot lookup failed", "task_id", task.GetId(), "error", err)
					rep.AddLog(fmt.Sprintf("drawbar: failed to look up the workspace cache: %v", err))
					rep.Close(ctx, runnerv1.Result_RESULT_FAILURE)
					return
				}
				// Tag the PVC with the task-id so the reaper can tell it from
				// a leaked one (bug 018 finding B, #40).
				taskIDLabel := snapshot.WithLabel("drawbar.dev/task-id", fmt.Sprintf("%d", task.GetId()))
				if snap != nil {
					_, err = snapMgr.CreatePVCFromSnapshot(ctx, snap, pvcName, taskIDLabel)
				} else {
					_, err = snapMgr.CreateEmptyPVC(ctx, pvcName, taskIDLabel)
				}
				if err != nil {
					slog.Error("failed to create snapshot cache PVC", "task_id", task.GetId(), "error", err)
					rep.AddLog(fmt.Sprintf("drawbar: failed to create the workspace cache volume: %v", err))
					rep.Close(ctx, runnerv1.Result_RESULT_FAILURE)
					return
				}
				snapshotPVCName = pvcName
				// However the handler returns, the PVC goes with it.
				defer func() {
					delCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					if err := snapMgr.DeletePVC(delCtx, pvcName); err != nil && !apierrors.IsNotFound(err) {
						slog.Warn("failed to delete cache PVC", "task_id", task.GetId(), "pvc", pvcName, "error", err)
					}
				}()
				slog.Info("snapshot cache PVC ready", "pvc", pvcName, "paths", snapshotPaths,
					"restored", snap != nil)
				if snap != nil {
					rep.AddLog(fmt.Sprintf("drawbar: workspace cache restored from snapshot %s (key %s)",
						snap.Name, snap.Annotations[snapshot.AnnotationKeyRaw]))
				} else {
					rep.AddLog(fmt.Sprintf("drawbar: no workspace snapshot matches key %s; starting with an empty cache", snapshotCacheKey))
				}
			}
		}

		jobCfg := k8s.JobConfig{
			TaskID:           task.GetId(),
			RunID:            runID,
			JobName:          parsed.JobID,
			Namespace:        ns,
			Image:            image,
			ControllerImage:  cfg.ControllerImage,
			Steps:            steps,
			BaseEnv:          baseEnv,
			Services:         services,
			Timeout:          timeoutSecs,
			Actions:          actionFetches,
			JobSecrets:       secretMounts,
			EvalContext:      evalCtx,
			SnapshotPVCName:  snapshotPVCName,
			SnapshotPaths:    snapshotPaths,
			RunnerResources:  runner.Resources,
			ServiceResources: cfg.ServiceResources,
			SeccompProfile:   cfg.SeccompProfile,
			RunnerUser:       runner.User,
			RunnerWorkingDir: runner.WorkingDir,
			RunnerMounts:     runner.Mounts,
			PullAuths:        setup.pullAuths,

			ImageFromWorkflow:  imageFromWorkflow,
			ServiceAccountName: cfg.JobServiceAccount,
		}
		k8sJob, err := k8s.BuildJob(jobCfg)
		if err != nil {
			slog.Error("failed to build k8s job", "error", err)
			rep.AddLog(fmt.Sprintf("Failed to build k8s job: %v", err))
			rep.Close(ctx, runnerv1.Result_RESULT_FAILURE)
			return
		}

		// The manifest (secrets, tokens) goes in its own Secret, not the pod spec.
		manifestSecret, err := k8s.BuildManifestSecret(jobCfg)
		if err != nil {
			slog.Error("failed to build manifest secret", "error", err)
			rep.AddLog(fmt.Sprintf("Failed to build k8s job: %v", err))
			rep.Close(ctx, runnerv1.Result_RESULT_FAILURE)
			return
		}

		// The job's credentials: go in their own pull Secrets (#27).
		pullSecrets, err := k8s.BuildPullSecrets(jobCfg)
		if err != nil {
			slog.Error("failed to build pull secrets", "error", err)
			rep.AddLog(fmt.Sprintf("Failed to build k8s job: %v", err))
			rep.Close(ctx, runnerv1.Result_RESULT_FAILURE)
			return
		}

		// Create the Job, its pull Secrets and its manifest Secret.
		created, err := k8s.CreateJob(ctx, cfg.K8sClient, k8sJob, append(pullSecrets, manifestSecret)...)
		if err != nil {
			slog.Error("failed to create k8s job", "error", err)
			rep.AddLog(fmt.Sprintf("Failed to create k8s job: %v", err))
			rep.Close(ctx, runnerv1.Result_RESULT_FAILURE)
			return
		}

		slog.Info("created k8s job", "job", created.Name, "namespace", ns)

		// Watch and stream.
		watchCfg := cfg.WatchConfig
		if watchCfg.PollInterval == 0 {
			watchCfg = k8s.DefaultWatchConfig()
		}
		watchCfg.CommandProc = reporter.NewCommandProcessor(rep, debugEnabled)
		result, watchErr := k8s.WatchJob(watchCtx, cfg.K8sClient, ns, created.Name, rep, watchCfg)
		if watchErr != nil && !cancelledOnForge(rep) {
			// The error can carry a failing container's last log lines
			// (formatPodFailure): mask it for the controller log too (#14).
			slog.Error("job watch error", "task_id", task.GetId(), "error", rep.Mask(watchErr.Error()))
			rep.AddLog(fmt.Sprintf("Job execution error: %v", watchErr))
			result = runnerv1.Result_RESULT_FAILURE
		}

		// If the handler ctx was cancelled, this is the controller's shutdown
		// drain timing out. The handler ctx (and every derivative) is dead, so
		// the final UpdateTask and Job delete need a fresh Background-rooted
		// context. The 5s budget matches the chart's terminationGracePeriodSeconds
		// buffer (shutdown_timeout + 5s).
		if ctx.Err() != nil {
			runShutdownRecovery(cfg.K8sClient, snapMgr, ns, task.GetId(), created.Name, rep, snapshotPVCName)
			slog.Info("task completed", "task_id", task.GetId(), "result", runnerv1.Result_RESULT_FAILURE, "reason", "shutdown")
			return
		}

		if cancelledOnForge(rep) {
			stopCancelledTask(ctx, cfg.K8sClient, snapMgr, ns, task.GetId(), created.Name, rep, snapshotPVCName)
			slog.Info("task completed", "task_id", task.GetId(), "result", runnerv1.Result_RESULT_CANCELLED, "reason", "cancelled on the forge")
			return
		}

		// The watch gave up on the job with its pod unfinished: stuck
		// (a pull that keeps failing, a crash-looping service, no room to
		// schedule), failed, or no longer readable. Delete the Job now, as
		// for a cancelled run, so its pod stops holding requests until
		// activeDeadlineSeconds and the next job can run (#28).
		if watchErr != nil {
			deleteTaskJob(ctx, cfg.K8sClient, snapMgr, ns, task.GetId(), created.Name, snapshotPVCName)
			if err := rep.Close(ctx, runnerv1.Result_RESULT_FAILURE); err != nil {
				slog.Error("failed to report final result", "task_id", task.GetId(), "error", err)
			}
			slog.Info("task completed", "task_id", task.GetId(), "result", runnerv1.Result_RESULT_FAILURE, "reason", "job pod gave up on")
			return
		}

		// Report final result.
		if err := rep.Close(ctx, result); err != nil {
			slog.Error("failed to report final result", "error", err)
		}

		// ZFS snapshot cache: snapshot on success, always delete PVC.
		if snapshotPVCName != "" && snapMgr != nil {
			if result == runnerv1.Result_RESULT_SUCCESS && snapshotCacheKey != "" {
				snapName := fmt.Sprintf("snap-%d", task.GetId())
				if _, err := snapMgr.SnapshotPVC(ctx, snapshotPVCName, snapName, snapScope.Repo, snapScope.Ref, snapshotCacheKey); err != nil {
					slog.Warn("failed to snapshot cache", "error", err)
				} else {
					if err := snapMgr.WaitForSnapshot(ctx, snapName); err != nil {
						slog.Warn("snapshot not ready", "error", err)
					}
				}
			}
			// The finished pod still mounts the PVC: until it is gone the
			// PVC sits in Terminating and holds a quota slot (#40).
			releaseJobPods(ctx, cfg.K8sClient, ns, created.Name)
			if err := snapMgr.DeletePVC(ctx, snapshotPVCName); err != nil {
				slog.Warn("failed to delete cache PVC", "error", err)
			}
		}

		slog.Info("task completed", "task_id", task.GetId(), "result", result)
	}
}

// watchConfig is the job watch's config: base (the defaults when zero)
// with the operator's thresholds for giving up on a stuck job pod (#28).
func watchConfig(base k8s.WatchConfig, r config.RunnerConfig) k8s.WatchConfig {
	if base.PollInterval == 0 {
		base = k8s.DefaultWatchConfig()
	}
	if r.ImagePullTimeout > 0 {
		base.ImagePullTimeout = r.ImagePullTimeout
	}
	if r.CrashLoopRestarts > 0 {
		base.CrashLoopRestarts = r.CrashLoopRestarts
	}
	if r.UnschedulableTimeout > 0 {
		base.UnschedulableTimeout = r.UnschedulableTimeout
	}
	return base
}

// reportFailure sends a simple failure report for a task that couldn't be executed.
func reportFailure(ctx context.Context, client *server.Client, task *runnerv1.Task, message string) {
	rep := reporter.New(client, task.GetId(), 0, 1*time.Second)
	rep.AddLog(message)
	if err := rep.Close(ctx, runnerv1.Result_RESULT_FAILURE); err != nil {
		slog.Error("failed to report failure", "task_id", task.GetId(), "error", err)
	}
}

// runShutdownRecovery is invoked from the task handler when the handler
// context has been cancelled by poller.Shutdown's drain timeout. It pushes
// a final RESULT_FAILURE to the forge and deletes the surviving k8s Job
// using a fresh Background-rooted context (the handler ctx is dead, so
// any derivative would be cancelled too). The defer recover() prevents a
// panic here from crashing sibling handlers' drain.
func runShutdownRecovery(client kubernetes.Interface, snapMgr *snapshot.Manager, namespace string, taskID int64, jobName string, rep *reporter.Reporter, snapshotPVCName string) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("panic in shutdown recovery", "task_id", taskID, "panic", r)
		}
	}()

	shutdownReportCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rep.AddLog("controller restart, results may be incomplete")
	if err := rep.Close(shutdownReportCtx, runnerv1.Result_RESULT_FAILURE); err != nil {
		slog.Warn("shutdown recovery: final report failed",
			"task_id", taskID, "job", jobName, "error", err)
	}

	propagation := metav1.DeletePropagationForeground
	if err := client.BatchV1().Jobs(namespace).Delete(
		shutdownReportCtx, jobName,
		metav1.DeleteOptions{PropagationPolicy: &propagation},
	); err != nil {
		slog.Warn("shutdown recovery: job delete failed",
			"task_id", taskID, "job", jobName, "namespace", namespace, "error", err)
	}

	if snapshotPVCName != "" && snapMgr != nil {
		if err := snapMgr.DeletePVC(shutdownReportCtx, snapshotPVCName); err != nil {
			slog.Warn("shutdown recovery: snapshot PVC delete failed",
				"task_id", taskID, "pvc", snapshotPVCName, "error", err)
		}
	}
}

// cancelledOnForge reports whether the forge has said the task was
// cancelled.
func cancelledOnForge(rep *reporter.Reporter) bool {
	select {
	case <-rep.Cancelled():
		return true
	default:
		return false
	}
}

// stopCancelledTask ends a task whose run or job was cancelled on the forge
// (#30). It deletes the Job at once: the garbage collector then removes its
// pod and the Secrets it owns, and the pod's quota and the capacity slot
// come free without waiting for activeDeadlineSeconds. The snapshot-cache
// PVC isn't owned by the Job, so it goes explicitly, unsnapshotted. The
// forge gets the logs so far and the CANCELLED result. The cache token is
// revoked when the handler returns.
func stopCancelledTask(ctx context.Context, client kubernetes.Interface, snapMgr *snapshot.Manager, namespace string, taskID int64, jobName string, rep *reporter.Reporter, snapshotPVCName string) {
	slog.Info("task cancelled on the forge, deleting its job", "task_id", taskID, "job", jobName, "namespace", namespace)
	rep.AddLog("drawbar: the run was cancelled; stopping the job")

	deleteTaskJob(ctx, client, snapMgr, namespace, taskID, jobName, snapshotPVCName)

	if err := rep.Close(ctx, runnerv1.Result_RESULT_CANCELLED); err != nil {
		slog.Error("failed to report final result", "task_id", taskID, "error", err)
	}
}

// deleteTaskJob deletes a task's Job at once, for a run cancelled on the
// forge (#30) or a job pod the watch gave up on (#28). The garbage
// collector then removes its pod and the Secrets it owns (manifest, pull
// credentials), and the pod's quota and requests come free without waiting
// for activeDeadlineSeconds. The snapshot-cache PVC isn't owned by the Job,
// so it goes explicitly, unsnapshotted.
func deleteTaskJob(ctx context.Context, client kubernetes.Interface, snapMgr *snapshot.Manager, namespace string, taskID int64, jobName string, snapshotPVCName string) {
	propagation := metav1.DeletePropagationBackground
	if err := client.BatchV1().Jobs(namespace).Delete(ctx, jobName,
		metav1.DeleteOptions{PropagationPolicy: &propagation}); err != nil && !apierrors.IsNotFound(err) {
		slog.Warn("failed to delete task's job", "task_id", taskID, "job", jobName, "namespace", namespace, "error", err)
	} else if err == nil {
		slog.Info("deleted task's job", "task_id", taskID, "job", jobName, "namespace", namespace)
	}

	if snapshotPVCName != "" && snapMgr != nil {
		if err := snapMgr.DeletePVC(ctx, snapshotPVCName); err != nil {
			slog.Warn("failed to delete task's cache PVC", "task_id", taskID, "pvc", snapshotPVCName, "error", err)
		}
	}
}

// buildEvalContext creates the job's serializable evaluation context, for
// the entrypoint and the controller's own evaluation.
func buildEvalContext(task *runnerv1.Task, job *workflow.ParsedJob) *types.EvalContext {
	needs := make(map[string]exprparser.Needs)
	for id, need := range task.GetNeeds() {
		needs[id] = exprparser.Needs{
			Outputs: need.GetOutputs(),
			Result:  strings.ToLower(strings.TrimPrefix(need.GetResult().String(), "RESULT_")),
		}
	}
	return &types.EvalContext{
		GitHub:   expressions.BuildGithubContext(task),
		Env:      job.Env,
		Secrets:  task.GetSecrets(),
		Vars:     task.GetVars(),
		Needs:    needs,
		Matrix:   job.Matrix,
		Strategy: job.Strategy,
		Inputs:   job.Inputs,
	}
}

// resolveJobImage picks the container image from labels or job-level
// override, and reports whether the workflow chose it (`container:`) rather
// than the operator's label.
func resolveJobImage(l labels.Labels, runsOn []string, containerImage string) (image string, fromWorkflow bool) {
	if containerImage != "" {
		return containerImage, true
	}
	return l.PickPlatform(runsOn), false
}

// collectSecrets extracts secret values from a task for log masking.
func collectSecrets(task *runnerv1.Task) []string {
	var secrets []string
	for _, v := range task.GetSecrets() {
		secrets = append(secrets, v)
	}
	taskCtx := task.GetContext().GetFields()
	if token := taskCtx["token"].GetStringValue(); token != "" {
		secrets = append(secrets, token)
	}
	if rt := taskCtx["gitea_runtime_token"].GetStringValue(); rt != "" {
		secrets = append(secrets, rt)
	}
	return secrets
}

var (
	// exprBody matches the body of each ${{ }} expression in a value.
	exprBody = regexp.MustCompile(`\$\{\{(.*?)\}\}`)
	// secretsRef matches a use of the secrets context in an expression.
	secretsRef = regexp.MustCompile(`(?i)\bsecrets\b`)
)

// referencesSecrets reports whether an expression in value uses the
// secrets context. Text outside the expressions (an image named
// org/secrets-tool) doesn't count.
func referencesSecrets(value string) bool {
	for _, m := range exprBody.FindAllStringSubmatch(value, -1) {
		if secretsRef.MatchString(m[1]) {
			return true
		}
	}
	return false
}

// interpolateField evaluates the ${{ }} expressions of a container field
// the pod spec carries as a literal. Its error names field. A field that
// references the secrets context is refused: its value would be readable
// by anyone who can read jobs or pods (#7).
func interpolateField(eval *expressions.Evaluator, field, value string) (string, error) {
	if !strings.Contains(value, "${{") {
		return value, nil
	}
	if referencesSecrets(value) {
		return "", fmt.Errorf("%s: secrets can't be used here, the value would be visible in the pod spec; only a service's env: can carry a secret", field)
	}
	out, err := eval.InterpolateStrict(value)
	if err != nil {
		return "", fmt.Errorf("%s: %w", field, err)
	}
	return out, nil
}

// isBuildKitImage reports whether image is Docker Hub's moby/buildkit, at
// any tag or digest. Only that image gets the Unconfined seccomp exception
// of applyBuildKitDefaults, so the match is exact: another registry or
// repository whose name merely contains "moby/buildkit" does not qualify.
func isBuildKitImage(image string) bool {
	name, _, _ := strings.Cut(image, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	switch name {
	case "moby/buildkit", "docker.io/moby/buildkit", "index.docker.io/moby/buildkit", "registry-1.docker.io/moby/buildkit":
		return true
	}
	return false
}

// buildKitSubIDs are the rootless BuildKit image user's subordinate ids
// (#41): every id of a 65536-id pod user namespace except 0 and the user's
// own 1000, which rootlesskit maps to root. The build gets ids 0-65534, so
// files owned by nobody (65534) still extract.
const buildKitSubIDs = "user:1:999\nuser:1001:64535\n"

// applyBuildKitDefaults sets the SecurityContext and command flags needed for
// BuildKit in k8s. The rootless image (moby/buildkit:rootless) uses rootlesskit
// which invokes newuidmap/newgidmap — these setuid helpers need SETUID+SETGID
// caps. Seccomp must be Unconfined so rootlesskit can create user namespaces.
//
// AppArmor is left at runtime-default: with pod-level user namespaces
// (HostUsers: false), rootlesskit's mount syscalls happen inside a namespaced
// kernel context and don't trip the host AppArmor profile that previously
// blocked them. --oci-worker-no-process-sandbox avoids needing SYS_ADMIN
// for the OCI worker.
//
// The rootless image's /etc/subuid and /etc/subgid give rootlesskit
// 100000:65536, which lies outside a job pod's user namespace: with
// hostUsers: false and the kubelet's default idsPerPod, the pod has ids
// 0-65535 only, and newuidmap's write fails with EPERM (#41). buildKitSubIDs
// replaces both files with ranges inside the pod's ids.
func applyBuildKitDefaults(svc *k8s.ServiceSpec) {
	svc.SubIDs = buildKitSubIDs
	svc.SecurityContext = &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(true), // needed for newuidmap (setuid binary)
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
			Add:  []corev1.Capability{"SETUID", "SETGID"},
		},
		SeccompProfile: &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeUnconfined,
		},
	}
	// Inject flags as arguments (not command override) so the image's
	// entrypoint (rootlesskit buildkitd) is preserved.
	hasFlag := func(f string) bool {
		for _, arg := range svc.Args {
			if arg == f || strings.HasPrefix(arg, f+"=") {
				return true
			}
		}
		return false
	}

	if !hasFlag("--oci-worker-no-process-sandbox") {
		svc.Args = append(svc.Args, "--oci-worker-no-process-sandbox")
	}

	// Expose a TCP listener for each declared port so buildctl can connect.
	// By default BuildKit only listens on a Unix socket.
	if !hasFlag("--addr") {
		for _, port := range svc.Ports {
			svc.Args = append(svc.Args, fmt.Sprintf("--addr=tcp://0.0.0.0:%d", port))
		}
	}
}

// buildGitHubEnv injects the standard GITHUB_* env vars from the task context.
// These are required by many actions (upload-artifact, download-artifact, etc.)
// and are also available to user scripts.
func buildGitHubEnv(env map[string]string, taskCtx map[string]*structpb.Value) {
	get := func(key string) string {
		if v, ok := taskCtx[key]; ok {
			return v.GetStringValue()
		}
		return ""
	}
	set := func(envKey, ctxKey string) {
		if v := get(ctxKey); v != "" {
			env[envKey] = v
		}
	}

	set("GITHUB_SERVER_URL", "server_url")
	set("GITHUB_REPOSITORY", "repository")
	set("GITHUB_REPOSITORY_OWNER", "repository_owner")
	set("GITHUB_RUN_ID", "run_id")
	set("GITHUB_RUN_NUMBER", "run_number")
	set("GITHUB_RUN_ATTEMPT", "run_attempt")
	set("GITHUB_ACTOR", "actor")
	set("GITHUB_EVENT_NAME", "event_name")
	set("GITHUB_SHA", "sha")
	set("GITHUB_REF", "ref")
	set("GITHUB_REF_NAME", "ref_name")
	set("GITHUB_REF_TYPE", "ref_type")
	set("GITHUB_HEAD_REF", "head_ref")
	set("GITHUB_BASE_REF", "base_ref")
	set("GITHUB_RETENTION_DAYS", "retention_days")
	set("GITHUB_TOKEN", "token")
	set("GITHUB_ACTION", "action")
	set("GITHUB_JOB", "job")
	set("GITHUB_WORKFLOW", "workflow")

	// OIDC token support. Gitea/Forgejo injects these into the task context
	// when OIDC is enabled. Cloud auth actions (aws-actions/configure-aws-credentials,
	// google-github-actions/auth) require these env vars.
	set("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "forgejo_actions_id_token_request_token")
	set("ACTIONS_ID_TOKEN_REQUEST_URL", "forgejo_actions_id_token_request_url")
}

// buildArtifactEnv sets ACTIONS_RUNTIME_URL and ACTIONS_RESULTS_URL in the env map.
func buildArtifactEnv(env map[string]string, serverURL, gitCloneURL string) {
	forgejoURL := strings.TrimSuffix(serverURL, "/")
	if gitCloneURL != "" {
		forgejoURL = strings.TrimSuffix(gitCloneURL, "/")
	}
	env["ACTIONS_RUNTIME_URL"] = forgejoURL + "/api/actions_pipeline/"
	env["ACTIONS_RESULTS_URL"] = forgejoURL + "/"
}

// buildAptProxyEnv injects http_proxy/HTTP_PROXY and no_proxy/NO_PROXY into
// env when aptProxyURL is non-empty. HTTPS is intentionally NOT proxied —
// apt-cacher-ng cannot MITM TLS. no_proxy uses leading-dot suffix form so
// subdomains match (e.g. .githubusercontent.com covers raw, codeload, and
// objects hosts that actions/cache uses).
//
// serviceHosts are the job's service hostnames (#29): they resolve to the
// pod's loopback, which the proxy can't reach, so they bypass it like
// localhost does.
func buildAptProxyEnv(env map[string]string, aptProxyURL string, serviceHosts []string) {
	if aptProxyURL == "" {
		return
	}
	env["http_proxy"] = aptProxyURL
	env["HTTP_PROXY"] = aptProxyURL
	noProxy := "localhost,127.0.0.1,.svc,.cluster.local," +
		".github.com,.githubusercontent.com," +
		".monoloco.net," +
		".docker.io,.docker.com," +
		".ghcr.io," +
		".crates.io"
	for _, h := range serviceHosts {
		noProxy += "," + h
	}
	env["no_proxy"] = noProxy
	env["NO_PROXY"] = noProxy
}

// jobSecretScope is what runner.job_secrets are matched against for this
// task (#11). A pull request counts as from a fork unless the event payload
// shows its head in the base repository.
func jobSecretScope(taskCtx map[string]*structpb.Value) config.JobScope {
	s := config.JobScope{
		Repo:  taskCtx["repository"].GetStringValue(),
		Ref:   taskCtx["ref"].GetStringValue(),
		Event: taskCtx["event_name"].GetStringValue(),
	}
	if config.IsPullRequestEvent(s.Event) {
		pr := taskCtx["event"].GetStructValue().GetFields()["pull_request"].GetStructValue().GetFields()
		repoName := func(side string) string {
			return pr[side].GetStructValue().GetFields()["repo"].GetStructValue().GetFields()["full_name"].GetStringValue()
		}
		head, base := repoName("head"), repoName("base")
		s.Fork = head == "" || !strings.EqualFold(head, base)
	}
	return s
}

// selectJobSecrets returns the mounts of the job secrets scope may receive,
// and the names given and withheld (with the reason) for the log.
func selectJobSecrets(secrets []config.JobSecret, scope config.JobScope) (mounts []k8s.JobSecretMount, granted, withheld []string) {
	for _, s := range secrets {
		if ok, why := s.Allows(scope); !ok {
			withheld = append(withheld, s.Name+": "+why)
			continue
		}
		granted = append(granted, s.Name)
		mounts = append(mounts, k8s.JobSecretMount{Name: s.Name, MountPath: s.MountPath})
	}
	return mounts, granted, withheld
}

// maskJobSecrets adds the values of the job secrets a job was granted to
// its log masker. The controller learns them only here: they reach the pod
// by reference, read by the kubelet.
func maskJobSecrets(ctx context.Context, client kubernetes.Interface, namespace string, mounts []k8s.JobSecretMount, rep *reporter.Reporter) error {
	for _, m := range mounts {
		secret, err := client.CoreV1().Secrets(namespace).Get(ctx, m.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("job secret %q: %w", m.Name, err)
		}
		for _, v := range secret.Data {
			rep.AddSecret(string(v))
		}
	}
	return nil
}

// extractCacheInfo finds the cache key, paths, and restore-keys from
// drawbar/cache@v1 steps. Path entries are accepted in three shapes:
// workspace-relative ("target"), home-relative ("~/.cargo/registry"),
// and absolute ("/var/cache/apt"). Returns an error if any entry
// contains a ".." traversal segment — the caller fails the job.
func extractCacheInfo(steps []types.StepSpec) (key string, paths []string, restoreKeys []string, err error) {
	seen := make(map[string]bool)
	for _, step := range steps {
		k, ok := step.Env["INPUT_KEY"]
		if !ok || k == "" {
			continue
		}
		if key == "" {
			key = k
		}
		if p, ok := step.Env["INPUT_PATH"]; ok && p != "" {
			for _, entry := range strings.Split(p, "\n") {
				entry = strings.TrimSpace(entry)
				if entry == "" {
					continue
				}
				if hasTraversal(entry) {
					return "", nil, nil, fmt.Errorf("entry %q contains '..'", entry)
				}
				if !seen[entry] {
					seen[entry] = true
					paths = append(paths, entry)
				}
			}
		}
		if rk, ok := step.Env["INPUT_RESTORE-KEYS"]; ok && rk != "" {
			for _, entry := range strings.Split(rk, "\n") {
				entry = strings.TrimSpace(entry)
				if entry != "" {
					restoreKeys = append(restoreKeys, entry)
				}
			}
		}
	}
	return key, paths, restoreKeys, nil
}

// interpolateCacheInputs returns steps with the cache inputs that
// extractCacheInfo reads evaluated in the job's static context: the specs
// themselves carry raw expressions for the entrypoint (#21).
func interpolateCacheInputs(steps []types.StepSpec, eval *expressions.Evaluator) []types.StepSpec {
	out := make([]types.StepSpec, len(steps))
	for i, s := range steps {
		out[i] = s
		if _, ok := s.Env["INPUT_KEY"]; !ok {
			continue
		}
		env := make(map[string]string, len(s.Env))
		for k, v := range s.Env {
			env[k] = v
		}
		for _, k := range []string{"INPUT_KEY", "INPUT_PATH", "INPUT_RESTORE-KEYS"} {
			if v, ok := env[k]; ok {
				env[k] = eval.Interpolate(v)
			}
		}
		out[i].Env = env
	}
	return out
}

// hasTraversal reports whether any segment of the path is "..". Uses
// filepath.ToSlash so it behaves the same regardless of host OS — paths
// in workflow YAML always use forward slashes.
func hasTraversal(p string) bool {
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// parseTimeoutMinutes converts a string timeout-minutes value to float64.
// Returns 0 for empty, invalid, or non-positive values.
func parseTimeoutMinutes(s string) float64 {
	if s == "" {
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}
