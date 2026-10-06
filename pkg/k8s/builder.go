package k8s

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/myers/drawbar/pkg/types"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

// ServiceSpec describes a service container (sidecar) for a workflow job.
type ServiceSpec struct {
	Name string
	// Hostname is what the job reaches the service by besides localhost
	// (#29): a hostAliases entry for 127.0.0.1, since the service shares
	// the pod's network. Empty = localhost only.
	Hostname string
	Image    string
	Env      map[string]string
	// SecretEnv is env the container reads from the task's manifest Secret
	// by secretKeyRef, so its values stay out of the Job and pod spec
	// (#26). The controller puts every value computed from an expression
	// here, since one may carry a secret.
	SecretEnv       map[string]string
	Ports           []int32
	Cmd             []string                // overrides Docker ENTRYPOINT
	Args            []string                // overrides Docker CMD (appended to entrypoint)
	SecurityContext *corev1.SecurityContext // nil = use default hardened context
	// User and WorkingDir come from the service's --user and --workdir
	// options (#27). nil/empty = the image's.
	User       *ContainerUser
	WorkingDir string
	// Mounts are the service's volumes: and -v options (#27).
	Mounts []WorkflowMount
	// Resources replaces JobConfig.ServiceResources for this service (its
	// --cpus/--memory, capped at those). nil = ServiceResources.
	Resources *corev1.ResourceRequirements
	// SubIDs, if set, replaces the container's /etc/subuid and /etc/subgid
	// (#41). It travels in the manifest Secret under serviceSubIDsKey and
	// is mounted from a volume that projects only that key.
	SubIDs string
}

// JobSecretMount describes a k8s Secret to mount into job pods.
type JobSecretMount struct {
	Name      string // k8s Secret name
	MountPath string // mount as files at this path (empty = envFrom)
}

// JobConfig describes how to build a k8s Job.
type JobConfig struct {
	TaskID          int64
	RunID           string
	JobName         string
	Namespace       string
	Image           string // job container image (from label resolution)
	ControllerImage string // controller image (for shim injection)
	Steps           []types.StepSpec
	BaseEnv         map[string]string // env vars injected into all steps
	Services        []ServiceSpec
	Timeout         int64                       // ActiveDeadlineSeconds
	Actions         []types.ActionFetch         // actions for setup-shim to fetch into /actions/<Dir>/
	JobSecrets      []JobSecretMount            // k8s Secrets to mount into job pods
	EvalContext     *types.EvalContext          // evaluation context for runtime if: conditions
	SnapshotPVCName string                      // PVC for ZFS snapshot cache (empty = disabled)
	SnapshotPaths   []string                    // paths to bind-mount from snapshot PVC into /workspace (e.g., "target", "node_modules")
	RunnerResources corev1.ResourceRequirements // limits for the runner container (zero value = unbounded); its ephemeral-storage limit also caps /workspace
	// ServiceResources caps each service sidecar (zero value = unbounded).
	ServiceResources corev1.ResourceRequirements
	// SeccompProfile is the pod-level seccomp profile type every container
	// inherits unless it sets its own (the BuildKit sidecar does). Empty =
	// RuntimeDefault. Unconfined is the operator's opt-out for runners
	// whose workflows need syscalls RuntimeDefault blocks.
	SeccompProfile corev1.SeccompProfileType
	// ImageFromWorkflow is true when Image came from the workflow's
	// `container:` rather than from a runner label the operator configured.
	// It decides the runner's pull policy (see workflowPullPolicy).
	ImageFromWorkflow bool
	// ServiceAccountName is the job pod's ServiceAccount. Empty = the
	// namespace's default, whose imagePullSecrets (if any) the pod inherits
	// and every workflow can then pull with. Point it at an account without
	// pull secrets.
	ServiceAccountName string
	// RunnerUser and RunnerWorkingDir are the job container's --user and
	// --workdir options (#27). nil/empty = the image's USER and
	// /workspace. Steps run in the workspace either way.
	RunnerUser       *ContainerUser
	RunnerWorkingDir string
	// RunnerMounts are the job container's volumes: and -v options (#27).
	RunnerMounts []WorkflowMount
	// PullAuths are the job's credentials: (#27), each delivered in its own
	// Secret (BuildPullSecrets) the pod lists in imagePullSecrets.
	PullAuths []RegistryAuth
}

// Pull policies. A kubelet runs an image already in the node's store without
// checking that the pod could have pulled it (the check is the
// KubeletEnsureSecretPulledImages feature gate, off by default in k8s 1.34),
// so under IfNotPresent a workflow could run any private image another pod
// pulled with its own secret. Images the workflow names (`container:`,
// `services:`) are therefore pulled every time, so the registry decides with
// the job pod's own credentials; layers already on the node are not fetched
// again, only the manifest. Images the operator chose (a runner label's
// image, drawbar's own image) stay IfNotPresent: no registry round trip (or
// Docker Hub pull) per job, and job pods can run drawbar's image without
// holding its pull secret.
const (
	workflowPullPolicy = corev1.PullAlways
	operatorPullPolicy = corev1.PullIfNotPresent
)

// helperUID is the USER of drawbar's own image, which setup-shim and
// state-agent run.
const helperUID int64 = 1000

// Size caps for drawbar's own emptyDirs. /shim holds the entrypoint binary,
// the manifest and the state stream; /actions the action trees setup-shim
// fetches. Neither is the workflow's to fill.
var (
	shimSizeLimit    = resource.MustParse("1Gi")
	actionsSizeLimit = resource.MustParse("4Gi")
)

// helperResources caps a container drawbar runs around the steps. They are
// small, fixed and not configurable: the workload runs in the runner and the
// services, which carry the configured caps. Requests are explicit so the
// limits are not copied into them.
func helperResources(cpu, memory, ephemeral string) corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse("10m"),
			corev1.ResourceMemory:           resource.MustParse("32Mi"),
			corev1.ResourceEphemeralStorage: resource.MustParse("16Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse(cpu),
			corev1.ResourceMemory:           resource.MustParse(memory),
			corev1.ResourceEphemeralStorage: resource.MustParse(ephemeral),
		},
	}
}

var (
	// setup-shim copies the entrypoint and streams action tarballs into
	// /actions (an emptyDir, charged to its own sizeLimit).
	setupShimResources = helperResources("1", "256Mi", "256Mi")
	// state-agent tails /shim/state.jsonl to its stdout for the job's life,
	// so its ephemeral cap is mostly its log.
	stateAgentResources = helperResources("200m", "128Mi", "1Gi")
	// wait-for-services probes ports with node, nc, bash or python from the
	// job image.
	waitForServicesResources = helperResources("500m", "512Mi", "256Mi")
)

// BuildJob creates a k8s Job with the single-container architecture.
// Services run as native sidecars. A setup-shim init container injects the
// entrypoint binary + manifest. The runner container executes all steps via
// the entrypoint.
func BuildJob(cfg JobConfig) (*batchv1.Job, error) {
	jobName := fmt.Sprintf("drawbar-run-%d", cfg.TaskID)

	// Security context for the containers that run the job's image (the
	// runner, wait-for-services, and services without an override).
	// RunAsUser/RunAsNonRoot are intentionally NOT set: drawbar pods opt
	// into user namespaces (HostUsers: false), so the image's USER
	// directive (typically root) maps to a high unprivileged host uid.
	// Drop:ALL strips host caps; we add back the standard CI set
	// (SETUID/SETGID for package-manager privilege drop,
	// CHOWN/FOWNER/DAC_OVERRIDE for tarball extraction and config-file
	// rewrites). Inside the userns these are scoped to the pod and
	// harmless on the host. What is left is the kernel surface a userns
	// root can reach, which the pod-level seccomp profile narrows.
	containerSecurity := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities: &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
			Add: []corev1.Capability{
				"SETUID",
				"SETGID",
				"CHOWN",
				"FOWNER",
				"DAC_OVERRIDE",
			},
		},
	}

	// setup-shim and state-agent run drawbar's own image and write only to
	// the shim and actions emptyDirs, so they get no root, no capabilities
	// and a read-only root filesystem.
	helperSecurity := &corev1.SecurityContext{
		RunAsNonRoot:             ptr.To(true),
		RunAsUser:                ptr.To(helperUID),
		RunAsGroup:               ptr.To(helperUID),
		ReadOnlyRootFilesystem:   ptr.To(true),
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}

	seccomp := cfg.SeccompProfile
	if seccomp == "" {
		seccomp = corev1.SeccompProfileTypeRuntimeDefault
	}

	labels := jobLabels(cfg)

	// Volumes. Workspace and actions are always emptyDir; the actions emptyDir
	// is populated at init time by the setup-shim subcommand fetching tarballs
	// from the cache server.
	// Past a sizeLimit the kubelet evicts the pod, before it can fill the
	// node's disk and get other pods evicted instead.
	workspace := &corev1.EmptyDirVolumeSource{}
	if q, ok := cfg.RunnerResources.Limits[corev1.ResourceEphemeralStorage]; ok {
		workspace.SizeLimit = &q
	}
	volumes := []corev1.Volume{
		{Name: "workspace", VolumeSource: corev1.VolumeSource{EmptyDir: workspace}},
		{Name: "shim", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(shimSizeLimit)}}},
		{Name: "actions", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(actionsSizeLimit)}}},
		// The manifest carries the task's secrets and tokens, so it lives in
		// its own Secret (BuildManifestSecret), not in the pod spec (#7).
		// 0444: setup-shim reads it as uid 1000 and there is no fsGroup.
		{Name: manifestVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  ManifestSecretName(cfg.TaskID),
			DefaultMode: ptr.To[int32](0o444),
		}}},
	}

	// ZFS snapshot cache PVC — bind-mount declared paths into /workspace.
	if cfg.SnapshotPVCName != "" && len(cfg.SnapshotPaths) > 0 {
		volumes = append(volumes, corev1.Volume{
			Name: "snapshot-cache",
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: cfg.SnapshotPVCName,
				},
			},
		})
	}

	// Job secrets as volumes.
	for _, secret := range cfg.JobSecrets {
		if secret.MountPath != "" {
			volumes = append(volumes, corev1.Volume{
				Name: "secret-" + sanitizeK8sName(secret.Name),
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: secret.Name,
					},
				},
			})
		}
	}

	// The workflow's own volumes (#27) are emptyDirs, capped like the
	// workspace; never host paths.
	var wfVolumes workflowVolumes
	runnerWorkflowMounts := wfVolumes.mounts(cfg.RunnerMounts)

	// Init containers.
	initContainers := []corev1.Container{}

	// 1. Service sidecars.
	for i, svc := range cfg.Services {
		sc := containerSecurity
		if svc.SecurityContext != nil {
			sc = svc.SecurityContext
		}
		resources := cfg.ServiceResources
		if svc.Resources != nil {
			resources = *svc.Resources
		}
		container := corev1.Container{
			Name:            "svc-" + sanitizeK8sName(svc.Name),
			Image:           svc.Image,
			ImagePullPolicy: workflowPullPolicy,
			RestartPolicy:   ptr.To(corev1.ContainerRestartPolicyAlways),
			SecurityContext: withUser(sc, svc.User),
			Resources:       resources,
			WorkingDir:      svc.WorkingDir,
			VolumeMounts:    wfVolumes.mounts(svc.Mounts),
		}
		for k, v := range svc.Env {
			container.Env = append(container.Env, corev1.EnvVar{Name: k, Value: v})
		}
		for _, e := range serviceSecretEnv(i, svc) {
			container.Env = append(container.Env, corev1.EnvVar{
				Name: e.name,
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: ManifestSecretName(cfg.TaskID)},
					Key:                  e.key,
				}},
			})
		}
		for _, port := range svc.Ports {
			container.Ports = append(container.Ports, corev1.ContainerPort{ContainerPort: port})
		}
		if svc.SubIDs != "" {
			name := fmt.Sprintf("svc-%d-subids", i)
			volumes = append(volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: ManifestSecretName(cfg.TaskID),
				Items:      []corev1.KeyToPath{{Key: serviceSubIDsKey(i), Path: "subids"}},
				// 0444: newuidmap reads it as the image's user, no fsGroup.
				DefaultMode: ptr.To[int32](0o444),
			}}})
			for _, path := range []string{"/etc/subuid", "/etc/subgid"} {
				container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
					Name: name, MountPath: path, SubPath: "subids", ReadOnly: true,
				})
			}
		}
		if len(svc.Cmd) > 0 {
			container.Command = svc.Cmd
		}
		if len(svc.Args) > 0 {
			container.Args = svc.Args
		}
		initContainers = append(initContainers, container)
	}

	jobPullPolicy := operatorPullPolicy
	if cfg.ImageFromWorkflow {
		jobPullPolicy = workflowPullPolicy
	}

	// Services are reached by name as on GitHub (#29): they share the
	// pod's network, so each name is the pod's loopback.
	var serviceHosts []string
	for _, svc := range cfg.Services {
		if svc.Hostname != "" {
			serviceHosts = append(serviceHosts, svc.Hostname)
		}
	}
	var hostAliases []corev1.HostAlias
	if len(serviceHosts) > 0 {
		hostAliases = []corev1.HostAlias{{IP: "127.0.0.1", Hostnames: serviceHosts}}
	}

	// 2. Wait-for-services.
	if waitScript := generateWaitScript(cfg.Services); waitScript != "" {
		initContainers = append(initContainers, corev1.Container{
			Name:            "wait-for-services",
			Image:           cfg.Image,
			ImagePullPolicy: jobPullPolicy,
			Command:         []string{"/bin/sh", "-e", "-c"},
			Args:            []string{waitScript},
			SecurityContext: containerSecurity,
			Resources:       waitForServicesResources,
		})
	}

	// 3. Setup-shim: copies entrypoint binary + manifest to shared volume.
	controllerImage := cfg.ControllerImage
	if controllerImage == "" {
		controllerImage = "ghcr.io/myers/drawbar:latest"
	}

	// `touch /shim/state.jsonl` so the state-agent sidecar can `os.Open`
	// it without racing the runner container's first write. The file is
	// guaranteed to exist for both subsequent containers. setup-shim runs
	// as uid 1000; mode 0666 lets a runner image with any USER append.
	// The manifest is copied out of its Secret volume into /shim, where the
	// runner reads it; the runner never mounts the Secret itself.
	setupCmd := "cp /entrypoint /shim/entrypoint && chmod +x /shim/entrypoint && " +
		"touch /shim/state.jsonl && chmod 666 /shim/state.jsonl && " +
		"cp " + manifestMountPath + "/" + ManifestKey + " /shim/manifest.json && " +
		"exec /shim/entrypoint setup /shim/manifest.json"

	initContainers = append(initContainers, corev1.Container{
		Name:            "setup-shim",
		Image:           controllerImage,
		ImagePullPolicy: operatorPullPolicy,
		Command:         []string{"/bin/sh", "-c"},
		Args:            []string{setupCmd},
		SecurityContext: helperSecurity,
		Resources:       setupShimResources,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "shim", MountPath: "/shim"},
			{Name: "actions", MountPath: "/actions"},
			{Name: manifestVolume, MountPath: manifestMountPath, ReadOnly: true},
		},
	})

	// 4. State-agent sidecar (native sidecar via RestartPolicy=Always on
	// an init container, k8s 1.29+). Tails /shim/state.jsonl so the
	// controller can read lifecycle events even after the runner
	// container exits — solves bug 026 where the runner's container
	// SIGKILL'd the tail process before its trailing bytes were read.
	// Starts after setup-shim (which touches /shim/state.jsonl so this
	// container can os.Open it without racing), runs for the lifetime
	// of the pod, and is sent SIGTERM by the kubelet after the main
	// runner container exits — runTail returns on ctx cancel, exiting
	// the agent cleanly. See TODO_REFACTOR.md for the broader plan
	// this is the seed of.
	initContainers = append(initContainers, corev1.Container{
		Name:            "state-agent",
		Image:           controllerImage,
		ImagePullPolicy: operatorPullPolicy,
		RestartPolicy:   ptr.To(corev1.ContainerRestartPolicyAlways),
		Command:         []string{"/shim/entrypoint", "tail", "/shim/state.jsonl"},
		SecurityContext: helperSecurity,
		Resources:       stateAgentResources,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "shim", MountPath: "/shim"},
		},
	})

	// Runner container: executes all steps via entrypoint.
	runnerMounts := []corev1.VolumeMount{
		{Name: "workspace", MountPath: "/workspace"},
		{Name: "shim", MountPath: "/shim"},
		{Name: "actions", MountPath: "/actions", ReadOnly: true},
	}

	// Mount the snapshot cache PVC at /cache (sibling to /workspace). The
	// entrypoint mirrors /workspace/<path> -> /cache/<path> as a symlink at
	// every step boundary; mounting straight into /workspace conflicts with
	// actions/checkout's "delete contents of /workspace" init step (EBUSY).
	if cfg.SnapshotPVCName != "" && len(cfg.SnapshotPaths) > 0 {
		runnerMounts = append(runnerMounts, corev1.VolumeMount{
			Name:      "snapshot-cache",
			MountPath: "/cache",
		})
	}

	runnerMounts = append(runnerMounts, runnerWorkflowMounts...)

	// Add job secret mounts to runner.
	var envFrom []corev1.EnvFromSource
	for _, secret := range cfg.JobSecrets {
		if secret.MountPath != "" {
			// File mount.
			runnerMounts = append(runnerMounts, corev1.VolumeMount{
				Name:      "secret-" + sanitizeK8sName(secret.Name),
				MountPath: secret.MountPath,
				ReadOnly:  true,
			})
		} else {
			// Env vars from secret.
			envFrom = append(envFrom, corev1.EnvFromSource{
				SecretRef: &corev1.SecretEnvSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: secret.Name},
				},
			})
		}
	}

	runnerDir := "/workspace"
	if cfg.RunnerWorkingDir != "" {
		runnerDir = cfg.RunnerWorkingDir
	}
	runner := corev1.Container{
		Name:            "runner",
		Image:           cfg.Image,
		ImagePullPolicy: jobPullPolicy,
		Command:         []string{"/shim/entrypoint", "run", "/shim/manifest.json"},
		WorkingDir:      runnerDir,
		VolumeMounts:    runnerMounts,
		EnvFrom:         envFrom,
		SecurityContext: withUser(containerSecurity, cfg.RunnerUser),
		Resources:       cfg.RunnerResources,
	}

	for _, name := range wfVolumes.order {
		volumes = append(volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: workspace.DeepCopy()}})
	}
	var pullSecrets []corev1.LocalObjectReference
	for i := range cfg.PullAuths {
		pullSecrets = append(pullSecrets, corev1.LocalObjectReference{Name: PullSecretName(cfg.TaskID, i)})
	}

	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: cfg.Namespace,
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			Completions:             ptr.To[int32](1),
			Parallelism:             ptr.To[int32](1),
			BackoffLimit:            ptr.To[int32](0),
			TTLSecondsAfterFinished: ptr.To[int32](300),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					HostUsers: ptr.To(false), // userns: pod uid 0 maps to high host uid
					// kubelet seccompDefault may be off (as on gir),
					// which makes an unset profile Unconfined.
					SecurityContext: &corev1.PodSecurityContext{
						SeccompProfile: &corev1.SeccompProfile{Type: seccomp},
					},
					// Steps get no k8s API token and no *_SERVICE_HOST
					// env describing the namespace's Services.
					AutomountServiceAccountToken: ptr.To(false),
					ServiceAccountName:           cfg.ServiceAccountName,
					ImagePullSecrets:             pullSecrets,
					EnableServiceLinks:           ptr.To(false),
					HostAliases:                  hostAliases,
					RestartPolicy:                corev1.RestartPolicyNever,
					InitContainers:               initContainers,
					Containers:                   []corev1.Container{runner},
					Volumes:                      volumes,
				},
			},
		},
	}

	if cfg.Timeout > 0 {
		job.Spec.ActiveDeadlineSeconds = ptr.To[int64](cfg.Timeout)
	}

	return job, nil
}

// jobLabels are the labels on the Job, its pod and its manifest Secret.
func jobLabels(cfg JobConfig) map[string]string {
	labels := map[string]string{
		"app.kubernetes.io/managed-by": "drawbar",
		"drawbar.dev/task-id":          fmt.Sprintf("%d", cfg.TaskID),
	}
	// run_id flows in from the forge runner protocol — Forgejo/Gitea ship a
	// numeric string today, but a malformed/spoofed value would otherwise
	// fail Job creation with `invalid label value`. Sanitize defensively;
	// drop the label entirely if nothing usable remains.
	if runID := SanitizeLabelValue(cfg.RunID); runID != "" {
		labels["drawbar.dev/run-id"] = runID
	}
	return labels
}

func buildManifest(cfg JobConfig) types.Manifest {
	frames := manifestFrames{ids: map[*types.CompositeFrame]string{}}
	steps := make([]types.ManifestStep, 0, len(cfg.Steps))
	for _, s := range cfg.Steps {
		steps = append(steps, types.ManifestStep{
			Frame:            frames.id(s.Frame),
			FrameStepID:      s.FrameStepID,
			PartIf:           s.PartIf,
			ID:               s.ID,
			Name:             s.Name,
			NameExpr:         s.NameExpr,
			Command:          s.Script,
			Args:             s.Args,
			Shell:            s.Shell,
			Env:              s.Env,
			WorkDir:          "/workspace",
			WorkingDirectory: s.WorkingDirectory,
			ContinueOnError:  s.ContinueOnError,
			If:               s.If,
			TimeoutMinutes:   s.TimeoutMinutes,
			Stage:            s.Stage,
			Group:            s.Group,
			Report:           s.Report,
			Partial:          s.Partial,
			LocalAction:      s.LocalAction,
			With:             s.With,
		})
	}
	var cachePaths []string
	if cfg.SnapshotPVCName != "" {
		cachePaths = cfg.SnapshotPaths
	}
	return types.Manifest{
		Steps:      steps,
		BaseEnv:    cfg.BaseEnv,
		Context:    cfg.EvalContext,
		Actions:    cfg.Actions,
		CachePaths: cachePaths,
		Frames:     frames.out,
	}
}

// manifestFrames names each composite frame the steps use, parents included.
type manifestFrames struct {
	ids map[*types.CompositeFrame]string
	out map[string]types.ManifestFrame
}

func (m *manifestFrames) id(f *types.CompositeFrame) string {
	if f == nil {
		return ""
	}
	if id, ok := m.ids[f]; ok {
		return id
	}
	id := fmt.Sprintf("f%d", len(m.ids))
	m.ids[f] = id
	if m.out == nil {
		m.out = map[string]types.ManifestFrame{}
	}
	m.out[id] = types.ManifestFrame{
		Parent:  m.id(f.Parent),
		StepID:  f.StepID,
		If:      f.If,
		Inputs:  f.Inputs,
		Env:     f.Env,
		Outputs: f.Outputs,
	}
	return id
}

// generateWaitScript creates a shell script that waits for service ports.
func generateWaitScript(services []ServiceSpec) string {
	var ports []int32
	for _, svc := range services {
		ports = append(ports, svc.Ports...)
	}
	if len(ports) == 0 {
		return ""
	}

	var portList []string
	for _, port := range ports {
		portList = append(portList, fmt.Sprintf("%d", port))
	}
	portsStr := strings.Join(portList, " ")

	return fmt.Sprintf(`#!/bin/sh
set -e
echo "Waiting for services on ports: %s"

check_port() {
  if command -v node >/dev/null 2>&1; then
    node -e "const s=require('net').connect($1,'localhost',()=>{s.end();process.exit(0)});s.on('error',()=>process.exit(1));setTimeout(()=>process.exit(1),1000)" 2>/dev/null
  elif command -v nc >/dev/null 2>&1; then
    nc -z localhost $1 2>/dev/null
  elif command -v bash >/dev/null 2>&1; then
    bash -c "echo > /dev/tcp/localhost/$1" 2>/dev/null
  else
    python3 -c "import socket; s=socket.socket(); s.settimeout(1); s.connect(('localhost',$1)); s.close()" 2>/dev/null
  fi
}

for i in $(seq 1 60); do
  all_ready=true
  for port in %s; do
    if ! check_port $port; then
      all_ready=false
      break
    fi
  done
  if $all_ready; then
    echo "All services ready"
    exit 0
  fi
  echo "Waiting... ($i/60)"
  sleep 1
done
echo "Services failed to start within 60s"
exit 1`, portsStr, portsStr)
}

// ParseContainerPort extracts the container port from a Docker-style port spec.
func ParseContainerPort(portSpec string) (int32, error) {
	portSpec = strings.Split(portSpec, "/")[0]
	parts := strings.Split(portSpec, ":")
	portStr := parts[len(parts)-1]
	port, err := strconv.ParseInt(portStr, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid port %q: %w", portSpec, err)
	}
	return int32(port), nil
}

func sanitizeK8sName(name string) string {
	name = strings.ToLower(name)
	var b strings.Builder
	for _, c := range name {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteRune(c)
		} else if c == ' ' || c == '_' {
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
