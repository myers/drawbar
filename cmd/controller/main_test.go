package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"connectrpc.com/connect"
	"github.com/myers/drawbar/pkg/cache"
	"github.com/myers/drawbar/pkg/config"
	"github.com/myers/drawbar/pkg/expressions"
	"github.com/myers/drawbar/pkg/k8s"
	"github.com/myers/drawbar/pkg/labels"
	"github.com/myers/drawbar/pkg/server"
	"github.com/myers/drawbar/pkg/types"
	"github.com/myers/drawbar/pkg/workflow"
	"github.com/nektos/act/pkg/exprparser"
	"github.com/nektos/act/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestCleanupOrphanedJobs(t *testing.T) {
	ctx := context.Background()
	ns := "test-ns"

	activeJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "active-job",
			Namespace: ns,
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "drawbar"},
		},
		Status: batchv1.JobStatus{Active: 1},
	}
	completedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "completed-job",
			Namespace: ns,
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "drawbar"},
		},
		Status: batchv1.JobStatus{Active: 0, Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
		}},
	}

	client := fake.NewSimpleClientset(activeJob, completedJob)
	cleanupOrphanedJobs(ctx, client, ns, nil)

	// Active job should be deleted.
	jobs, err := client.BatchV1().Jobs(ns).List(ctx, metav1.ListOptions{})
	require.NoError(t, err)

	var remaining []string
	for _, j := range jobs.Items {
		remaining = append(remaining, j.Name)
	}
	assert.Contains(t, remaining, "completed-job")
	assert.NotContains(t, remaining, "active-job")
}

func TestCleanupOrphanedJobs_NoJobs(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	// Should not panic or error.
	cleanupOrphanedJobs(ctx, client, "empty-ns", nil)
}

// TestCleanupOrphanedJobs_DeletesCachePVC covers bug 018, finding B: an
// orphaned Job's matching snapshot-cache PVC must be deleted alongside the
// Job, otherwise every controller-restart-during-task leaks a PVC.
func TestCleanupOrphanedJobs_DeletesCachePVC(t *testing.T) {
	ctx := context.Background()
	ns := "test-ns"

	activeJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "active-job",
			Namespace: ns,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "drawbar",
				"drawbar.dev/task-id":          "42",
			},
		},
		Status: batchv1.JobStatus{Active: 1},
	}
	cachePVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cache-42",
			Namespace: ns,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "drawbar",
				"drawbar.dev/task-id":          "42",
			},
		},
	}
	// Unrelated PVC — must not be touched.
	otherPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cache-7",
			Namespace: ns,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "drawbar",
				"drawbar.dev/task-id":          "7",
			},
		},
	}

	client := fake.NewSimpleClientset(activeJob, cachePVC, otherPVC)
	cleanupOrphanedJobs(ctx, client, ns, nil)

	// Job and the matching PVC are gone.
	_, err := client.BatchV1().Jobs(ns).Get(ctx, "active-job", metav1.GetOptions{})
	assert.Error(t, err)
	_, err = client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, "cache-42", metav1.GetOptions{})
	assert.Error(t, err)

	// Unrelated PVC survives.
	_, err = client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, "cache-7", metav1.GetOptions{})
	assert.NoError(t, err)
}

// TestCleanupOrphanedJobs_NoTaskIDLabel ensures we degrade gracefully when an
// older job (no drawbar.dev/task-id label) is swept — the Job still gets
// deleted; we just can't identify a PVC to clean up.
func TestCleanupOrphanedJobs_NoTaskIDLabel(t *testing.T) {
	ctx := context.Background()
	ns := "test-ns"

	activeJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "legacy-job",
			Namespace: ns,
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "drawbar"},
		},
		Status: batchv1.JobStatus{Active: 1},
	}

	client := fake.NewSimpleClientset(activeJob)
	cleanupOrphanedJobs(ctx, client, ns, nil)

	_, err := client.BatchV1().Jobs(ns).Get(ctx, "legacy-job", metav1.GetOptions{})
	assert.Error(t, err)
}

// TestCleanupOrphanedJobs_CompletedJobLeavesPVC: cleanupOrphanedJobs only
// targets unfinished Jobs (still-running orphans). A completed Job and
// its PVC are out of scope: the in-handler DeletePVC and reapCachePVCs,
// which runs after this sweep at startup (#40), are responsible for those.
func TestCleanupOrphanedJobs_CompletedJobLeavesPVC(t *testing.T) {
	ctx := context.Background()
	ns := "test-ns"

	completedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "completed-job",
			Namespace: ns,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "drawbar",
				"drawbar.dev/task-id":          "99",
			},
		},
		Status: batchv1.JobStatus{Active: 0, Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
		}},
	}
	cachePVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cache-99",
			Namespace: ns,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "drawbar",
				"drawbar.dev/task-id":          "99",
			},
		},
	}

	client := fake.NewSimpleClientset(completedJob, cachePVC)
	cleanupOrphanedJobs(ctx, client, ns, nil)

	// Both still present — out of scope for this sweep.
	_, err := client.BatchV1().Jobs(ns).Get(ctx, "completed-job", metav1.GetOptions{})
	assert.NoError(t, err)
	_, err = client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, "cache-99", metav1.GetOptions{})
	assert.NoError(t, err)
}

// probeForge answers the orphan sweep's task-state probe with a fixed
// result per task and records which tasks it was asked about.
type probeForge struct {
	results map[int64]runnerv1.Result
	asked   []int64
}

func (f *probeForge) UpdateTask(_ context.Context, req *connect.Request[runnerv1.UpdateTaskRequest]) (*connect.Response[runnerv1.UpdateTaskResponse], error) {
	id := req.Msg.GetState().GetId()
	f.asked = append(f.asked, id)
	if req.Msg.GetState().GetResult() != runnerv1.Result_RESULT_UNSPECIFIED || len(req.Msg.GetState().GetSteps()) > 0 {
		return nil, fmt.Errorf("the sweep must only probe, never report")
	}
	return connect.NewResponse(&runnerv1.UpdateTaskResponse{
		State: &runnerv1.TaskState{Id: id, Result: f.results[id]},
	}), nil
}

// A Job whose pod never became active (a quota-blocked or stuck pod) is
// unfinished too: after a restart during a task the forge cancelled, the
// sweep deletes it and its PVC, and asks the forge where the task stands
// (#30).
func TestCleanupOrphanedJobs_UnfinishedWithoutActivePod(t *testing.T) {
	ctx := context.Background()
	ns := "test-ns"
	taskLabels := func(id string) map[string]string {
		return map[string]string{"app.kubernetes.io/managed-by": "drawbar", "drawbar.dev/task-id": id}
	}
	pending := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "drawbar-run-109", Namespace: ns, Labels: taskLabels("109")},
	}
	failed := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "drawbar-run-110", Namespace: ns, Labels: taskLabels("110")},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue},
		}},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "cache-109", Namespace: ns, Labels: taskLabels("109")},
	}
	client := fake.NewSimpleClientset(pending, failed, pvc)
	forge := &probeForge{results: map[int64]runnerv1.Result{109: runnerv1.Result_RESULT_CANCELLED}}

	cleanupOrphanedJobs(ctx, client, ns, forge)

	_, err := client.BatchV1().Jobs(ns).Get(ctx, "drawbar-run-109", metav1.GetOptions{})
	assert.Error(t, err, "the unfinished Job is deleted")
	_, err = client.CoreV1().PersistentVolumeClaims(ns).Get(ctx, "cache-109", metav1.GetOptions{})
	assert.Error(t, err, "its cache PVC is deleted")
	_, err = client.BatchV1().Jobs(ns).Get(ctx, "drawbar-run-110", metav1.GetOptions{})
	assert.NoError(t, err, "a finished Job is left to its TTL")
	assert.Equal(t, []int64{109}, forge.asked)
}

// --- convertServices ---

func TestConvertServices(t *testing.T) {
	services := map[string]*model.ContainerSpec{
		"postgres": {
			Image: "postgres:16",
			Env:   map[string]string{"POSTGRES_PASSWORD": "test"},
			Ports: []string{"5432"},
			Cmd:   []string{"postgres", "-c", "log_statement=all"},
		},
		"redis": {
			Image: "redis:7",
			Ports: []string{"6379"},
		},
		"empty": nil,
		"no-image": {
			Image: "",
		},
	}

	result, err := convertServices(services, testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
	require.NoError(t, err)

	// nil and empty image should be skipped.
	assert.Len(t, result, 2)

	names := map[string]bool{}
	for _, svc := range result {
		names[svc.Name] = true
	}
	assert.True(t, names["postgres"])
	assert.True(t, names["redis"])
}

func TestConvertServices_InvalidPort(t *testing.T) {
	services := map[string]*model.ContainerSpec{
		"svc": {
			Image: "alpine",
			Ports: []string{"not-a-port", "8080"},
		},
	}
	result, err := convertServices(services, testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
	require.NoError(t, err)
	require.Len(t, result, 1)
	// Only valid port should be included.
	assert.Len(t, result[0].Ports, 1)
	assert.Equal(t, int32(8080), result[0].Ports[0])
}

// testEvaluator is the controller's evaluator over ctx (nil: empty).
func testEvaluator(ctx *types.EvalContext) *expressions.Evaluator {
	if ctx == nil {
		ctx = &types.EvalContext{}
	}
	return expressions.NewEvaluator(ctx.BuildEvalEnv())
}

// Services' image, env, ports and cmd are interpolated; every env value
// computed from an expression moves to SecretEnv, literal ones stay in Env
// (#26).
func TestConvertServices_Interpolates(t *testing.T) {
	eval := testEvaluator(&types.EvalContext{
		Matrix:  map[string]any{"pg": "16", "port": 5432},
		Inputs:  map[string]any{"mode": "fast"},
		Secrets: map[string]string{"DB_PASS": "hunter2"},
	})
	services := map[string]*model.ContainerSpec{
		"db": {
			Image: "postgres:${{ matrix.pg }}",
			Env: map[string]string{
				"POSTGRES_PASSWORD": "${{ secrets.DB_PASS }}",
				"MODE":              "m-${{ inputs.mode }}",
				"PLAIN":             "plain",
			},
			Ports: []string{"${{ matrix.port }}"},
			Cmd:   []string{"postgres", "-c", "x=${{ inputs.mode }}"},
		},
	}
	result, err := convertServices(services, eval, corev1.ResourceRequirements{}, &containerSetup{})
	require.NoError(t, err)
	require.Len(t, result, 1)
	svc := result[0]
	assert.Equal(t, "postgres:16", svc.Image)
	assert.Equal(t, map[string]string{"PLAIN": "plain"}, svc.Env)
	assert.Equal(t, map[string]string{"POSTGRES_PASSWORD": "hunter2", "MODE": "m-fast"}, svc.SecretEnv)
	assert.Equal(t, []int32{5432}, svc.Ports)
	// cmd: is the container's args, after the image's entrypoint (#27).
	assert.Equal(t, []string{"postgres", "-c", "x=fast"}, svc.Args)
	assert.Empty(t, svc.Cmd)
	// The workflow's spec is left as it was.
	assert.Equal(t, "postgres:${{ matrix.pg }}", services["db"].Image)
}

// An interpolated moby/buildkit image still gets the BuildKit defaults.
func TestConvertServices_InterpolatedBuildKitImage(t *testing.T) {
	eval := testEvaluator(&types.EvalContext{Matrix: map[string]any{"bk": "rootless"}})
	result, err := convertServices(map[string]*model.ContainerSpec{
		"bk": {Image: "moby/buildkit:${{ matrix.bk }}", Ports: []string{"1234"}},
	}, eval, corev1.ResourceRequirements{}, &containerSetup{})
	require.NoError(t, err)
	require.Len(t, result, 1)
	assert.Equal(t, "moby/buildkit:rootless", result[0].Image)
	assert.NotNil(t, result[0].SecurityContext)
}

func TestConvertServices_ExpressionError(t *testing.T) {
	_, err := convertServices(map[string]*model.ContainerSpec{
		"db": {Image: "postgres", Env: map[string]string{"X": "${{ fromJSON('nope') }}"}},
	}, testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "services.db.env.X")
}

// A secret can't be delivered to image, ports or cmd other than as a
// literal in the pod spec, so referencing one there fails the job.
func TestConvertServices_SecretOutsideEnvRefused(t *testing.T) {
	eval := testEvaluator(&types.EvalContext{Secrets: map[string]string{"S": "x"}})
	for field, spec := range map[string]*model.ContainerSpec{
		"image": {Image: "reg/${{ secrets.S }}"},
		"ports": {Image: "a", Ports: []string{"${{ secrets['S'] }}"}},
		"cmd":   {Image: "a", Cmd: []string{"run", "${{ toJSON(secrets) }}"}},
	} {
		_, err := convertServices(map[string]*model.ContainerSpec{"db": spec}, eval, corev1.ResourceRequirements{}, &containerSetup{})
		require.Error(t, err, field)
		assert.Contains(t, err.Error(), "services.db."+field, field)
		assert.Contains(t, err.Error(), "secrets", field)
	}
}

func TestReferencesSecrets(t *testing.T) {
	assert.True(t, referencesSecrets("a-${{ secrets.X }}"))
	assert.True(t, referencesSecrets("${{ toJSON(SECRETS) }}"))
	assert.False(t, referencesSecrets("org/secrets-tool:${{ matrix.v }}"))
	assert.False(t, referencesSecrets("${{ matrix.secretsauce }}"))
}

func TestInterpolateJobContainer(t *testing.T) {
	eval := testEvaluator(&types.EvalContext{Matrix: map[string]any{"deb": "trixie-slim"}})
	none := corev1.ResourceRequirements{}
	got, err := interpolateJobContainer(&model.ContainerSpec{Image: "debian:${{ matrix.deb }}"}, eval, none, &containerSetup{})
	require.NoError(t, err)
	assert.Equal(t, "debian:trixie-slim", got.Image)

	got, err = interpolateJobContainer(nil, eval, none, &containerSetup{})
	require.NoError(t, err)
	assert.Nil(t, got)

	_, err = interpolateJobContainer(&model.ContainerSpec{Image: "debian:${{ fromJSON('x') }}"}, eval, none, &containerSetup{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "container.image")

	_, err = interpolateJobContainer(&model.ContainerSpec{Image: "${{ secrets.REG }}/debian"}, eval, none, &containerSetup{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "secrets")
}

// --- buildArtifactEnv ---

func TestBuildArtifactEnv(t *testing.T) {
	t.Run("uses server URL", func(t *testing.T) {
		env := make(map[string]string)
		buildArtifactEnv(env, "https://gitea.example.com/", "")
		assert.Equal(t, "https://gitea.example.com/api/actions_pipeline/", env["ACTIONS_RUNTIME_URL"])
		assert.Equal(t, "https://gitea.example.com/", env["ACTIONS_RESULTS_URL"])
	})
	t.Run("gitCloneURL overrides", func(t *testing.T) {
		env := make(map[string]string)
		buildArtifactEnv(env, "https://public.example.com", "https://internal.example.com")
		assert.Equal(t, "https://internal.example.com/api/actions_pipeline/", env["ACTIONS_RUNTIME_URL"])
	})
}

// --- buildAptProxyEnv ---

func TestBuildAptProxyEnv(t *testing.T) {
	t.Run("populates HTTP proxy and no_proxy when URL set", func(t *testing.T) {
		env := make(map[string]string)
		buildAptProxyEnv(env, "http://apt-cache.gitea.svc:3142", nil)
		assert.Equal(t, "http://apt-cache.gitea.svc:3142", env["http_proxy"])
		assert.Equal(t, "http://apt-cache.gitea.svc:3142", env["HTTP_PROXY"])
		// HTTPS deliberately NOT proxied — apt-cacher-ng can't MITM TLS.
		assert.Empty(t, env["https_proxy"])
		assert.Empty(t, env["HTTPS_PROXY"])
		// Pin the exact no_proxy string so accidental delimiter or ordering
		// changes regress visibly. Leading-dot form gives suffix-match.
		expectedNoProxy := "localhost,127.0.0.1,.svc,.cluster.local," +
			".github.com,.githubusercontent.com," +
			".monoloco.net," +
			".docker.io,.docker.com," +
			".ghcr.io," +
			".crates.io"
		assert.Equal(t, expectedNoProxy, env["no_proxy"])
		assert.Equal(t, expectedNoProxy, env["NO_PROXY"])
	})

	// Services' hostnames resolve to the pod's loopback; through the proxy
	// they would reach nothing (#29).
	t.Run("service hostnames bypass the proxy", func(t *testing.T) {
		env := make(map[string]string)
		buildAptProxyEnv(env, "http://apt-cache.gitea.svc:3142", []string{"web", "my-db"})
		assert.True(t, strings.HasSuffix(env["no_proxy"], ",.crates.io,web,my-db"), env["no_proxy"])
		assert.Equal(t, env["no_proxy"], env["NO_PROXY"])
	})

	t.Run("noop when URL empty", func(t *testing.T) {
		env := map[string]string{"existing": "stay"}
		buildAptProxyEnv(env, "", []string{"web"})
		assert.Equal(t, "stay", env["existing"])
		assert.NotContains(t, env, "http_proxy")
		assert.NotContains(t, env, "HTTP_PROXY")
		assert.NotContains(t, env, "no_proxy")
		assert.NotContains(t, env, "NO_PROXY")
	})
}

// --- job secret scoping (#11) ---

func prTaskCtx(event, head, base string) map[string]*structpb.Value {
	ev, err := structpb.NewStruct(map[string]any{
		"pull_request": map[string]any{
			"head": map[string]any{"repo": map[string]any{"full_name": head}},
			"base": map[string]any{"repo": map[string]any{"full_name": base}},
		},
	})
	if err != nil {
		panic(err)
	}
	return map[string]*structpb.Value{
		"repository": structpb.NewStringValue("org/app"),
		"ref":        structpb.NewStringValue("refs/pull/7/head"),
		"event_name": structpb.NewStringValue(event),
		"event":      structpb.NewStructValue(ev),
	}
}

func TestJobSecretScope_Push(t *testing.T) {
	s := jobSecretScope(map[string]*structpb.Value{
		"repository": structpb.NewStringValue("org/app"),
		"ref":        structpb.NewStringValue("refs/heads/main"),
		"event_name": structpb.NewStringValue("push"),
	})
	assert.Equal(t, config.JobScope{Repo: "org/app", Ref: "refs/heads/main", Event: "push"}, s)
}

func TestJobSecretScope_PullRequestFork(t *testing.T) {
	assert.False(t, jobSecretScope(prTaskCtx("pull_request", "org/app", "org/app")).Fork, "same-repo PR")
	assert.False(t, jobSecretScope(prTaskCtx("pull_request", "Org/App", "org/app")).Fork, "names compare case-insensitively")
	assert.True(t, jobSecretScope(prTaskCtx("pull_request", "mallory/app", "org/app")).Fork)
	assert.True(t, jobSecretScope(prTaskCtx("pull_request_target", "mallory/app", "org/app")).Fork)
	assert.True(t, jobSecretScope(prTaskCtx("pull_request", "", "org/app")).Fork, "unknown head counts as a fork")
}

func TestSelectJobSecrets(t *testing.T) {
	secrets := []config.JobSecret{
		{Name: "registry", MountPath: "/run/secrets/registry", Repos: []string{"org/app"}},
		{Name: "other-repo", Repos: []string{"org/lib"}},
		{Name: "pr-ok", MountPath: "/pr", Repos: []string{"org/*"}, Events: []string{"pull_request"}},
	}

	mounts, granted, withheld := selectJobSecrets(secrets, config.JobScope{Repo: "org/app", Ref: "refs/heads/main", Event: "push"})
	assert.Equal(t, []k8s.JobSecretMount{{Name: "registry", MountPath: "/run/secrets/registry"}}, mounts)
	assert.Equal(t, []string{"registry"}, granted)
	assert.Equal(t, []string{"other-repo: repository not in repos", "pr-ok: event not in events"}, withheld)

	mounts, granted, _ = selectJobSecrets(secrets, config.JobScope{Repo: "org/app", Ref: "refs/pull/1/head", Event: "pull_request"})
	assert.Equal(t, []string{"pr-ok"}, granted)
	assert.Len(t, mounts, 1)

	mounts, granted, withheld = selectJobSecrets(secrets, config.JobScope{Repo: "org/app", Ref: "refs/pull/1/head", Event: "pull_request", Fork: true})
	assert.Empty(t, mounts, "no secret reaches a fork PR without allow_forks")
	assert.Empty(t, granted)
	assert.Contains(t, withheld, "pr-ok: pull request from a fork")

	mounts, _, _ = selectJobSecrets(nil, config.JobScope{Repo: "org/app", Event: "push"})
	assert.Nil(t, mounts)
}

// --- resolveJobImage ---

func TestResolveJobImage_FromLabels(t *testing.T) {
	l := labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")}
	image, fromWorkflow := resolveJobImage(l, []string{"ubuntu-latest"}, "")
	assert.Equal(t, "node:24", image)
	assert.False(t, fromWorkflow)
}

func TestResolveJobImage_ContainerOverride(t *testing.T) {
	l := labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")}
	image, fromWorkflow := resolveJobImage(l, []string{"ubuntu-latest"}, "custom:latest")
	assert.Equal(t, "custom:latest", image)
	assert.True(t, fromWorkflow, "container: image is the workflow's choice (#8)")
}

// --- collectSecrets ---

// --- parseTimeoutMinutes ---

func TestParseTimeoutMinutes(t *testing.T) {
	tests := []struct {
		input string
		want  float64
	}{
		{"", 0},
		{"5", 5},
		{"1.5", 1.5},
		{"0", 0},
		{"-1", 0},
		{"invalid", 0},
		{"120", 120},
		{"0.1", 0.1},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := parseTimeoutMinutes(tt.input)
			assert.InDelta(t, tt.want, got, 0.001)
		})
	}
}

func TestCollectSecrets(t *testing.T) {
	task := &runnerv1.Task{
		Secrets: map[string]string{
			"MY_SECRET": "secret-value",
		},
		Context: &structpb.Struct{
			Fields: map[string]*structpb.Value{
				"token":               structpb.NewStringValue("github-token"),
				"gitea_runtime_token": structpb.NewStringValue("runtime-token"),
			},
		},
	}

	secrets := collectSecrets(task)
	assert.Contains(t, secrets, "secret-value")
	assert.Contains(t, secrets, "github-token")
	assert.Contains(t, secrets, "runtime-token")
}

// --- healthzHandler ---
//
// Signature reminder for these tests:
//
//   healthzHandler(lastPoll, lastSuccessfulFetch, inFlight, inBackoff,
//                  pollStaleness, successFetchStaleness, capacity, onWedge)
//
// The "always idle" defaults below: inFlight=0, inBackoff=false, capacity=1.
// Tests that exercise the new guards override these explicitly.

func neverInBackoff() bool { return false }

func TestHealthzHandler_BothFresh(t *testing.T) {
	now := time.Now()
	handler := healthzHandler(
		func() time.Time { return now },
		func() time.Time { return now },
		func() int64 { return 0 },
		neverInBackoff,
		30*time.Second, 5*time.Minute, 1, nil,
	)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "ok", w.Body.String())
}

func TestHealthzHandler_NoPollYet(t *testing.T) {
	handler := healthzHandler(
		func() time.Time { return time.Time{} },
		func() time.Time { return time.Time{} },
		func() int64 { return 0 },
		neverInBackoff,
		30*time.Second, 5*time.Minute, 1, nil,
	)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHealthzHandler_StalePoll(t *testing.T) {
	stale := time.Now().Add(-time.Hour)
	now := time.Now()
	handler := healthzHandler(
		func() time.Time { return stale },
		func() time.Time { return now },
		func() int64 { return 0 },
		neverInBackoff,
		30*time.Second, 5*time.Minute, 1, nil,
	)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "poll loop stale")
}

func TestHealthzHandler_StaleSuccessfulFetch(t *testing.T) {
	now := time.Now()
	stale := time.Now().Add(-time.Hour)
	handler := healthzHandler(
		func() time.Time { return now },
		func() time.Time { return stale },
		func() int64 { return 0 },
		neverInBackoff,
		30*time.Second, 5*time.Minute, 1, nil,
	)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "successful fetch stale")
}

func TestHealthzHandler_StaleSuccessfulFetch_ZeroIgnored(t *testing.T) {
	now := time.Now()
	handler := healthzHandler(
		func() time.Time { return now },
		func() time.Time { return time.Time{} },
		func() int64 { return 0 },
		neverInBackoff,
		30*time.Second, 5*time.Minute, 1, nil,
	)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHealthzHandler_OnWedgeFiresOnce(t *testing.T) {
	stale := time.Now().Add(-time.Hour)
	now := time.Now()
	var calls atomic.Int32
	handler := healthzHandler(
		func() time.Time { return stale },
		func() time.Time { return now },
		func() int64 { return 0 },
		neverInBackoff,
		30*time.Second, 5*time.Minute, 1,
		func(_ string, _, _ time.Duration) { calls.Add(1) },
	)
	for range 5 {
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		w := httptest.NewRecorder()
		handler(w, req)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	}
	assert.Equal(t, int32(1), calls.Load())
}

func TestHealthzHandler_OnWedgeFiresForSuccessfulFetchStaleness(t *testing.T) {
	now := time.Now()
	stale := time.Now().Add(-time.Hour)
	var calls atomic.Int32
	handler := healthzHandler(
		func() time.Time { return now },
		func() time.Time { return stale },
		func() int64 { return 0 },
		neverInBackoff,
		30*time.Second, 5*time.Minute, 1,
		func(_ string, _, _ time.Duration) { calls.Add(1) },
	)
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, int32(1), calls.Load())
}

func TestHealthzHandler_OnWedgePassesKind(t *testing.T) {
	t.Run("poll", func(t *testing.T) {
		stale := time.Now().Add(-time.Hour)
		now := time.Now()
		var gotKind string
		handler := healthzHandler(
			func() time.Time { return stale },
			func() time.Time { return now },
			func() int64 { return 0 },
			neverInBackoff,
			30*time.Second, 5*time.Minute, 1,
			func(kind string, _, _ time.Duration) { gotKind = kind },
		)
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		w := httptest.NewRecorder()
		handler(w, req)
		assert.Equal(t, "poll loop", gotKind)
	})

	t.Run("successful fetch", func(t *testing.T) {
		now := time.Now()
		stale := time.Now().Add(-time.Hour)
		var gotKind string
		handler := healthzHandler(
			func() time.Time { return now },
			func() time.Time { return stale },
			func() int64 { return 0 },
			neverInBackoff,
			30*time.Second, 5*time.Minute, 1,
			func(kind string, _, _ time.Duration) { gotKind = kind },
		)
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		w := httptest.NewRecorder()
		handler(w, req)
		assert.Equal(t, "successful fetch", gotKind)
	})
}

// TestHealthzHandler_BusySuppressesStaleness covers bug 013's existing
// behavior: while a handler is in flight, the poll-staleness 503 is
// suppressed. With the bug 014 fix layered on, the same in-flight state
// also satisfies the inFlight==capacity successful-fetch suppression at
// capacity 1, so this test runs against capacity=1 and confirms BOTH
// branches stay 200 while busy and the poll-stale branch trips when idle.
func TestHealthzHandler_BusySuppressesStaleness(t *testing.T) {
	pollStale := 50 * time.Millisecond
	succStale := time.Hour
	pollT := time.Now().Add(-time.Hour)
	var inFlight atomic.Int64

	var wedgeKind string
	onWedge := func(kind string, _, _ time.Duration) { wedgeKind = kind }

	h := healthzHandler(
		func() time.Time { return pollT },
		func() time.Time { return time.Now() },
		inFlight.Load,
		neverInBackoff,
		pollStale, succStale, 1,
		onWedge,
	)

	inFlight.Store(1)
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("busy poll-stale: want 200, got %d (%q)", rec.Code, rec.Body.String())
	}
	if wedgeKind != "" {
		t.Fatalf("busy: onWedge must not fire, got %q", wedgeKind)
	}

	inFlight.Store(0)
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("idle poll-stale: want 503, got %d (%q)", rec.Code, rec.Body.String())
	}
	if wedgeKind != "poll loop" {
		t.Fatalf("idle: want wedgeKind=poll loop, got %q", wedgeKind)
	}
}

// --- New tests for bugs 014 and 015 ---

func TestHealthzHandler_BackoffSuppressesPollStaleness(t *testing.T) {
	stale := time.Now().Add(-time.Hour)
	now := time.Now()
	var inBackoff atomic.Bool
	inBackoff.Store(true)

	var wedgeKind string
	h := healthzHandler(
		func() time.Time { return stale },
		func() time.Time { return now },
		func() int64 { return 0 },
		inBackoff.Load,
		30*time.Second, 5*time.Minute, 1,
		func(kind string, _, _ time.Duration) { wedgeKind = kind },
	)
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusOK, rec.Code, "in-backoff must suppress poll-stale 503")
	assert.Equal(t, "", wedgeKind, "onWedge must not fire while in backoff")
}

func TestHealthzHandler_BackoffEndsExposesStaleness(t *testing.T) {
	stale := time.Now().Add(-time.Hour)
	now := time.Now()
	var inBackoff atomic.Bool

	var wedgeKind string
	h := healthzHandler(
		func() time.Time { return stale },
		func() time.Time { return now },
		func() int64 { return 0 },
		inBackoff.Load,
		30*time.Second, 5*time.Minute, 1,
		func(kind string, _, _ time.Duration) { wedgeKind = kind },
	)

	inBackoff.Store(true)
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusOK, rec.Code)

	inBackoff.Store(false)
	rec = httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "poll loop", wedgeKind)
}

func TestHealthzHandler_AtCapacitySuppressesSuccessfulFetch(t *testing.T) {
	cases := []struct {
		name     string
		capacity int64
	}{
		{"cap1", 1},
		{"cap2", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			stale := time.Now().Add(-time.Hour)

			var wedgeKind string
			h := healthzHandler(
				func() time.Time { return now },
				func() time.Time { return stale },
				func() int64 { return tc.capacity }, // inFlight == capacity
				neverInBackoff,
				30*time.Second, 5*time.Minute, tc.capacity,
				func(kind string, _, _ time.Duration) { wedgeKind = kind },
			)
			rec := httptest.NewRecorder()
			h(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			assert.Equal(t, http.StatusOK, rec.Code, "at-capacity must suppress successful-fetch 503")
			assert.Equal(t, "", wedgeKind)
		})
	}
}

func TestHealthzHandler_BelowCapacityExposesSuccessfulFetch(t *testing.T) {
	now := time.Now()
	stale := time.Now().Add(-time.Hour)

	var wedgeKind string
	h := healthzHandler(
		func() time.Time { return now },
		func() time.Time { return stale },
		func() int64 { return 1 }, // inFlight < capacity (capacity 2)
		neverInBackoff,
		30*time.Second, 5*time.Minute, 2,
		func(kind string, _, _ time.Duration) { wedgeKind = kind },
	)
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "successful fetch", wedgeKind)
}

func TestHealthzHandler_BothBranchesStale_PollLoopWins(t *testing.T) {
	// inFlight=0, inBackoff=false, both heartbeats stale. Poll-loop branch
	// is evaluated first and wins (matches existing dumpOnce semantics).
	stale := time.Now().Add(-time.Hour)
	var wedgeKind string
	h := healthzHandler(
		func() time.Time { return stale },
		func() time.Time { return stale },
		func() int64 { return 0 },
		neverInBackoff,
		30*time.Second, 5*time.Minute, 1,
		func(kind string, _, _ time.Duration) { wedgeKind = kind },
	)
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "poll loop", wedgeKind)
}

func TestHealthzHandler_BackoffDoesNotSuppressSuccessfulFetchStaleness(t *testing.T) {
	// During a backoff sleep, the loop is alive (inBackoff=true) so the
	// poll-staleness branch is suppressed. The successful-fetch branch is
	// NOT suppressed during backoff: if RPCs are returning errors for so
	// long that lastSuccessfulFetch is stale, the transport really is not
	// getting through and 503 is correct.
	now := time.Now()
	stale := time.Now().Add(-time.Hour)
	var inBackoff atomic.Bool
	inBackoff.Store(true)

	var wedgeKind string
	h := healthzHandler(
		func() time.Time { return now },
		func() time.Time { return stale },
		func() int64 { return 0 },
		inBackoff.Load,
		30*time.Second, 5*time.Minute, 1,
		func(kind string, _, _ time.Duration) { wedgeKind = kind },
	)
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "successful fetch", wedgeKind)
}

func TestPollStalenessThreshold(t *testing.T) {
	assert.Equal(t, 30*time.Second, pollStalenessThreshold(2*time.Second))
	assert.Equal(t, 30*time.Second, pollStalenessThreshold(time.Second))
	assert.Equal(t, 100*time.Second, pollStalenessThreshold(10*time.Second))
	assert.Equal(t, 5*time.Minute, pollStalenessThreshold(30*time.Second))
}

func TestSuccessFetchStalenessThreshold(t *testing.T) {
	// Floor of 2 minutes — successful-fetch staleness is the slower detector;
	// it should tolerate a brief outage before tripping the probe.
	assert.Equal(t, 2*time.Minute, successFetchStalenessThreshold(2*time.Second))
	assert.Equal(t, 2*time.Minute, successFetchStalenessThreshold(10*time.Second))
	// 10x interval applies above the floor.
	assert.Equal(t, 5*time.Minute, successFetchStalenessThreshold(30*time.Second))
	assert.Equal(t, 10*time.Minute, successFetchStalenessThreshold(time.Minute))
}

// --- readyzHandler ---

func TestReadyzHandler_Ready(t *testing.T) {
	var registered atomic.Bool
	registered.Store(true)
	handler := readyzHandler(&registered)

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestReadyzHandler_NotReady(t *testing.T) {
	var registered atomic.Bool
	registered.Store(false)
	handler := readyzHandler(&registered)

	req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	w := httptest.NewRecorder()
	handler(w, req)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// --- metricsHandler ---

func TestMetricsHandler(t *testing.T) {
	var active atomic.Int64
	active.Store(2)
	handler := metricsHandler(&active, 3)

	req := httptest.NewRequest(http.MethodGet, "/metrics/active-jobs", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"active":2,"capacity":3}`, w.Body.String())
}

func TestMetricsHandler_Zero(t *testing.T) {
	var active atomic.Int64
	handler := metricsHandler(&active, 1)

	req := httptest.NewRequest(http.MethodGet, "/metrics/active-jobs", nil)
	w := httptest.NewRecorder()
	handler(w, req)

	assert.JSONEq(t, `{"active":0,"capacity":1}`, w.Body.String())
}

// --- newCacheIssuer ---

// The controller no longer serves the cache (#17): it creates the shared
// key and revocation dir, and its tokens are accepted by a cache server
// started, like the cache container, from that key.
func TestNewCacheIssuer_TokensWorkAgainstCacheContainer(t *testing.T) {
	cacheDir := t.TempDir()
	cfg := config.CacheConfig{Enabled: true, Dir: cacheDir, AuthDir: t.TempDir(), ServiceName: "127.0.0.1"}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type started struct {
		h   *cache.Handler
		err error
	}
	ch := make(chan started, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	cfg.Port = uint16(port)
	go func() {
		// The cache container waits for the controller's key.
		key, err := cache.WaitForKey(ctx, cfg.KeyFile())
		if err != nil {
			ch <- started{err: err}
			return
		}
		h, err := cache.StartHandlerAuth(cacheDir, cfg.ServiceName, cfg.Port, cache.Auth{Key: key, RevokeDir: cfg.RevokeDir()})
		if err == nil {
			h.SetMaxJobBytes(1)
		}
		ch <- started{h, err}
	}()

	iss, err := newCacheIssuer(cfg, time.Hour)
	require.NoError(t, err)
	s := <-ch
	require.NoError(t, s.err)
	defer s.h.Close()

	url, release := iss.RegisterJob(cache.NewScope("org/a", "refs/heads/main", "", ""))
	assert.True(t, strings.HasPrefix(url, fmt.Sprintf("http://127.0.0.1:%d/cache/", port)), url)
	post := func() int {
		resp, err := http.Post(url+"_apis/artifactcache/caches", "application/json",
			strings.NewReader(`{"key":"k","version":"v1","cacheSize":2}`))
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusBadRequest, post(), "over the cache container's job budget")
	release()
	assert.Equal(t, http.StatusUnauthorized, post(), "revoked at task end")

	// A restarted controller reuses the key, so running jobs keep working.
	iss2, err := newCacheIssuer(cfg, time.Hour)
	require.NoError(t, err)
	url2, release2 := iss2.RegisterJob(cache.NewScope("org/a", "refs/heads/main", "", ""))
	defer release2()
	resp, err := http.Get(url2 + "_apis/artifactcache/cache?keys=k&version=v1")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
}

func TestCacheScope_FromTaskContext(t *testing.T) {
	ev, err := structpb.NewStruct(map[string]any{
		"repository": map[string]any{"default_branch": "main"},
	})
	require.NoError(t, err)
	ctx := map[string]*structpb.Value{
		"repository": structpb.NewStringValue("org/a"),
		"ref":        structpb.NewStringValue("refs/pull/3/head"),
		"base_ref":   structpb.NewStringValue("release"),
		"event":      structpb.NewStructValue(ev),
	}
	s := cacheScope(ctx)
	assert.Equal(t, "org/a", s.Repo)
	assert.Equal(t, "refs/pull/3/head", s.Ref)
	assert.Equal(t, []string{"refs/pull/3/head", "refs/heads/release", "refs/heads/main"}, s.ReadRefs)

	// No event payload: the job still reads its own ref.
	s = cacheScope(map[string]*structpb.Value{
		"repository": structpb.NewStringValue("org/a"),
		"ref":        structpb.NewStringValue("refs/heads/main"),
	})
	assert.Equal(t, []string{"refs/heads/main"}, s.ReadRefs)
}

// --- setupLogging / parseLabels ---

func TestSetupLogging(t *testing.T) {
	for _, level := range []string{"debug", "info", "warn", "error", ""} {
		logger := setupLogging(level)
		assert.NotNil(t, logger)
	}
}

func TestParseLabels(t *testing.T) {
	labels, err := parseLabels([]string{"ubuntu:docker://node:24", "self:host"})
	require.NoError(t, err)
	assert.Len(t, labels, 2)
}

func TestParseLabels_Invalid(t *testing.T) {
	_, err := parseLabels([]string{"bad:invalidscheme"})
	assert.Error(t, err)
}

// --- parseFlags ---

func TestParseFlags_Defaults(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	f, err := parseFlags(fs, []string{})
	require.NoError(t, err)
	assert.Equal(t, "config.yaml", f.ConfigPath)
	assert.Equal(t, "", f.CredentialFile)
	assert.Equal(t, "drawbar", f.SecretName)
	assert.Equal(t, "", f.SecretNamespace)
	assert.Equal(t, "", f.Kubeconfig)
	assert.Equal(t, "", f.JobNamespace)
	assert.Equal(t, "", f.BuildKitJobNamespace)
	assert.Empty(t, f.LegacyJobNamespaces)
}

func TestParseFlags_AllSet(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	f, err := parseFlags(fs, []string{
		"-config", "/etc/runner.yaml",
		"-credential-file", "/creds.json",
		"-secret-name", "my-secret",
		"-secret-namespace", "runner-ns",
		"-kubeconfig", "/home/user/.kube/config",
		"-job-namespace", "jobs",
		"-buildkit-job-namespace", "jobs-buildkit",
		"-legacy-job-namespaces", "gitea, old-jobs,,",
	})
	require.NoError(t, err)
	assert.Equal(t, "/etc/runner.yaml", f.ConfigPath)
	assert.Equal(t, "/creds.json", f.CredentialFile)
	assert.Equal(t, "my-secret", f.SecretName)
	assert.Equal(t, "runner-ns", f.SecretNamespace)
	assert.Equal(t, "/home/user/.kube/config", f.Kubeconfig)
	assert.Equal(t, "jobs", f.JobNamespace)
	assert.Equal(t, "jobs-buildkit", f.BuildKitJobNamespace)
	assert.Equal(t, []string{"gitea", "old-jobs"}, f.LegacyJobNamespaces)
}

func TestParseFlags_UnknownFlag(t *testing.T) {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	_, err := parseFlags(fs, []string{"-unknown-flag"})
	assert.Error(t, err)
}

// --- resolveNamespace ---

func TestResolveNamespace(t *testing.T) {
	assert.Equal(t, "explicit", resolveNamespace("explicit", "fallback"))
	assert.Equal(t, "fallback", resolveNamespace("", "fallback"))
}

// --- createStore ---

func TestCreateStore_FileStore(t *testing.T) {
	store := createStore("/path/to/creds.json", nil, "ns", "secret")
	_, ok := store.(*server.FileStore)
	assert.True(t, ok)
}

func TestCreateStore_SecretStore(t *testing.T) {
	k8sClient := fake.NewSimpleClientset()
	store := createStore("", k8sClient, "runner-ns", "runner-secret")
	ss, ok := store.(*server.SecretStore)
	assert.True(t, ok)
	assert.Equal(t, "runner-ns", ss.Namespace)
	assert.Equal(t, "runner-secret", ss.Name)
}

func TestCollectSecrets_NoContext(t *testing.T) {
	task := &runnerv1.Task{
		Secrets: map[string]string{"A": "val-a"},
	}
	secrets := collectSecrets(task)
	assert.Contains(t, secrets, "val-a")
}

// --- buildGitHubEnv ---

func TestBuildGitHubEnv(t *testing.T) {
	taskCtx := map[string]*structpb.Value{
		"server_url":       structpb.NewStringValue("https://gitea.example.com"),
		"repository":       structpb.NewStringValue("myorg/myrepo"),
		"repository_owner": structpb.NewStringValue("myorg"),
		"run_id":           structpb.NewStringValue("42"),
		"sha":              structpb.NewStringValue("abc123"),
		"ref":              structpb.NewStringValue("refs/heads/main"),
		"event_name":       structpb.NewStringValue("push"),
		"token":            structpb.NewStringValue("secret-token"),
	}

	env := make(map[string]string)
	buildGitHubEnv(env, taskCtx)

	assert.Equal(t, "https://gitea.example.com", env["GITHUB_SERVER_URL"])
	assert.Equal(t, "myorg/myrepo", env["GITHUB_REPOSITORY"])
	assert.Equal(t, "myorg", env["GITHUB_REPOSITORY_OWNER"])
	assert.Equal(t, "42", env["GITHUB_RUN_ID"])
	assert.Equal(t, "abc123", env["GITHUB_SHA"])
	assert.Equal(t, "refs/heads/main", env["GITHUB_REF"])
	assert.Equal(t, "push", env["GITHUB_EVENT_NAME"])
	assert.Equal(t, "secret-token", env["GITHUB_TOKEN"])
}

func TestBuildGitHubEnv_OIDC(t *testing.T) {
	taskCtx := map[string]*structpb.Value{
		"server_url":                             structpb.NewStringValue("https://gitea.example.com"),
		"forgejo_actions_id_token_request_token": structpb.NewStringValue("oidc-jwt-token"),
		"forgejo_actions_id_token_request_url":   structpb.NewStringValue("https://gitea.example.com/api/actions/_apis/pipelines/workflows/1/idtoken"),
	}

	env := make(map[string]string)
	buildGitHubEnv(env, taskCtx)

	assert.Equal(t, "oidc-jwt-token", env["ACTIONS_ID_TOKEN_REQUEST_TOKEN"])
	assert.Equal(t, "https://gitea.example.com/api/actions/_apis/pipelines/workflows/1/idtoken", env["ACTIONS_ID_TOKEN_REQUEST_URL"])
}

func TestBuildGitHubEnv_OIDC_NotPresent(t *testing.T) {
	// When Gitea doesn't inject OIDC fields (disabled or fork PR), env vars should be absent.
	taskCtx := map[string]*structpb.Value{
		"server_url": structpb.NewStringValue("https://gitea.example.com"),
		"token":      structpb.NewStringValue("test-token"),
	}

	env := make(map[string]string)
	buildGitHubEnv(env, taskCtx)

	_, hasToken := env["ACTIONS_ID_TOKEN_REQUEST_TOKEN"]
	_, hasURL := env["ACTIONS_ID_TOKEN_REQUEST_URL"]
	assert.False(t, hasToken, "OIDC token should not be set when not in context")
	assert.False(t, hasURL, "OIDC URL should not be set when not in context")
}

func TestBuildGitHubEnv_EmptyContext(t *testing.T) {
	env := make(map[string]string)
	buildGitHubEnv(env, map[string]*structpb.Value{})
	// No keys should be set for missing context values.
	assert.Empty(t, env)
}

// --- BuildKit auto-detection ---

func TestIsBuildKitImage(t *testing.T) {
	assert.True(t, isBuildKitImage("moby/buildkit:rootless"))
	assert.True(t, isBuildKitImage("moby/buildkit:latest"))
	assert.True(t, isBuildKitImage("docker.io/moby/buildkit:v0.20"))
	assert.True(t, isBuildKitImage("moby/buildkit"))
	assert.True(t, isBuildKitImage("moby/buildkit@sha256:0123456789abcdef"))
	assert.True(t, isBuildKitImage("moby/buildkit:rootless@sha256:0123456789abcdef"))
	assert.True(t, isBuildKitImage("index.docker.io/moby/buildkit:rootless"))
	assert.False(t, isBuildKitImage("postgres:16"))
	assert.False(t, isBuildKitImage("alpine"))
	// Only the real image gets the Unconfined seccomp exception: a
	// workflow must not earn it by naming any image that contains the
	// string (#6).
	assert.False(t, isBuildKitImage("evil.example/moby/buildkit:rootless"))
	assert.False(t, isBuildKitImage("docker.io/attacker/moby/buildkit"))
	assert.False(t, isBuildKitImage("moby/buildkit-evil:rootless"))
	assert.False(t, isBuildKitImage("notmoby/buildkit:rootless"))
	assert.False(t, isBuildKitImage("localhost:5000/moby/buildkit:rootless"))
}

func TestConvertServices_BuildKitAutoDetect(t *testing.T) {
	services := map[string]*model.ContainerSpec{
		"buildkit": {
			Image: "moby/buildkit:rootless",
			Ports: []string{"1234"},
		},
	}

	result, err := convertServices(services, testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
	require.NoError(t, err)
	require.Len(t, result, 1)
	svc := result[0]

	// Should have custom SecurityContext with unconfined seccomp.
	require.NotNil(t, svc.SecurityContext)
	require.NotNil(t, svc.SecurityContext.SeccompProfile)
	assert.Equal(t, corev1.SeccompProfileTypeUnconfined, svc.SecurityContext.SeccompProfile.Type)

	// AppArmor stays at runtime-default; userns isolates rootlesskit's mounts
	// from the host AppArmor profile. The nil assertion guards against
	// reintroducing the override.
	assert.Nil(t, svc.SecurityContext.AppArmorProfile, "BuildKit sidecar should not pin AppArmor (userns handles isolation)")

	// Should have SETUID+SETGID caps added.
	assert.Contains(t, svc.SecurityContext.Capabilities.Add, corev1.Capability("SETUID"))
	assert.Contains(t, svc.SecurityContext.Capabilities.Add, corev1.Capability("SETGID"))

	// Should inject --oci-worker-no-process-sandbox and --addr as Args.
	assert.Contains(t, svc.Args, "--oci-worker-no-process-sandbox")
	assert.Contains(t, svc.Args, "--addr=tcp://0.0.0.0:1234")

	// Cmd should remain empty (don't override image entrypoint).
	assert.Empty(t, svc.Cmd)
}

// The rootless image's /etc/subuid gives rootlesskit 100000:65536, outside
// a job pod's user namespace (ids 0-65535 at the kubelet's default
// idsPerPod), so newuidmap fails with EPERM (#41). The sidecar's SubIDs
// must fit inside that namespace, skip the image user's own uid 1000
// (rootlesskit maps it to root itself), and still give the build ids up
// to 65534 (nobody).
func TestConvertServices_BuildKitSubIDsFitPodUserNamespace(t *testing.T) {
	services := map[string]*model.ContainerSpec{
		"buildkit": {Image: "moby/buildkit:v0.32.2-rootless", Ports: []string{"1234"}},
	}
	result, err := convertServices(services, testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.NotEmpty(t, result[0].SubIDs)

	total := 0
	for _, line := range strings.Split(strings.TrimSpace(result[0].SubIDs), "\n") {
		f := strings.Split(line, ":")
		require.Len(t, f, 3, line)
		assert.Equal(t, "user", f[0], "the rootless image runs as user")
		start, err := strconv.Atoi(f[1])
		require.NoError(t, err)
		count, err := strconv.Atoi(f[2])
		require.NoError(t, err)
		assert.GreaterOrEqual(t, start, 1, line)
		assert.LessOrEqual(t, start+count, 65536, "%s must fit the pod's 65536 ids", line)
		assert.False(t, start <= 1000 && 1000 < start+count, "%s must not hold uid 1000", line)
		total += count
	}
	assert.Equal(t, 65534, total, "inner ids 1-65534 besides root")
}

func TestConvertServices_BuildKitNoDoubleInject(t *testing.T) {
	services := map[string]*model.ContainerSpec{
		"buildkit": {
			Image: "moby/buildkit:rootless",
			Ports: []string{"1234"},
			Cmd:   []string{"--oci-worker-no-process-sandbox"},
		},
	}

	result, err := convertServices(services, testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
	require.NoError(t, err)
	require.Len(t, result, 1)

	// cmd: is the service's args (#27), where the auto-detect looks, so
	// the flag the user set is not added again.
	count := 0
	for _, arg := range result[0].Args {
		if arg == "--oci-worker-no-process-sandbox" {
			count++
		}
	}
	assert.Equal(t, 1, count, "should not double-inject in Args")
}

func TestExtractCacheInfo_AcceptsAllShapes(t *testing.T) {
	steps := []types.StepSpec{{
		Env: map[string]string{
			"INPUT_KEY":  "k",
			"INPUT_PATH": "target\n~/.cargo/registry\n/var/cache/apt",
		},
	}}
	key, paths, _, err := extractCacheInfo(steps)
	if err != nil {
		t.Fatalf("extractCacheInfo: %v", err)
	}
	if key != "k" {
		t.Errorf("key: got %q, want %q", key, "k")
	}
	want := []string{"target", "~/.cargo/registry", "/var/cache/apt"}
	if len(paths) != len(want) {
		t.Fatalf("paths len: got %d, want %d", len(paths), len(want))
	}
	for i, p := range want {
		if paths[i] != p {
			t.Errorf("paths[%d]: got %q, want %q", i, paths[i], p)
		}
	}
}

func TestExtractCacheInfo_RejectsTraversal(t *testing.T) {
	steps := []types.StepSpec{{
		Env: map[string]string{
			"INPUT_KEY":  "k",
			"INPUT_PATH": "../escape",
		},
	}}
	_, _, _, err := extractCacheInfo(steps)
	if err == nil {
		t.Fatal("expected error for ../ traversal")
	}
}

func TestExtractCacheInfo_RejectsTraversalInMiddle(t *testing.T) {
	steps := []types.StepSpec{{
		Env: map[string]string{
			"INPUT_KEY":  "k",
			"INPUT_PATH": "good/../bad",
		},
	}}
	_, _, _, err := extractCacheInfo(steps)
	if err == nil {
		t.Fatal("expected error for embedded ../")
	}
}

func TestExtractCacheInfo_DedupesPaths(t *testing.T) {
	steps := []types.StepSpec{{
		Env: map[string]string{
			"INPUT_KEY":  "k",
			"INPUT_PATH": "target\ntarget\n~/.cargo\n~/.cargo",
		},
	}}
	_, paths, _, err := extractCacheInfo(steps)
	if err != nil {
		t.Fatalf("extractCacheInfo: %v", err)
	}
	if len(paths) != 2 {
		t.Errorf("expected dedup to 2 paths, got %d: %v", len(paths), paths)
	}
}

func TestExtractCacheInfo_NoCacheStep(t *testing.T) {
	steps := []types.StepSpec{{Env: map[string]string{}}}
	key, paths, _, err := extractCacheInfo(steps)
	if err != nil {
		t.Fatalf("extractCacheInfo: %v", err)
	}
	if key != "" || len(paths) != 0 {
		t.Errorf("expected empty result, got key=%q paths=%v", key, paths)
	}
}

// --- jobNamespaces (#18) ---

func TestJobNamespaces_ForServices(t *testing.T) {
	nss := jobNamespaces{Default: "jobs", BuildKit: "jobs-buildkit"}
	assert.Equal(t, "jobs", nss.forServices(nil))
	assert.Equal(t, "jobs", nss.forServices([]k8s.ServiceSpec{{Name: "db", Image: "postgres:16"}}))
	assert.Equal(t, "jobs-buildkit", nss.forServices([]k8s.ServiceSpec{
		{Name: "db", Image: "postgres:16"},
		{Name: "buildkit", Image: "moby/buildkit:rootless"},
	}))
	// Only the real image gets the exception, so only it moves.
	assert.Equal(t, "jobs", nss.forServices([]k8s.ServiceSpec{{Name: "bk", Image: "evil.example/moby/buildkit:rootless"}}))
	// No BuildKit namespace: BuildKit jobs stay in the job namespace.
	assert.Equal(t, "jobs", jobNamespaces{Default: "jobs"}.forServices([]k8s.ServiceSpec{{Name: "bk", Image: "moby/buildkit:rootless"}}))
}

func TestJobNamespaces_All(t *testing.T) {
	assert.Equal(t, []string{"jobs", "jobs-buildkit", "gitea"},
		jobNamespaces{Default: "jobs", BuildKit: "jobs-buildkit", Legacy: []string{"gitea", "jobs"}}.all())
	assert.Equal(t, []string{"jobs"}, jobNamespaces{Default: "jobs", BuildKit: "jobs"}.all())
}

// The snapshot cache's key and paths are read by the controller, so they
// are evaluated here, in the job's static context, though the spec itself
// stays raw for the entrypoint (#21).
func TestInterpolateCacheInputs(t *testing.T) {
	eval := expressions.NewEvaluator(&exprparser.EvaluationEnvironment{Github: &model.GithubContext{RefName: "main"}})
	steps := []types.StepSpec{
		{Script: "echo ${{ github.ref_name }}"},
		{Env: map[string]string{"INPUT_KEY": "k-${{ github.ref_name }}", "INPUT_PATH": "target", "OTHER": "${{ github.ref_name }}"}},
	}
	out := interpolateCacheInputs(steps, eval)
	key, paths, _, err := extractCacheInfo(out)
	require.NoError(t, err)
	assert.Equal(t, "k-main", key)
	assert.Equal(t, []string{"target"}, paths)
	assert.Equal(t, "${{ github.ref_name }}", out[1].Env["OTHER"])
	assert.Equal(t, "k-${{ github.ref_name }}", steps[1].Env["INPUT_KEY"], "the spec itself is untouched")
}

// The controller's own evaluation (the snapshot cache's key and paths) and
// the entrypoint's context see the matrix, strategy and inputs of the task
// (#22).
func TestBuildEvalContext_MatrixStrategyInputs(t *testing.T) {
	payload := []byte(`on:
  workflow_dispatch:
    inputs:
      who: {type: string}
jobs:
  test:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        os: [linux]
    steps:
      - run: true
`)
	ev, err := structpb.NewStruct(map[string]any{"inputs": map[string]any{"who": "octo"}})
	require.NoError(t, err)
	task := &runnerv1.Task{
		WorkflowPayload: payload,
		Context: &structpb.Struct{Fields: map[string]*structpb.Value{
			"event_name": structpb.NewStringValue("workflow_dispatch"),
			"event":      structpb.NewStructValue(ev),
		}},
	}
	parsed, err := workflow.ParseTask(task)
	require.NoError(t, err)
	evalCtx := buildEvalContext(task, parsed)
	assert.Equal(t, map[string]any{"os": "linux"}, evalCtx.Matrix)
	assert.Equal(t, map[string]any{"who": "octo"}, evalCtx.Inputs)
	assert.Equal(t, 4, evalCtx.Strategy["max-parallel"])

	steps := []types.StepSpec{{Env: map[string]string{
		"INPUT_KEY":  "k-${{ matrix.os }}-${{ inputs.who }}-${{ strategy.max-parallel }}",
		"INPUT_PATH": "target-${{ matrix.os }}",
	}}}
	key, paths, _, err := extractCacheInfo(interpolateCacheInputs(steps, expressions.NewEvaluator(evalCtx.BuildEvalEnv())))
	require.NoError(t, err)
	assert.Equal(t, "k-linux-octo-4", key)
	assert.Equal(t, []string{"target-linux"}, paths)
}

// The operator's thresholds for a stuck job pod reach the watch (#28).
func TestWatchConfig_AppliesStuckPodThresholds(t *testing.T) {
	w := watchConfig(k8s.WatchConfig{}, config.RunnerConfig{
		ImagePullTimeout: 5 * time.Minute, CrashLoopRestarts: 7, UnschedulableTimeout: 20 * time.Minute,
	})
	assert.Equal(t, k8s.DefaultWatchConfig().PollInterval, w.PollInterval)
	assert.Equal(t, 5*time.Minute, w.ImagePullTimeout)
	assert.Equal(t, int32(7), w.CrashLoopRestarts)
	assert.Equal(t, 20*time.Minute, w.UnschedulableTimeout)

	w = watchConfig(k8s.WatchConfig{PollInterval: time.Millisecond}, config.RunnerConfig{})
	assert.Equal(t, time.Millisecond, w.PollInterval)
}
