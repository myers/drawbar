package main

import (
	"strings"
	"testing"

	"github.com/myers/drawbar/pkg/k8s"
	"github.com/myers/drawbar/pkg/types"
	"github.com/nektos/act/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

func jobContainerOf(t *testing.T, spec *model.ContainerSpec, ctx *types.EvalContext, limits corev1.ResourceRequirements) (*jobContainer, *containerSetup) {
	t.Helper()
	setup := &containerSetup{}
	jc, err := interpolateJobContainer(spec, testEvaluator(ctx), limits, setup)
	require.NoError(t, err)
	return jc, setup
}

// container.env is interpolated for the steps; a secret is allowed, since
// the values travel in the manifest Secret. options' --env sits below it.
func TestInterpolateJobContainer_Env(t *testing.T) {
	jc, setup := jobContainerOf(t, &model.ContainerSpec{
		Image: "debian",
		Env: map[string]string{
			"PLAIN":  "p",
			"TOKEN":  "${{ secrets.TOK }}",
			"MATRIX": "m-${{ matrix.v }}",
			"BOTH":   "from-env",
		},
		Options: "-e FROM_OPT=o --env BOTH=from-opt --env=EQ=1",
	}, &types.EvalContext{
		Secrets: map[string]string{"TOK": "hunter2-tok"},
		Matrix:  map[string]any{"v": "x"},
	}, corev1.ResourceRequirements{})
	assert.Equal(t, map[string]string{
		"PLAIN": "p", "TOKEN": "hunter2-tok", "MATRIX": "m-x",
		"BOTH": "from-env", "FROM_OPT": "o", "EQ": "1",
	}, jc.Env)
	assert.Empty(t, setup.warnings)
}

func TestInterpolateJobContainer_EnvExpressionError(t *testing.T) {
	_, err := interpolateJobContainer(&model.ContainerSpec{
		Image: "debian", Env: map[string]string{"X": "${{ fromJSON('no') }}"},
	}, testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "container.env.X")
}

func TestInterpolateJobContainer_UserAndWorkdir(t *testing.T) {
	jc, _ := jobContainerOf(t, &model.ContainerSpec{
		Image: "debian", Options: "--workdir /tmp --user 1000",
	}, nil, corev1.ResourceRequirements{})
	assert.Equal(t, "/tmp", jc.WorkingDir)
	assert.Equal(t, &k8s.ContainerUser{UID: 1000}, jc.User)

	jc, _ = jobContainerOf(t, &model.ContainerSpec{
		Image: "debian", Options: "-u 1000:1001 -w=/srv",
	}, nil, corev1.ResourceRequirements{})
	assert.Equal(t, &k8s.ContainerUser{UID: 1000, GID: ptr.To[int64](1001)}, jc.User)
	assert.Equal(t, "/srv", jc.WorkingDir)
}

func TestInterpolateJobContainer_BadUserOrWorkdir(t *testing.T) {
	for _, opts := range []string{"--user root", "--user 1000:staff", "--user -1", "--workdir relative"} {
		_, err := interpolateJobContainer(&model.ContainerSpec{Image: "debian", Options: opts},
			testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
		require.Error(t, err, opts)
		assert.Contains(t, err.Error(), "container.options", opts)
	}
}

// Flags that touch privileges or the host fail the task with a readable
// message, on the job container and on services alike (#27).
func TestContainerOptions_Refused(t *testing.T) {
	for _, opts := range []string{
		"--privileged",
		"--cap-add SYS_ADMIN",
		"--cap-add=NET_ADMIN",
		"--network host",
		"--net=host",
		"--pid host",
		"--ipc=host",
		"--device /dev/fuse",
		"-v /var/run/docker.sock:/var/run/docker.sock",
		"--volume=/etc:/host-etc:ro",
		"--security-opt seccomp=unconfined",
		"--userns host",
		"--uts=host",
		"--cgroupns host",
		"--gpus all",
		"--mount type=bind,source=/,target=/host",
		"--volumes-from other",
		"--device-cgroup-rule 'c 1:3 mr'",
		"--rm --privileged",
	} {
		_, err := interpolateJobContainer(&model.ContainerSpec{Image: "debian", Options: opts},
			testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
		require.Error(t, err, opts)
		assert.Contains(t, err.Error(), "container.options", opts)
		assert.Contains(t, err.Error(), "not allowed", opts)

		_, err = convertServices(map[string]*model.ContainerSpec{"db": {Image: "busybox", Options: opts}},
			testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
		require.Error(t, err, opts)
		assert.Contains(t, err.Error(), "services.db.options", opts)
	}
}

// Anything else is ignored with a warning in the job log, never silently.
func TestContainerOptions_UnknownWarned(t *testing.T) {
	_, setup := jobContainerOf(t, &model.ContainerSpec{
		Image:   "debian",
		Options: `--health-cmd "pg_isready -U postgres" --health-interval=10s --rm -it --network bridge -e NOVALUE --entrypoint /bin/sh stray`,
	}, nil, corev1.ResourceRequirements{})
	all := strings.Join(setup.warnings, "\n")
	for _, want := range []string{"--health-cmd", "--health-interval", "--rm", "-it", "--network", "NOVALUE", "--entrypoint", "stray"} {
		assert.Contains(t, all, want)
	}
	for _, w := range setup.warnings {
		assert.Contains(t, w, "container.options")
	}
	// The value of an ignored flag is not taken for a flag of its own.
	assert.NotContains(t, all, "-U is ignored")
}

// --cpus and --memory set the container's limits, capped at the configured
// ones (#5).
func TestContainerOptions_Resources(t *testing.T) {
	base := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("1Gi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse("2"),
			corev1.ResourceMemory:           resource.MustParse("4Gi"),
			corev1.ResourceEphemeralStorage: resource.MustParse("10Gi"),
		},
	}
	jc, setup := jobContainerOf(t, &model.ContainerSpec{Image: "debian", Options: "--cpus 4 --memory 512m"}, nil, base)
	cpu := jc.Resources.Limits[corev1.ResourceCPU]
	mem := jc.Resources.Limits[corev1.ResourceMemory]
	memReq := jc.Resources.Requests[corev1.ResourceMemory]
	eph := jc.Resources.Limits[corev1.ResourceEphemeralStorage]
	assert.Equal(t, "2", cpu.String(), "capped")
	assert.Equal(t, "512Mi", mem.String())
	assert.Equal(t, "512Mi", memReq.String(), "a request above the new limit is lowered")
	assert.Equal(t, "10Gi", eph.String())
	require.Len(t, setup.warnings, 1)
	assert.Contains(t, setup.warnings[0], "--cpus")
	// The configured requirements are not modified.
	baseMem := base.Limits[corev1.ResourceMemory]
	assert.Equal(t, "4Gi", baseMem.String())

	// Without configured limits the option is taken as is.
	jc, _ = jobContainerOf(t, &model.ContainerSpec{Image: "debian", Options: "--cpus=1.5 -m 1g"}, nil, corev1.ResourceRequirements{})
	cpu = jc.Resources.Limits[corev1.ResourceCPU]
	mem = jc.Resources.Limits[corev1.ResourceMemory]
	assert.Equal(t, "1500m", cpu.String())
	assert.Equal(t, "1Gi", mem.String())

	for _, opts := range []string{"--cpus lots", "--memory 12x", "--cpus 0"} {
		_, err := interpolateJobContainer(&model.ContainerSpec{Image: "debian", Options: opts},
			testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
		require.Error(t, err, opts)
	}
}

func TestInterpolateJobContainer_Volumes(t *testing.T) {
	jc, _ := jobContainerOf(t, &model.ContainerSpec{
		Image:   "debian",
		Volumes: []string{"data:/data", "/scratch", "cache:/cache-dir:ro"},
		Options: "-v more:/more",
	}, nil, corev1.ResourceRequirements{})
	assert.Equal(t, []k8s.WorkflowMount{
		{Volume: "named/data", Path: "/data"},
		{Volume: "anon/container/1", Path: "/scratch"},
		{Volume: "named/cache", Path: "/cache-dir", ReadOnly: true},
		{Volume: "named/more", Path: "/more"},
	}, jc.Mounts)

	for _, vol := range []string{"/etc:/etc", "./src:/src", "~/x:/x", "data:relative", "data:/workspace", "data:/shim/x", "data:/", "a:/b:rw:extra"} {
		_, err := interpolateJobContainer(&model.ContainerSpec{Image: "debian", Volumes: []string{vol}},
			testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
		require.Error(t, err, vol)
		assert.Contains(t, err.Error(), "container.volumes", vol)
	}
}

// credentials: become a pull secret for the image's registry; the password
// (and a username from an expression) are masked (#27).
func TestInterpolateJobContainer_Credentials(t *testing.T) {
	_, setup := jobContainerOf(t, &model.ContainerSpec{
		Image:       "fj.example.net/org/img:${{ matrix.tag }}",
		Credentials: map[string]string{"username": "${{ secrets.USER }}", "password": "${{ secrets.PASS }}"},
	}, &types.EvalContext{
		Matrix:  map[string]any{"tag": "v1"},
		Secrets: map[string]string{"USER": "robot-user", "PASS": "hunter2-pass"},
	}, corev1.ResourceRequirements{})
	assert.Equal(t, []k8s.RegistryAuth{{Registry: "fj.example.net", Username: "robot-user", Password: "hunter2-pass"}}, setup.pullAuths)
	assert.ElementsMatch(t, []string{"robot-user", "hunter2-pass"}, setup.masks)

	// A literal username is public in the workflow already.
	_, setup = jobContainerOf(t, &model.ContainerSpec{
		Image:       "debian",
		Credentials: map[string]string{"username": "me", "password": "${{ secrets.PASS }}"},
	}, &types.EvalContext{Secrets: map[string]string{"PASS": "hunter2-pass"}}, corev1.ResourceRequirements{})
	assert.Equal(t, []k8s.RegistryAuth{{Registry: k8s.DockerHubAuthKey, Username: "me", Password: "hunter2-pass"}}, setup.pullAuths)
	assert.Equal(t, []string{"hunter2-pass"}, setup.masks)

	for name, creds := range map[string]map[string]string{
		"empty password": {"username": "me", "password": "${{ secrets.MISSING }}"},
		"no password":    {"username": "me"},
		"extra key":      {"username": "me", "password": "p", "email": "e"},
	} {
		_, err := interpolateJobContainer(&model.ContainerSpec{Image: "debian", Credentials: creds},
			testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "container.credentials", name)
	}
}

// The job container's entrypoint is drawbar's shim, and its ports mean
// nothing in a pod: both are warned about, not dropped silently.
func TestInterpolateJobContainer_UnsupportedFieldsWarned(t *testing.T) {
	_, setup := jobContainerOf(t, &model.ContainerSpec{
		Image:      "debian",
		Ports:      []string{"8080"},
		Entrypoint: "/bin/sh",
		Cmd:        []string{"x"},
	}, nil, corev1.ResourceRequirements{})
	all := strings.Join(setup.warnings, "\n")
	assert.Contains(t, all, "container.ports")
	assert.Contains(t, all, "container.entrypoint")
	assert.Contains(t, all, "container.cmd")
}

// A service's entrypoint: is its command and cmd: its args, as in act; an
// --entrypoint option is one executable, as in docker (#27).
func TestConvertServices_EntrypointAndCmd(t *testing.T) {
	setup := &containerSetup{}
	result, err := convertServices(map[string]*model.ContainerSpec{
		"a": {Image: "busybox", Entrypoint: `/bin/sh -c`, Cmd: []string{"echo hi; sleep 600"}},
		"b": {Image: "busybox", Cmd: []string{"sleep", "600"}},
		"c": {Image: "busybox", Options: "--entrypoint /bin/my-server"},
		"d": {Image: "busybox", Entrypoint: `"/bin/unbalanced`},
	}, testEvaluator(nil), corev1.ResourceRequirements{}, setup)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "services.d.entrypoint")

	result, err = convertServices(map[string]*model.ContainerSpec{
		"a": {Image: "busybox", Entrypoint: `/bin/sh -c`, Cmd: []string{"echo hi; sleep 600"}},
		"b": {Image: "busybox", Cmd: []string{"sleep", "600"}},
		"c": {Image: "busybox", Options: "--entrypoint /bin/my-server"},
	}, testEvaluator(nil), corev1.ResourceRequirements{}, setup)
	require.NoError(t, err)
	require.Len(t, result, 3)
	assert.Equal(t, []string{"/bin/sh", "-c"}, result[0].Cmd)
	assert.Equal(t, []string{"echo hi; sleep 600"}, result[0].Args)
	assert.Empty(t, result[1].Cmd, "cmd: alone keeps the image's entrypoint")
	assert.Equal(t, []string{"sleep", "600"}, result[1].Args)
	assert.Equal(t, []string{"/bin/my-server"}, result[2].Cmd)
}

// A service's options map like the job container's, onto the service.
func TestConvertServices_Options(t *testing.T) {
	setup := &containerSetup{}
	base := corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")}}
	result, err := convertServices(map[string]*model.ContainerSpec{
		"db": {
			Image:   "busybox",
			Options: "--user 70 --workdir /srv -e A=1 -e B=${{ matrix.b }} --memory 256m --health-cmd true",
			Volumes: []string{"shared:/shared"},
		},
	}, testEvaluator(&types.EvalContext{Matrix: map[string]any{"b": "2"}}), base, setup)
	require.NoError(t, err)
	require.Len(t, result, 1)
	svc := result[0]
	assert.Equal(t, &k8s.ContainerUser{UID: 70}, svc.User)
	assert.Equal(t, "/srv", svc.WorkingDir)
	// Options computed from an expression may carry anything: its env
	// values go by the manifest Secret.
	assert.Empty(t, svc.Env)
	assert.Equal(t, map[string]string{"A": "1", "B": "2"}, svc.SecretEnv)
	require.NotNil(t, svc.Resources)
	mem := svc.Resources.Limits[corev1.ResourceMemory]
	assert.Equal(t, "256Mi", mem.String())
	assert.Equal(t, []k8s.WorkflowMount{{Volume: "named/shared", Path: "/shared"}}, svc.Mounts)
	require.Len(t, setup.warnings, 1)
	assert.Contains(t, setup.warnings[0], "services.db.options: --health-cmd")

	// Literal options env stays literal.
	result, err = convertServices(map[string]*model.ContainerSpec{
		"db": {Image: "busybox", Options: "-e A=1", Env: map[string]string{"A": "env"}},
	}, testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"A": "env"}, result[0].Env, "env: wins over --env")
	assert.Nil(t, result[0].Resources)
}

func TestConvertServices_OptionsSecretRefused(t *testing.T) {
	_, err := convertServices(map[string]*model.ContainerSpec{
		"db": {Image: "busybox", Options: "-e P=${{ secrets.P }}"},
	}, testEvaluator(&types.EvalContext{Secrets: map[string]string{"P": "x"}}), corev1.ResourceRequirements{}, &containerSetup{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "services.db.options")
}

func TestConvertServices_Credentials(t *testing.T) {
	setup := &containerSetup{}
	_, err := convertServices(map[string]*model.ContainerSpec{
		"a": {Image: "ghcr.io/o/a", Credentials: map[string]string{"username": "u", "password": "${{ secrets.P }}"}},
		"b": {Image: "ghcr.io/o/b", Credentials: map[string]string{"username": "u", "password": "${{ secrets.P }}"}},
	}, testEvaluator(&types.EvalContext{Secrets: map[string]string{"P": "hunter2-svc"}}), corev1.ResourceRequirements{}, setup)
	require.NoError(t, err)
	assert.Equal(t, []k8s.RegistryAuth{{Registry: "ghcr.io", Username: "u", Password: "hunter2-svc"}}, setup.pullAuths, "identical credentials are one secret")

	_, err = convertServices(map[string]*model.ContainerSpec{
		"a": {Image: "ghcr.io/o/a", Credentials: map[string]string{"username": "u"}},
	}, testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "services.a.credentials")
}

// A port published on another host port is still reached on the
// container's port in a pod: say so.
func TestConvertServices_HostPortWarned(t *testing.T) {
	setup := &containerSetup{}
	result, err := convertServices(map[string]*model.ContainerSpec{
		"db": {Image: "postgres", Ports: []string{"15432:5432", "6379", "80:80"}},
	}, testEvaluator(nil), corev1.ResourceRequirements{}, setup)
	require.NoError(t, err)
	assert.Equal(t, []int32{5432, 6379, 80}, result[0].Ports)
	require.Len(t, setup.warnings, 1)
	assert.Contains(t, setup.warnings[0], "15432")
}

func TestSplitWords(t *testing.T) {
	for in, want := range map[string][]string{
		``:                               nil,
		`  a  b `:                        {"a", "b"},
		`--health-cmd "pg_isready -U x"`: {"--health-cmd", "pg_isready -U x"},
		`-e 'A=b c' x\ y`:                {"-e", "A=b c", "x y"},
		`a"b c"d`:                        {"ab cd"},
		"a\nb\tc":                        {"a", "b", "c"},
		`""`:                             {""},
	} {
		got, err := splitWords(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{`"open`, `'open`, `trailing\`} {
		_, err := splitWords(in)
		assert.Error(t, err, in)
	}
}

func TestRegistryAuthKey(t *testing.T) {
	for image, want := range map[string]string{
		"debian":                        k8s.DockerHubAuthKey,
		"library/debian:12":             k8s.DockerHubAuthKey,
		"docker.io/library/debian":      k8s.DockerHubAuthKey,
		"index.docker.io/x/y":           k8s.DockerHubAuthKey,
		"fj.monoloco.net/chaos-inc/x:1": "fj.monoloco.net",
		"localhost:5001/x":              "localhost:5001",
		"localhost/x":                   "localhost",
		"registry:5000/x@sha256:abc":    "registry:5000",
		"myorg/myimage":                 k8s.DockerHubAuthKey,
	} {
		assert.Equal(t, want, registryAuthKey(image), image)
	}
}

// Each service is reachable by its key as a hostname, as on GitHub when the
// job runs in a container (#29). A key that isn't a hostname is normalized
// or left without one, with a warning; localhost keeps working either way.
func TestConvertServices_Hostnames(t *testing.T) {
	setup := &containerSetup{}
	result, err := convertServices(map[string]*model.ContainerSpec{
		"postgres":     {Image: "postgres"},
		"My_Cache":     {Image: "redis"},
		"my-cache":     {Image: "redis"},
		"db.internal":  {Image: "mysql"},
		"localhost":    {Image: "alpine"},
		"ip6-loopback": {Image: "alpine"},
		"-bad-":        {Image: "alpine"},
		"web":          {Image: "busybox"},
		"Web_1":        {Image: "busybox"},
	}, testEvaluator(nil), corev1.ResourceRequirements{}, setup)
	require.NoError(t, err)

	hosts := map[string]string{}
	for _, svc := range result {
		hosts[svc.Name] = svc.Hostname
	}
	assert.Equal(t, map[string]string{
		"-bad-":        "",
		"My_Cache":     "", // my-cache is a key as it is, so it wins
		"db.internal":  "",
		"ip6-loopback": "",
		"localhost":    "",
		"my-cache":     "my-cache",
		"Web_1":        "web-1",
		"postgres":     "postgres",
		"web":          "web",
	}, hosts)

	all := strings.Join(setup.warnings, "\n")
	for _, name := range []string{`"Web_1" is reached as "web-1"`, `"My_Cache"`, `"db.internal"`, `"localhost"`, `"ip6-loopback"`, `"-bad-"`} {
		assert.Contains(t, all, name)
	}
	assert.NotContains(t, all, `"postgres"`)
	assert.NotContains(t, all, `"web"`)
	assert.NotContains(t, all, `"my-cache" is`)
}

// Services share the pod's network, so two can't listen on one port: the
// task fails at once, naming both (#29).
func TestConvertServices_PortClash(t *testing.T) {
	_, err := convertServices(map[string]*model.ContainerSpec{
		"cache": {Image: "redis", Ports: []string{"6379"}},
		"queue": {Image: "redis", Ports: []string{"16379:6379/tcp"}},
	}, testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cache")
	assert.Contains(t, err.Error(), "queue")
	assert.Contains(t, err.Error(), "6379")

	// One service listing a port twice is no clash.
	result, err := convertServices(map[string]*model.ContainerSpec{
		"web": {Image: "nginx", Ports: []string{"80", "8080:80"}},
	}, testEvaluator(nil), corev1.ResourceRequirements{}, &containerSetup{})
	require.NoError(t, err)
	assert.Equal(t, []int32{80}, result[0].Ports)
}
