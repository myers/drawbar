package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	runnerv1 "code.gitea.io/actions-proto-go/runner/v1"
	"code.gitea.io/actions-proto-go/runner/v1/runnerv1connect"
	"connectrpc.com/connect"
	"github.com/myers/drawbar/internal/gittest"
	"github.com/myers/drawbar/pkg/actions"
	"github.com/myers/drawbar/pkg/cache"
	"github.com/myers/drawbar/pkg/config"
	"github.com/myers/drawbar/pkg/k8s"
	"github.com/myers/drawbar/pkg/labels"
	forgeserver "github.com/myers/drawbar/pkg/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// --- Mocks ---

// fakeForgejoServer creates an httptest server that handles UpdateLog and UpdateTask.
type fakeForgejoServer struct {
	mu         sync.Mutex
	logCalls   int
	logLines   []string
	taskCalls  int
	lastResult runnerv1.Result
	// cancelAfter, when set, makes the forge answer every UpdateTask
	// from that call on with the task cancelled, as Gitea and Forgejo do
	// once a run is cancelled (#30).
	cancelAfter int
}

func (f *fakeForgejoServer) serveMux(prefix string) *http.ServeMux {
	mux := http.NewServeMux()

	mux.Handle(prefix+runnerv1connect.RunnerServiceUpdateLogProcedure, connect.NewUnaryHandler(
		runnerv1connect.RunnerServiceUpdateLogProcedure,
		func(_ context.Context, req *connect.Request[runnerv1.UpdateLogRequest]) (*connect.Response[runnerv1.UpdateLogResponse], error) {
			f.mu.Lock()
			f.logCalls++
			for _, r := range req.Msg.Rows {
				f.logLines = append(f.logLines, r.GetContent())
			}
			f.mu.Unlock()
			ack := req.Msg.Index + int64(len(req.Msg.Rows))
			return connect.NewResponse(&runnerv1.UpdateLogResponse{AckIndex: ack}), nil
		},
	))

	mux.Handle(prefix+runnerv1connect.RunnerServiceUpdateTaskProcedure, connect.NewUnaryHandler(
		runnerv1connect.RunnerServiceUpdateTaskProcedure,
		func(_ context.Context, req *connect.Request[runnerv1.UpdateTaskRequest]) (*connect.Response[runnerv1.UpdateTaskResponse], error) {
			f.mu.Lock()
			f.taskCalls++
			// Only latch a terminal job result; UNSPECIFIED calls
			// include interim flushes and the bug 025 readback probe
			// the reporter sends post-Close.
			if req.Msg.State != nil && req.Msg.State.Result != runnerv1.Result_RESULT_UNSPECIFIED {
				f.lastResult = req.Msg.State.Result
			}
			resp := &runnerv1.UpdateTaskResponse{}
			if f.cancelAfter > 0 && f.taskCalls >= f.cancelAfter {
				resp.State = &runnerv1.TaskState{Id: req.Msg.GetState().GetId(), Result: runnerv1.Result_RESULT_CANCELLED}
			}
			f.mu.Unlock()
			return connect.NewResponse(resp), nil
		},
	))

	return mux
}

type mockStreamer struct {
	content string
}

func (m *mockStreamer) StreamLogs(_ context.Context, _, _, _ string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(m.content)), nil
}

// --- Integration Test ---

func TestMakeTaskHandler_RunStep_Success(t *testing.T) {
	taskID := int64(100)
	jobName := fmt.Sprintf("server-run-%d", taskID)

	// 1. Fake Forgejo server.
	fjs := &fakeForgejoServer{}
	server := httptest.NewServer(fjs.serveMux("/api/actions"))
	t.Cleanup(server.Close)
	forgejoClient := forgeserver.NewClient(server.URL, false, "uuid", "token", time.Second, 5*time.Second)

	// 2. Fake k8s client with pre-created pod.
	k8sClient := fake.NewSimpleClientset()

	// The handler creates the job, then WatchJob looks for pods with
	// label job-name=X. Wait until the job exists (bound by t.Context
	// so a slow handler can't outrun a fixed deadline), then create
	// the matching pod.
	spawnCtx := t.Context()
	go func() {
		for {
			jobs, _ := k8sClient.BatchV1().Jobs("test-ns").List(spawnCtx, metav1.ListOptions{})
			if len(jobs.Items) > 0 {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      jobName + "-pod",
						Namespace: "test-ns",
						Labels:    map[string]string{"job-name": jobs.Items[0].Name},
					},
					Status: corev1.PodStatus{
						ContainerStatuses: []corev1.ContainerStatus{
							{
								Name: "runner",
								State: corev1.ContainerState{
									// Start as Terminated so getContainerResult works
									// regardless of timing. waitForContainerRunning
									// also accepts Terminated state.
									Terminated: &corev1.ContainerStateTerminated{ExitCode: 0},
								},
							},
						},
					},
				}
				k8sClient.CoreV1().Pods("test-ns").Create(spawnCtx, pod, metav1.CreateOptions{})
				return
			}
			select {
			case <-spawnCtx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()

	// 3. Mock log streamer.
	streamer := &mockStreamer{content: "hello world\n"}

	// 4. Build task with simple workflow.
	task := &runnerv1.Task{
		Id: taskID,
		WorkflowPayload: []byte(`name: Test
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: echo "hello world"
`),
		Context: &structpb.Struct{
			Fields: map[string]*structpb.Value{
				"server_url": structpb.NewStringValue("https://server.example.com"),
				"token":      structpb.NewStringValue("test-token"),
			},
		},
		Secrets: map[string]string{},
	}

	// 5. Run handler.
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    k8sClient,
		ServerClient: forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig: k8s.WatchConfig{
			PollInterval: 20 * time.Millisecond,
			Streamer:     streamer,
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)

	// 6. Verify.
	// Job should have been created.
	jobs, err := k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.NotEmpty(t, jobs.Items, "k8s job should be created")

	// Forgejo should have received log and task updates.
	fjs.mu.Lock()
	assert.Greater(t, fjs.logCalls, 0, "should have sent logs")
	assert.Greater(t, fjs.taskCalls, 0, "should have sent task updates")
	assert.Equal(t, runnerv1.Result_RESULT_SUCCESS, fjs.lastResult)
	fjs.mu.Unlock()
}

// TestMakeTaskHandler_SecretsStayOutOfJobSpec: the task's secrets and the
// forge token reach the pod through the manifest Secret, and nothing in the
// Job object carries them. Reading jobs or pods must not reveal them (#7).
func TestMakeTaskHandler_SecretsStayOutOfJobSpec(t *testing.T) {
	env := newHandlerTestEnv(t)
	env.spawnPod("test-ns", 30)

	const secretValue = "s3cr3t-value-for-issue-7"
	const forgeToken = "forge-token-for-issue-7"
	taskCtx := defaultTaskContext()
	taskCtx.Fields["token"] = structpb.NewStringValue(forgeToken)
	task := &runnerv1.Task{
		Id: 30,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: echo "${{ secrets.MY_SECRET }}"
`),
		Context: taskCtx,
		Secrets: map[string]string{"MY_SECRET": secretValue},
	}

	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig:  defaultWatchConfig(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)
	env.assertResult(runnerv1.Result_RESULT_SUCCESS)

	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, jobs.Items, 1)
	jobJSON, err := json.Marshal(jobs.Items[0])
	require.NoError(t, err)
	assert.NotContains(t, string(jobJSON), secretValue)
	assert.NotContains(t, string(jobJSON), forgeToken)

	manifest := manifestJSON(t, env, "test-ns", 30)
	assert.Contains(t, manifest, secretValue)
	assert.Contains(t, manifest, forgeToken)
}

// Debug mode (#39): ACTIONS_STEP_DEBUG=true as a variable sets
// RUNNER_DEBUG=1 for every step; without it RUNNER_DEBUG is unset.
func TestMakeTaskHandler_DebugModeSetsRunnerDebug(t *testing.T) {
	for _, c := range []struct {
		id   int64
		vars map[string]string
		want bool
	}{
		{31, map[string]string{"ACTIONS_STEP_DEBUG": "true"}, true},
		{32, nil, false},
	} {
		env := newHandlerTestEnv(t)
		env.spawnPod("test-ns", c.id)
		task := &runnerv1.Task{
			Id: c.id,
			WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: echo "$RUNNER_DEBUG"
`),
			Context: defaultTaskContext(),
			Vars:    c.vars,
		}
		handler := makeTaskHandler(TaskHandlerConfig{
			K8sClient:    env.k8sClient,
			ServerClient: env.forgejoClient,
			Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
			Namespace:    "test-ns",
			Timeout:      5 * time.Minute,
			WatchConfig:  defaultWatchConfig(),
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		handler(ctx, task)
		cancel()
		env.assertResult(runnerv1.Result_RESULT_SUCCESS)

		var manifest struct {
			BaseEnv map[string]string `json:"baseEnv"`
		}
		require.NoError(t, json.Unmarshal([]byte(manifestJSON(t, env, "test-ns", c.id)), &manifest))
		v, ok := manifest.BaseEnv["RUNNER_DEBUG"]
		if c.want {
			assert.Equal(t, "1", v)
		} else {
			assert.False(t, ok, "RUNNER_DEBUG set without debug mode")
		}
	}
}

// The values of the job secrets a job is granted, and the forge's secrets,
// are masked in its log along with their encoded forms (#14).
func TestMakeTaskHandler_MasksJobSecretsAndEncodings(t *testing.T) {
	env := newHandlerTestEnv(t)
	env.spawnPod("test-ns", 31)

	const forgeSecret = "forge-secret-for-issue-14"
	const fileSecret = "file-mounted-secret-for-issue-14"
	const pem = "-----BEGIN KEY-----\nline-one-of-the-key\nline-two-of-the-key\n-----END KEY-----\n"
	_, err := env.k8sClient.CoreV1().Secrets("test-ns").Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "registry", Namespace: "test-ns"},
		Data:       map[string][]byte{"token": []byte(fileSecret), "key.pem": []byte(pem)},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	jobOutput := strings.Join([]string{
		"raw " + forgeSecret,
		"b64 " + b64(forgeSecret),
		"file " + fileSecret,
		"file-b64 " + b64(fileSecret),
		"file-url " + url.QueryEscape("x="+fileSecret+"&y"),
		strings.TrimSuffix(pem, "\n"),
		"pem-b64 " + b64(pem),
	}, "\n") + "\n"

	taskCtx := defaultTaskContext()
	taskCtx.Fields["event_name"] = structpb.NewStringValue("push")
	task := &runnerv1.Task{
		Id: 31,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: echo hi
`),
		Context: taskCtx,
		Secrets: map[string]string{"MY_SECRET": forgeSecret},
	}
	watch := defaultWatchConfig()
	watch.Streamer = &mockStreamer{content: jobOutput}
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig:  watch,
		JobSecrets: []config.JobSecret{
			{Name: "registry", MountPath: "/run/secrets/registry", Repos: []string{"myorg/myrepo"}},
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)
	env.assertResult(runnerv1.Result_RESULT_SUCCESS)

	env.fjs.mu.Lock()
	logText := strings.Join(env.fjs.logLines, "\n")
	env.fjs.mu.Unlock()
	for _, leak := range []string{forgeSecret, b64(forgeSecret), fileSecret, b64(fileSecret), url.QueryEscape(fileSecret),
		"line-one-of-the-key", "line-two-of-the-key", "BEGIN KEY", b64(pem)[:20]} {
		assert.NotContains(t, logText, leak)
	}
	for _, want := range []string{"raw ***", "b64 ***", "file ***", "file-b64 ***", "file-url x%3D***%26y", "pem-b64 ***"} {
		assert.Contains(t, logText, want)
	}
}

// A granted job secret the controller cannot read is one it cannot mask:
// the job fails before it is created.
func TestMakeTaskHandler_UnreadableJobSecretFailsJob(t *testing.T) {
	env := newHandlerTestEnv(t)
	taskCtx := defaultTaskContext()
	taskCtx.Fields["event_name"] = structpb.NewStringValue("push")
	task := &runnerv1.Task{
		Id: 32,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: echo hi
`),
		Context: taskCtx,
	}
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig:  defaultWatchConfig(),
		JobSecrets: []config.JobSecret{
			{Name: "missing", MountPath: "/run/secrets/missing", Repos: []string{"myorg/myrepo"}},
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)
	env.assertResult(runnerv1.Result_RESULT_FAILURE)

	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Items)
	env.fjs.mu.Lock()
	assert.Contains(t, strings.Join(env.fjs.logLines, "\n"), `job secret "missing"`)
	env.fjs.mu.Unlock()
}

func TestMakeTaskHandler_InvalidWorkflow(t *testing.T) {
	fjs := &fakeForgejoServer{}
	server := httptest.NewServer(fjs.serveMux("/api/actions"))
	t.Cleanup(server.Close)
	forgejoClient := forgeserver.NewClient(server.URL, false, "uuid", "token", time.Second, 5*time.Second)

	task := &runnerv1.Task{
		Id:              1,
		WorkflowPayload: []byte("not valid yaml ["),
		Context: &structpb.Struct{
			Fields: map[string]*structpb.Value{},
		},
	}

	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    fake.NewSimpleClientset(),
		ServerClient: forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
	})

	handler(context.Background(), task)

	// Should report failure.
	fjs.mu.Lock()
	assert.Equal(t, runnerv1.Result_RESULT_FAILURE, fjs.lastResult)
	fjs.mu.Unlock()
}

func TestMakeTaskHandler_NoSteps(t *testing.T) {
	fjs := &fakeForgejoServer{}
	server := httptest.NewServer(fjs.serveMux("/api/actions"))
	t.Cleanup(server.Close)
	forgejoClient := forgeserver.NewClient(server.URL, false, "uuid", "token", time.Second, 5*time.Second)

	// Workflow whose only step neither runs nor uses anything → no steps.
	task := &runnerv1.Task{
		Id: 2,
		WorkflowPayload: []byte(`name: Test
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - name: nothing to do
`),
		Context: &structpb.Struct{
			Fields: map[string]*structpb.Value{},
		},
	}

	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    fake.NewSimpleClientset(),
		ServerClient: forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
	})

	handler(context.Background(), task)

	fjs.mu.Lock()
	assert.Equal(t, runnerv1.Result_RESULT_FAILURE, fjs.lastResult)
	fjs.mu.Unlock()
}

func TestMakeTaskHandler_IfFalseStep(t *testing.T) {
	// Step with if: "false" should be included in manifest but skipped at runtime.
	env := newHandlerTestEnv(t)
	env.spawnPod("test-ns", 3)

	task := &runnerv1.Task{
		Id: 3,
		WorkflowPayload: []byte(`name: Test
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: echo "skipped"
        if: "false"
`),
		Context: defaultTaskContext(),
		Secrets: map[string]string{},
	}

	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig:  defaultWatchConfig(),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)

	// Job should be created (step included), result depends on entrypoint skipping it.
	env.assertResult(runnerv1.Result_RESULT_SUCCESS)
}

// --- Helper for handler tests ---

// handlerTestEnv sets up the common infrastructure for a makeTaskHandler test.
type handlerTestEnv struct {
	t             *testing.T
	fjs           *fakeForgejoServer
	forgejoClient *forgeserver.Client
	k8sClient     *fake.Clientset
	server        *httptest.Server
}

func newHandlerTestEnv(t *testing.T) *handlerTestEnv {
	t.Helper()
	fjs := &fakeForgejoServer{}
	server := httptest.NewServer(fjs.serveMux("/api/actions"))
	t.Cleanup(server.Close)
	return &handlerTestEnv{
		t:             t,
		fjs:           fjs,
		forgejoClient: forgeserver.NewClient(server.URL, false, "uuid", "token", time.Second, 5*time.Second),
		k8sClient:     fake.NewSimpleClientset(),
		server:        server,
	}
}

// spawnPod polls the fake clientset for a Job in ns, then creates a
// matching Pod (terminated, exit 0) so WatchJob's pod-wait can
// progress. Bound by t.Context() — auto-cancelled at test cleanup —
// so a slow handler (e.g. git-cloning an action on a contended CI
// runner) can't outrun a hardcoded iteration cap. Same shape as
// production's pkg/k8s.waitForPod.
func (e *handlerTestEnv) spawnPod(ns string, taskID int64) {
	e.t.Helper()
	ctx := e.t.Context()
	go func() {
		for {
			jobs, _ := e.k8sClient.BatchV1().Jobs(ns).List(ctx, metav1.ListOptions{})
			if len(jobs.Items) > 0 {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: fmt.Sprintf("server-run-%d-pod", taskID), Namespace: ns,
						Labels: map[string]string{"job-name": jobs.Items[0].Name},
					},
					Status: corev1.PodStatus{
						ContainerStatuses: []corev1.ContainerStatus{{
							Name:  "runner",
							State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
						}},
					},
				}
				e.k8sClient.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{})
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
}

func (e *handlerTestEnv) assertResult(expected runnerv1.Result) {
	e.t.Helper()
	e.fjs.mu.Lock()
	defer e.fjs.mu.Unlock()
	assert.Equal(e.t, expected, e.fjs.lastResult)
}

func defaultTaskContext() *structpb.Struct {
	return &structpb.Struct{
		Fields: map[string]*structpb.Value{
			"server_url": structpb.NewStringValue("https://server.example.com"),
			"token":      structpb.NewStringValue("test-token"),
			"repository": structpb.NewStringValue("myorg/myrepo"),
			"run_id":     structpb.NewStringValue("1"),
			"ref":        structpb.NewStringValue("refs/heads/main"),
			"sha":        structpb.NewStringValue("abc123"),
		},
	}
}

func defaultWatchConfig() k8s.WatchConfig {
	return k8s.WatchConfig{
		PollInterval: 20 * time.Millisecond,
		Streamer:     &mockStreamer{content: ""},
	}
}

// manifestJSON reads the manifest the handler stored in the task's manifest
// Secret, owned by the Job it created (#7).
func manifestJSON(t *testing.T, env *handlerTestEnv, ns string, taskID int64) string {
	t.Helper()
	secret, err := env.k8sClient.CoreV1().Secrets(ns).Get(context.Background(), k8s.ManifestSecretName(taskID), metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, secret.OwnerReferences, 1)
	assert.Equal(t, "Job", secret.OwnerReferences[0].Kind)
	assert.Equal(t, fmt.Sprintf("drawbar-run-%d", taskID), secret.OwnerReferences[0].Name)
	return string(secret.Data[k8s.ManifestKey])
}

// --- Action step (with pre-cached action) ---

func TestMakeTaskHandler_ActionStep(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	env := newHandlerTestEnv(t)
	env.spawnPod("test-ns", 20)

	cacheDir := t.TempDir()
	actionCache := actions.NewActionCache(cacheDir)

	baseDir, _, _ := setupActionRepo(t, "myorg", "my-action", map[string]string{
		"action.yml": `name: my-action
description: test
runs:
  using: node20
  main: index.js
`,
	})

	task := &runnerv1.Task{
		Id: 20,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: myorg/my-action@main
`),
		Context: defaultTaskContext(),
		Secrets: map[string]string{},
	}

	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		ActionsURL:   gittest.Serve(t, baseDir).URL,
		ActionCache:  actionCache,
		WatchConfig:  defaultWatchConfig(),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)

	env.assertResult(runnerv1.Result_RESULT_SUCCESS)

	// Verify the job manifest uses direct exec (Args) for node actions,
	// not shell mode (Script), to preserve hyphenated INPUT_ env vars.
	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, jobs.Items)
	manifest := manifestJSON(t, env, "test-ns", 20)
	// The manifest should contain "args":["node","/actions/..."] for the node action step.
	assert.Contains(t, manifest, `"args":["node"`)
	// And should NOT contain a non-empty "command" for the action step (Script mode).
	// The only "command" should be empty for the action step.
}

// TestMakeTaskHandler_ActionSourceIsJobScoped: the job log records the
// commit each action resolved to, and the job downloads the action through
// its own cache token, which dies with the task (#9).
func TestMakeTaskHandler_ActionSourceIsJobScoped(t *testing.T) {
	env := newHandlerTestEnv(t)
	env.spawnPod("test-ns", 21)

	cacheDir := t.TempDir()
	cacheHandler, err := cache.StartHandler(cacheDir, "127.0.0.1", 0)
	require.NoError(t, err)
	t.Cleanup(func() { cacheHandler.Close() })

	baseDir, _, _ := setupActionRepo(t, "myorg", "my-action", map[string]string{
		"action.yml": "name: my-action\nruns:\n  using: node20\n  main: index.js\n",
	})
	git := gittest.Serve(t, baseDir)

	task := &runnerv1.Task{
		Id: 21,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: myorg/my-action@main
`),
		Context: defaultTaskContext(),
		Secrets: map[string]string{},
	}
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		ActionsURL:   git.URL,
		ActionCache:  actions.NewActionCache(cacheDir),
		CacheHandler: cacheHandler,
		WatchConfig:  defaultWatchConfig(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)
	env.assertResult(runnerv1.Result_RESULT_SUCCESS)

	var m struct {
		Actions []struct {
			Dir string `json:"dir"`
			URL string `json:"url"`
		} `json:"actions"`
	}
	require.NoError(t, json.Unmarshal([]byte(manifestJSON(t, env, "test-ns", 21)), &m))
	require.Len(t, m.Actions, 1)
	a := m.Actions[0]
	assert.Regexp(t, `^http://127\.0\.0\.1:\d+/cache/[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+/_apis/actions/`+a.Dir+`/tar$`, a.URL)

	resp, err := http.Get(a.URL)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "the token is revoked when the task ends")

	env.fjs.mu.Lock()
	logs := strings.Join(env.fjs.logLines, "\n")
	env.fjs.mu.Unlock()
	assert.Regexp(t, `Action myorg/my-action@main: `+regexp.QuoteMeta(git.URL)+`/myorg/my-action\.git at commit [0-9a-f]{40}`, logs)
}

// TestMakeTaskHandler_AutoStepIDIndexesByWorkflowPosition asserts that auto
// step IDs ("step-N") track the position of the step in the *workflow*'s
// steps: array, not the cumulative count of expanded specs. A composite
// action that expands to N specs must not shift the auto ID of the next
// workflow step. Bug 022 / Finding A.
func TestMakeTaskHandler_AutoStepIDIndexesByWorkflowPosition(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	env := newHandlerTestEnv(t)
	env.spawnPod("test-ns", 22)

	cacheDir := t.TempDir()
	actionCache := actions.NewActionCache(cacheDir)

	// Composite action that expands to 3 run: steps.
	baseDir, _, _ := setupActionRepo(t, "myorg", "trio", map[string]string{
		"action.yml": `name: trio
runs:
  using: composite
  steps:
    - run: echo one
      shell: bash
    - run: echo two
      shell: bash
    - run: echo three
      shell: bash
`,
	})

	task := &runnerv1.Task{
		Id: 22,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: myorg/trio@main
      - run: echo after
`),
		Context: defaultTaskContext(),
		Secrets: map[string]string{},
	}

	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		ActionsURL:   gittest.Serve(t, baseDir).URL,
		ActionCache:  actionCache,
		WatchConfig:  defaultWatchConfig(),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)

	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, jobs.Items)

	var m struct {
		Steps []struct {
			ID string `json:"id"`
		} `json:"steps"`
	}
	require.NoError(t, json.Unmarshal([]byte(manifestJSON(t, env, "test-ns", 22)), &m))
	require.Len(t, m.Steps, 4, "3 composite expansions + 1 trailing run")

	// First workflow step expands to step-0, step-0-1, step-0-2.
	assert.Equal(t, "step-0", m.Steps[0].ID)
	assert.Equal(t, "step-0-1", m.Steps[1].ID)
	assert.Equal(t, "step-0-2", m.Steps[2].ID)
	// The trailing run: step is the *second* workflow step, so step-1
	// (not step-3, which is what the buggy len(steps)-based ID would give).
	assert.Equal(t, "step-1", m.Steps[3].ID)
}

// --- Services ---

func TestMakeTaskHandler_WithServices(t *testing.T) {
	env := newHandlerTestEnv(t)
	env.spawnPod("test-ns", 30)

	task := &runnerv1.Task{
		Id: 30,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    services:
      postgres:
        image: postgres:16
        ports:
          - 5432:5432
    steps:
      - run: echo "with services"
`),
		Context: defaultTaskContext(),
		Secrets: map[string]string{},
	}

	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig:  defaultWatchConfig(),
		ServiceResources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("8Gi"),
		}},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)

	env.assertResult(runnerv1.Result_RESULT_SUCCESS)

	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, jobs.Items)
	initContainers := jobs.Items[0].Spec.Template.Spec.InitContainers
	var hasService bool
	for _, c := range initContainers {
		if strings.HasPrefix(c.Name, "svc-") {
			hasService = true
			assert.Equal(t, "postgres:16", c.Image)
			mem := c.Resources.Limits[corev1.ResourceMemory]
			assert.Equal(t, int64(8)<<30, mem.Value(), "the service carries the service cap")
		}
	}
	assert.True(t, hasService, "should have a service init container")
}

// --- Unsupported action reference ---

func TestMakeTaskHandler_UnsupportedAction(t *testing.T) {
	env := newHandlerTestEnv(t)

	task := &runnerv1.Task{
		Id: 40,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: not-an-action-ref
`),
		Context: defaultTaskContext(),
		Secrets: map[string]string{},
	}

	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
	})

	handler(context.Background(), task)

	// An unparseable action reference fails the job instead of being
	// skipped (#20).
	env.assertResult(runnerv1.Result_RESULT_FAILURE)
}

// --- BuildKit sidecar ---

func TestMakeTaskHandler_BuildKitSidecar(t *testing.T) {
	env := newHandlerTestEnv(t)
	env.spawnPod("test-ns", 50)

	task := &runnerv1.Task{
		Id: 50,
		WorkflowPayload: []byte(`name: Build Image
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    services:
      buildkit:
        image: moby/buildkit:rootless
        ports:
          - 1234
    steps:
      - run: buildctl --addr tcp://localhost:1234 build --frontend dockerfile.v0
`),
		Context: defaultTaskContext(),
		Secrets: map[string]string{},
	}

	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig:  defaultWatchConfig(),
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)

	env.assertResult(runnerv1.Result_RESULT_SUCCESS)

	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.NotEmpty(t, jobs.Items)

	initContainers := jobs.Items[0].Spec.Template.Spec.InitContainers

	// Find the BuildKit sidecar.
	var buildkitContainer *corev1.Container
	for i, c := range initContainers {
		if c.Name == "svc-buildkit" {
			buildkitContainer = &initContainers[i]
			break
		}
	}
	require.NotNil(t, buildkitContainer, "should have svc-buildkit init container")
	assert.Equal(t, "moby/buildkit:rootless", buildkitContainer.Image)

	// Sidecar should have RestartPolicy Always.
	require.NotNil(t, buildkitContainer.RestartPolicy)
	assert.Equal(t, corev1.ContainerRestartPolicyAlways, *buildkitContainer.RestartPolicy)

	// Sidecar should have unconfined seccomp + SETUID/SETGID caps (needed for rootless BuildKit).
	require.NotNil(t, buildkitContainer.SecurityContext)
	require.NotNil(t, buildkitContainer.SecurityContext.SeccompProfile)
	assert.Equal(t, corev1.SeccompProfileTypeUnconfined, buildkitContainer.SecurityContext.SeccompProfile.Type)
	// AppArmor stays at runtime-default; userns isolates rootlesskit's mounts
	// from the host AppArmor profile. The nil assertion guards against
	// reintroducing the override.
	assert.Nil(t, buildkitContainer.SecurityContext.AppArmorProfile, "BuildKit sidecar should not pin AppArmor (userns handles isolation)")
	assert.True(t, *buildkitContainer.SecurityContext.AllowPrivilegeEscalation)
	assert.Contains(t, buildkitContainer.SecurityContext.Capabilities.Add, corev1.Capability("SETUID"))
	assert.Contains(t, buildkitContainer.SecurityContext.Capabilities.Add, corev1.Capability("SETGID"))

	// Sidecar should have --oci-worker-no-process-sandbox as an argument
	// (not command override, so the image entrypoint is preserved).
	assert.Contains(t, buildkitContainer.Args, "--oci-worker-no-process-sandbox")
	// Should expose TCP listener for the declared port.
	assert.Contains(t, buildkitContainer.Args, "--addr=tcp://0.0.0.0:1234")

	// Wait-for-services should probe port 1234.
	var waitContainer *corev1.Container
	for i, c := range initContainers {
		if c.Name == "wait-for-services" {
			waitContainer = &initContainers[i]
			break
		}
	}
	require.NotNil(t, waitContainer, "should have wait-for-services")
	assert.Contains(t, waitContainer.Args[0], "1234")

	// Runner container should retain hardened security context (no unconfined seccomp).
	runner := jobs.Items[0].Spec.Template.Spec.Containers[0]
	assert.Equal(t, "runner", runner.Name)
	assert.Nil(t, runner.SecurityContext.SeccompProfile)
}

// --- Shutdown recovery test ---

// blockingStreamer returns a reader that blocks on Read until ctx is cancelled.
type blockingStreamer struct{}

func (blockingStreamer) StreamLogs(ctx context.Context, _, _, _ string) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	go func() {
		<-ctx.Done()
		pw.CloseWithError(ctx.Err())
	}()
	return pr, nil
}

func TestMakeTaskHandler_ShutdownRecovery_ReportsFailureAndDeletesJob(t *testing.T) {
	taskID := int64(200)
	jobName := fmt.Sprintf("server-run-%d", taskID)

	// 1. Fake Forgejo server.
	fjs := &fakeForgejoServer{}
	server := httptest.NewServer(fjs.serveMux("/api/actions"))
	t.Cleanup(server.Close)
	forgejoClient := forgeserver.NewClient(server.URL, false, "uuid", "token", time.Second, 5*time.Second)

	// 2. Fake k8s client; create a pod for the job once it appears so
	//    waitForContainerRunning unblocks and we get into the streaming phase
	//    where the blocking streamer can be cancelled.
	k8sClient := fake.NewSimpleClientset()
	spawnCtx := t.Context()
	go func() {
		for {
			jobs, _ := k8sClient.BatchV1().Jobs("test-ns").List(spawnCtx, metav1.ListOptions{})
			if len(jobs.Items) > 0 {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      jobName + "-pod",
						Namespace: "test-ns",
						Labels:    map[string]string{"job-name": jobs.Items[0].Name},
					},
					Status: corev1.PodStatus{
						ContainerStatuses: []corev1.ContainerStatus{
							{
								Name:  "runner",
								State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
							},
						},
					},
				}
				k8sClient.CoreV1().Pods("test-ns").Create(spawnCtx, pod, metav1.CreateOptions{})
				return
			}
			select {
			case <-spawnCtx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()

	// 3. Build task with a single step.
	task := &runnerv1.Task{
		Id: taskID,
		WorkflowPayload: []byte(`name: Test
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: sleep 60
`),
		Context: &structpb.Struct{
			Fields: map[string]*structpb.Value{
				"server_url": structpb.NewStringValue("https://server.example.com"),
				"token":      structpb.NewStringValue("test-token"),
			},
		},
		Secrets: map[string]string{},
	}

	// 4. Run handler with a ctx that gets cancelled mid-execution to
	//    simulate poller.Shutdown's jobsCtx cancellation.
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    k8sClient,
		ServerClient: forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig: k8s.WatchConfig{
			PollInterval: 20 * time.Millisecond,
			Streamer:     blockingStreamer{},
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel after a brief delay to let the handler get into WatchJob.
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()

	done := make(chan struct{})
	go func() {
		handler(ctx, task)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not return after ctx cancel")
	}

	// 5. Verify: forge received a final UpdateTask with RESULT_FAILURE.
	fjs.mu.Lock()
	assert.Greater(t, fjs.taskCalls, 0, "should have sent task updates")
	assert.Equal(t, runnerv1.Result_RESULT_FAILURE, fjs.lastResult,
		"recovery branch should report RESULT_FAILURE")
	fjs.mu.Unlock()

	// 6. Verify: k8s Job was deleted.
	jobs, err := k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Items, "recovery branch should delete the k8s Job")
}

// recordingCache is a cacheRegistrar that records whether the job's cache
// token was released.
type recordingCache struct {
	mu       sync.Mutex
	released bool
}

func (c *recordingCache) RegisterJob(cache.Scope, ...string) (string, func()) {
	return "http://cache.example/cache/tok", func() {
		c.mu.Lock()
		c.released = true
		c.mu.Unlock()
	}
}

// A run cancelled on the forge stops its Job: the handler deletes it,
// reports CANCELLED with the logs so far, releases the cache token and
// returns, freeing its capacity slot (#30). The handler's own ctx is not
// cancelled: this isn't a controller shutdown.
func TestMakeTaskHandler_ServerCancelDeletesJob(t *testing.T) {
	taskID := int64(300)
	env := newHandlerTestEnv(t)
	env.fjs.cancelAfter = 3

	go func() {
		ctx := t.Context()
		for {
			jobs, _ := env.k8sClient.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			if len(jobs.Items) > 0 {
				env.k8sClient.CoreV1().Pods("test-ns").Create(ctx, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: fmt.Sprintf("drawbar-run-%d-pod", taskID), Namespace: "test-ns",
						Labels: map[string]string{"job-name": jobs.Items[0].Name},
					},
					Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
						Name: "runner", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}}},
				}, metav1.CreateOptions{})
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()

	rc := &recordingCache{}
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		CacheHandler: rc,
		WatchConfig: k8s.WatchConfig{
			PollInterval: 20 * time.Millisecond,
			Streamer:     blockingStreamer{},
		},
	})

	task := &runnerv1.Task{
		Id: taskID,
		WorkflowPayload: []byte(`name: Test
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - run: sleep 600
`),
		Context: defaultTaskContext(),
		Secrets: map[string]string{},
	}

	done := make(chan struct{})
	start := time.Now()
	go func() {
		handler(context.Background(), task)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not return after the forge cancelled the task")
	}
	assert.Less(t, time.Since(start), 8*time.Second)

	env.assertResult(runnerv1.Result_RESULT_CANCELLED)

	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Items, "a cancelled task's Job is deleted")

	rc.mu.Lock()
	assert.True(t, rc.released, "the cache token is released")
	rc.mu.Unlock()

	env.fjs.mu.Lock()
	assert.Contains(t, strings.Join(env.fjs.logLines, "\n"), "cancelled")
	env.fjs.mu.Unlock()
}

// A job pod that can't make progress (here: a service whose image can't
// be pulled) fails the task with the kubelet's reason and deletes the Job
// at once, instead of holding its requests until activeDeadlineSeconds
// (#28).
func TestMakeTaskHandler_StuckPodFailsAndDeletesJob(t *testing.T) {
	taskID := int64(301)
	env := newHandlerTestEnv(t)

	go func() {
		ctx := t.Context()
		for {
			jobs, _ := env.k8sClient.BatchV1().Jobs("test-ns").List(ctx, metav1.ListOptions{})
			if len(jobs.Items) > 0 {
				env.k8sClient.CoreV1().Pods("test-ns").Create(ctx, &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: fmt.Sprintf("drawbar-run-%d-pod", taskID), Namespace: "test-ns",
						Labels: map[string]string{"job-name": jobs.Items[0].Name},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodPending,
						InitContainerStatuses: []corev1.ContainerStatus{{
							Name: "svc-db", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
								Reason: "ImagePullBackOff", Message: `Back-off pulling image "postgres:no-such-tag"`,
							}},
						}},
					},
				}, metav1.CreateOptions{})
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()

	rc := &recordingCache{}
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		CacheHandler: rc,
		WatchConfig: k8s.WatchConfig{
			PollInterval:     20 * time.Millisecond,
			Streamer:         blockingStreamer{},
			ImagePullTimeout: 100 * time.Millisecond,
		},
	})

	task := &runnerv1.Task{
		Id: taskID,
		WorkflowPayload: []byte(`name: Test
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    services:
      db:
        image: postgres:no-such-tag
    steps:
      - run: echo hi
`),
		Context: defaultTaskContext(),
		Secrets: map[string]string{},
	}

	done := make(chan struct{})
	go func() {
		handler(context.Background(), task)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not give up on the stuck pod")
	}

	env.assertResult(runnerv1.Result_RESULT_FAILURE)

	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Items, "a stuck task's Job is deleted")

	rc.mu.Lock()
	assert.True(t, rc.released, "the cache token is released")
	rc.mu.Unlock()

	env.fjs.mu.Lock()
	logs := strings.Join(env.fjs.logLines, "\n")
	env.fjs.mu.Unlock()
	assert.Contains(t, logs, "svc-db")
	assert.Contains(t, logs, "ImagePullBackOff")
	assert.Contains(t, logs, "postgres:no-such-tag")
}

// --- Git helpers ---

func setupActionRepo(t *testing.T, org, repo string, files map[string]string) (string, string, string) {
	t.Helper()
	baseDir := t.TempDir()
	repoDir := filepath.Join(baseDir, org, repo+".git")
	workDir := filepath.Join(t.TempDir(), "work")
	require.NoError(t, os.MkdirAll(workDir, 0o755))
	gitRun(t, workDir, "git", "init", "-b", "main")
	gitRun(t, workDir, "git", "config", "user.email", "test@test.com")
	gitRun(t, workDir, "git", "config", "user.name", "Test")
	for name, content := range files {
		path := filepath.Join(workDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	}
	gitRun(t, workDir, "git", "add", ".")
	gitRun(t, workDir, "git", "commit", "-m", "init")
	require.NoError(t, os.MkdirAll(filepath.Dir(repoDir), 0o755))
	gitRun(t, "", "git", "clone", "--bare", workDir, repoDir)
	return baseDir, org, repo
}

func gitRun(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s %v failed:\n%s", name, args, string(out))
}

// A BuildKit job runs in the BuildKit namespace, and every other job in the
// job namespace, which can then enforce Pod Security baseline (#18).
func TestMakeTaskHandler_BuildKitJobNamespace(t *testing.T) {
	for _, tc := range []struct {
		name, service, wantNS string
	}{
		{"buildkit", "moby/buildkit:rootless", "jobs-buildkit"},
		{"postgres", "postgres:16", "jobs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newHandlerTestEnv(t)
			env.spawnPod(tc.wantNS, 51)
			task := &runnerv1.Task{
				Id: 51,
				WorkflowPayload: []byte(`name: Build
on: [push]
jobs:
  build:
    runs-on: ubuntu-latest
    services:
      svc:
        image: ` + tc.service + `
        ports:
          - 1234
    steps:
      - run: echo hi
`),
				Context: defaultTaskContext(),
				Secrets: map[string]string{},
			}
			handler := makeTaskHandler(TaskHandlerConfig{
				K8sClient:         env.k8sClient,
				ServerClient:      env.forgejoClient,
				Labels:            labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
				Namespace:         "jobs",
				BuildKitNamespace: "jobs-buildkit",
				Timeout:           5 * time.Minute,
				WatchConfig:       defaultWatchConfig(),
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			handler(ctx, task)
			env.assertResult(runnerv1.Result_RESULT_SUCCESS)

			for _, ns := range []string{"jobs", "jobs-buildkit"} {
				jobs, err := env.k8sClient.BatchV1().Jobs(ns).List(context.Background(), metav1.ListOptions{})
				require.NoError(t, err)
				if ns == tc.wantNS {
					assert.Len(t, jobs.Items, 1, "job in %s", ns)
				} else {
					assert.Empty(t, jobs.Items, "job in %s", ns)
				}
				secrets, err := env.k8sClient.CoreV1().Secrets(ns).List(context.Background(), metav1.ListOptions{})
				require.NoError(t, err)
				assert.Equal(t, ns == tc.wantNS, len(secrets.Items) == 1, "manifest Secret in %s", ns)
			}
		})
	}
}

// The job's container: and services: are interpolated before the Job is
// built (#26): a matrix image tag reaches the runner (pulled Always, as
// the workflow's choice), a service's image is interpolated, and a
// service env value from a secret reaches it through the manifest Secret,
// never the Job.
func TestMakeTaskHandler_InterpolatesContainerAndServices(t *testing.T) {
	env := newHandlerTestEnv(t)
	env.spawnPod("test-ns", 60)
	const secretValue = "s3cr3t-for-issue-26"
	task := &runnerv1.Task{
		Id: 60,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    strategy:
      matrix:
        deb: [trixie-slim]
        pg: ["16"]
    container:
      image: debian:${{ matrix.deb }}
    services:
      db:
        image: postgres:${{ matrix.pg }}-alpine
        env:
          POSTGRES_PASSWORD: ${{ secrets.DB_PASS }}
        ports:
          - 5432
    steps:
      - run: echo hi
`),
		Context: defaultTaskContext(),
		Secrets: map[string]string{"DB_PASS": secretValue},
	}
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig:  defaultWatchConfig(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)
	env.assertResult(runnerv1.Result_RESULT_SUCCESS)

	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, jobs.Items, 1)
	spec := jobs.Items[0].Spec.Template.Spec
	assert.Equal(t, "debian:trixie-slim", spec.Containers[0].Image)
	assert.Equal(t, corev1.PullAlways, spec.Containers[0].ImagePullPolicy)

	var svc *corev1.Container
	for i := range spec.InitContainers {
		if spec.InitContainers[i].Name == "svc-db" {
			svc = &spec.InitContainers[i]
		}
	}
	require.NotNil(t, svc)
	assert.Equal(t, "postgres:16-alpine", svc.Image)
	require.Len(t, svc.Env, 1)
	ref := svc.Env[0].ValueFrom.SecretKeyRef
	require.NotNil(t, ref)

	jobJSON, err := json.Marshal(jobs.Items[0])
	require.NoError(t, err)
	assert.NotContains(t, string(jobJSON), secretValue)
	assert.NotContains(t, string(jobJSON), base64.StdEncoding.EncodeToString([]byte(secretValue)))

	secret, err := env.k8sClient.CoreV1().Secrets("test-ns").Get(context.Background(), ref.Name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, secretValue, string(secret.Data[ref.Key]))
}

// An expression in container: or services: that doesn't evaluate fails
// the task, naming the field, before any Job is created (#26).
func TestMakeTaskHandler_ContainerExpressionErrorFailsBeforeJob(t *testing.T) {
	env := newHandlerTestEnv(t)
	task := &runnerv1.Task{
		Id: 61,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    container:
      image: debian:${{ fromJSON('not json') }}
    steps:
      - run: echo hi
`),
		Context: defaultTaskContext(),
	}
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig:  defaultWatchConfig(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)
	env.assertResult(runnerv1.Result_RESULT_FAILURE)

	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Items)
	env.fjs.mu.Lock()
	defer env.fjs.mu.Unlock()
	assert.Contains(t, strings.Join(env.fjs.logLines, "\n"), "container.image")
}

// The job container's env:, options and credentials: and a service's
// entrypoint: reach the pod (#27): env through the manifest Secret below
// the job's env:, credentials through a pull Secret the pod references,
// none of their values in the Job; what isn't mapped is warned about in
// the job log.
func TestMakeTaskHandler_ContainerFields(t *testing.T) {
	env := newHandlerTestEnv(t)
	env.spawnPod("test-ns", 62)
	const (
		envSecret  = "hunter2-container-env"
		pullSecret = "hunter2-registry-pass"
	)
	task := &runnerv1.Task{
		Id: 62,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    env:
      SHARED: from-job
    container:
      image: fj.example.net/org/private:1
      env:
        FROM_CONTAINER: ${{ secrets.ENV_SECRET }}
        SHARED: from-container
      options: --workdir /tmp --user 1000 --health-cmd true
      credentials:
        username: robot
        password: ${{ secrets.PULL_PASS }}
    services:
      echo:
        image: busybox
        entrypoint: /bin/sh -c
        cmd: ["echo hi; sleep 600"]
    steps:
      - run: echo hi
`),
		Context: defaultTaskContext(),
		Secrets: map[string]string{"ENV_SECRET": envSecret, "PULL_PASS": pullSecret},
	}
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig:  defaultWatchConfig(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)
	env.assertResult(runnerv1.Result_RESULT_SUCCESS)

	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, jobs.Items, 1)
	job := jobs.Items[0]
	spec := job.Spec.Template.Spec
	runner := spec.Containers[0]
	assert.Equal(t, "/tmp", runner.WorkingDir)
	require.NotNil(t, runner.SecurityContext.RunAsUser)
	assert.Equal(t, int64(1000), *runner.SecurityContext.RunAsUser)
	var svc *corev1.Container
	for i := range spec.InitContainers {
		if spec.InitContainers[i].Name == "svc-echo" {
			svc = &spec.InitContainers[i]
		}
	}
	require.NotNil(t, svc)
	assert.Equal(t, []string{"/bin/sh", "-c"}, svc.Command)
	assert.Equal(t, []string{"echo hi; sleep 600"}, svc.Args)

	jobJSON, err := json.Marshal(job)
	require.NoError(t, err)
	for _, v := range []string{envSecret, pullSecret} {
		assert.NotContains(t, string(jobJSON), v)
		assert.NotContains(t, string(jobJSON), base64.StdEncoding.EncodeToString([]byte(v)))
	}

	require.Equal(t, []corev1.LocalObjectReference{{Name: "drawbar-pull-62-0"}}, spec.ImagePullSecrets)
	pull, err := env.k8sClient.CoreV1().Secrets("test-ns").Get(context.Background(), "drawbar-pull-62-0", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, corev1.SecretTypeDockerConfigJson, pull.Type)
	require.Len(t, pull.OwnerReferences, 1)
	assert.Equal(t, job.Name, pull.OwnerReferences[0].Name)
	assert.Contains(t, string(pull.Data[corev1.DockerConfigJsonKey]), `"fj.example.net"`)
	assert.Contains(t, string(pull.Data[corev1.DockerConfigJsonKey]), pullSecret)

	var manifest struct {
		BaseEnv map[string]string `json:"baseEnv"`
	}
	require.NoError(t, json.Unmarshal([]byte(manifestJSON(t, env, "test-ns", 62)), &manifest))
	assert.Equal(t, envSecret, manifest.BaseEnv["FROM_CONTAINER"])
	assert.Equal(t, "from-job", manifest.BaseEnv["SHARED"], "the job's env: wins over container.env")

	env.fjs.mu.Lock()
	defer env.fjs.mu.Unlock()
	assert.Contains(t, strings.Join(env.fjs.logLines, "\n"), "Warning: container.options: --health-cmd true is ignored")
}

// An option that would give the pod privileges fails the task with a
// readable message before any Job exists (#27).
func TestMakeTaskHandler_PrivilegedOptionRefused(t *testing.T) {
	env := newHandlerTestEnv(t)
	task := &runnerv1.Task{
		Id: 63,
		WorkflowPayload: []byte(`name: CI
on: [push]
jobs:
  test:
    runs-on: ubuntu-latest
    container:
      image: debian
      options: --privileged
    steps:
      - run: echo hi
`),
		Context: defaultTaskContext(),
	}
	handler := makeTaskHandler(TaskHandlerConfig{
		K8sClient:    env.k8sClient,
		ServerClient: env.forgejoClient,
		Labels:       labels.Labels{labels.MustParse("ubuntu-latest:docker://node:24")},
		Namespace:    "test-ns",
		Timeout:      5 * time.Minute,
		WatchConfig:  defaultWatchConfig(),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler(ctx, task)
	env.assertResult(runnerv1.Result_RESULT_FAILURE)

	jobs, err := env.k8sClient.BatchV1().Jobs("test-ns").List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, jobs.Items)
	env.fjs.mu.Lock()
	defer env.fjs.mu.Unlock()
	assert.Contains(t, strings.Join(env.fjs.logLines, "\n"), "container.options: --privileged is not allowed")
}
