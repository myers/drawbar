package main

import (
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/myers/drawbar/pkg/expressions"
	"github.com/myers/drawbar/pkg/k8s"
	"github.com/nektos/act/pkg/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// The job's container: and services: become pod containers (#26, #27).
// Every field is either mapped onto the pod, refused with a task failure
// that says why (privileges, the host), or ignored with a warning in the
// job log. Nothing is dropped silently.

// containerSetup collects what converting container: and services: yields
// besides the containers themselves.
type containerSetup struct {
	// warnings go to the job log, one line each.
	warnings []string
	// masks are credential values for the log masker (#14).
	masks []string
	// pullAuths are the distinct credentials: blocks, one pull Secret each.
	pullAuths []k8s.RegistryAuth
}

func (s *containerSetup) warnf(format string, args ...any) {
	s.warnings = append(s.warnings, fmt.Sprintf(format, args...))
}

func (s *containerSetup) addPullAuth(a k8s.RegistryAuth) {
	for _, have := range s.pullAuths {
		if have == a {
			return
		}
	}
	s.pullAuths = append(s.pullAuths, a)
}

// jobContainer is the job's container: as the runner container runs it.
type jobContainer struct {
	Image string
	// Env is container.env over options' --env, interpolated. It reaches
	// every step through the manifest's base env, below the job's env:, as
	// on GitHub; a value from an expression never lands in the pod spec.
	Env        map[string]string
	User       *k8s.ContainerUser
	WorkingDir string
	// Resources are the runner's: the configured ones with --cpus and
	// --memory applied, capped at them.
	Resources corev1.ResourceRequirements
	Mounts    []k8s.WorkflowMount
}

// interpolateJobContainer interpolates the job's container: (#26) and maps
// it onto the runner container (#27). runner is the configured runner
// resources. It returns nil for a job without container:.
func interpolateJobContainer(container *model.ContainerSpec, eval *expressions.Evaluator, runner corev1.ResourceRequirements, setup *containerSetup) (*jobContainer, error) {
	if container == nil {
		return nil, nil
	}
	const field = "container"
	image, err := interpolateField(eval, field+".image", container.Image)
	if err != nil {
		return nil, err
	}
	out := &jobContainer{Image: image, Resources: runner}

	opts, err := parseContainerOptions(eval, field, container.Options, setup)
	if err != nil {
		return nil, err
	}
	if opts.entrypoint != nil {
		setup.warnf("%s.options: --entrypoint is ignored: drawbar runs the steps in the job container", field)
	}
	if err := opts.apply(field, &out.User, &out.WorkingDir, &out.Resources, setup); err != nil {
		return nil, err
	}

	// The values all travel in the manifest Secret, so container.env may
	// use secrets.
	for _, e := range opts.env {
		if out.Env == nil {
			out.Env = map[string]string{}
		}
		out.Env[e.name] = e.value
	}
	for k, v := range container.Env {
		val, err := eval.InterpolateStrict(v)
		if err != nil {
			return nil, fmt.Errorf("%s.env.%s: %w", field, k, err)
		}
		if out.Env == nil {
			out.Env = map[string]string{}
		}
		out.Env[k] = val
	}

	out.Mounts, err = convertVolumes(eval, field, "container", append(append([]string{}, container.Volumes...), opts.volumes...), true)
	if err != nil {
		return nil, err
	}

	if container.Credentials != nil {
		auth, err := pullAuth(eval, field, image, container.Credentials, setup)
		if err != nil {
			return nil, err
		}
		setup.addPullAuth(auth)
	}

	if len(container.Ports) > 0 {
		setup.warnf("%s.ports is ignored: the job container shares the pod's network with the services", field)
	}
	if container.Entrypoint != "" {
		setup.warnf("%s.entrypoint is ignored: drawbar runs the steps in the job container", field)
	}
	if len(container.Cmd) > 0 || container.Args != "" {
		setup.warnf("%s.cmd is ignored: drawbar runs the steps in the job container", field)
	}
	return out, nil
}

// convertServices interpolates the job's services: (#26) and converts them
// into k8s ServiceSpecs, in name order. Image, ports, cmd, entrypoint,
// options and volumes are evaluated into the pod spec, so they may not
// reference secrets. Env values computed from an expression go to
// SecretEnv, which reaches the container from the task's manifest Secret:
// telling whether an expression yields a secret (secrets.X, secrets['X'],
// toJSON(secrets), a need's output) isn't worth the risk, and a literal
// value is already public in the workflow file. Credentials go to pull
// Secrets (#27). serviceResources is the configured cap for each service.
func convertServices(services map[string]*model.ContainerSpec, eval *expressions.Evaluator, serviceResources corev1.ResourceRequirements, setup *containerSetup) ([]k8s.ServiceSpec, error) {
	names := make([]string, 0, len(services))
	for name := range services {
		names = append(names, name)
	}
	sort.Strings(names)
	var result []k8s.ServiceSpec
	for _, name := range names {
		spec := services[name]
		if spec == nil {
			continue
		}
		field := "services." + name
		image, err := interpolateField(eval, field+".image", spec.Image)
		if err != nil {
			return nil, err
		}
		// An image that evaluates empty means no service, as on GitHub.
		if image == "" {
			continue
		}
		svc := k8s.ServiceSpec{Name: name, Image: image}
		setEnv := func(k, v string, secret bool) {
			if secret {
				if svc.SecretEnv == nil {
					svc.SecretEnv = map[string]string{}
				}
				svc.SecretEnv[k] = v
				delete(svc.Env, k)
				return
			}
			if svc.Env == nil {
				svc.Env = map[string]string{}
			}
			svc.Env[k] = v
			delete(svc.SecretEnv, k)
		}

		opts, err := parseContainerOptions(eval, field, spec.Options, setup)
		if err != nil {
			return nil, err
		}
		// options' --env sits below env:.
		for _, e := range opts.env {
			setEnv(e.name, e.value, opts.computed)
		}
		for k, v := range spec.Env {
			if !strings.Contains(v, "${{") {
				setEnv(k, v, false)
				continue
			}
			out, err := eval.InterpolateStrict(v)
			if err != nil {
				return nil, fmt.Errorf("%s.env.%s: %w", field, k, err)
			}
			setEnv(k, out, true)
		}

		resources := serviceResources
		if err := opts.apply(field, &svc.User, &svc.WorkingDir, &resources, setup); err != nil {
			return nil, err
		}
		if opts.cpus != "" || opts.memory != "" {
			svc.Resources = &resources
		}

		// entrypoint: is the container's command and cmd: its args, as in
		// act; an --entrypoint option is a single executable, as in docker.
		if spec.Entrypoint != "" {
			ep, err := interpolateField(eval, field+".entrypoint", spec.Entrypoint)
			if err != nil {
				return nil, err
			}
			if svc.Cmd, err = splitWords(ep); err != nil {
				return nil, fmt.Errorf("%s.entrypoint: %w", field, err)
			}
		} else if opts.entrypoint != nil {
			svc.Cmd = []string{*opts.entrypoint}
		}
		for _, c := range spec.Cmd {
			out, err := interpolateField(eval, field+".cmd", c)
			if err != nil {
				return nil, err
			}
			svc.Args = append(svc.Args, out)
		}
		if spec.Args != "" {
			setup.warnf("%s.args is ignored: use cmd", field)
		}

		for _, p := range spec.Ports {
			portStr, err := interpolateField(eval, field+".ports", p)
			if err != nil {
				return nil, err
			}
			port, err := k8s.ParseContainerPort(portStr)
			if err != nil {
				setup.warnf("%s.ports: %q is ignored: %v", field, portStr, err)
				continue
			}
			if host := hostPort(portStr); host != "" && host != strconv.Itoa(int(port)) {
				setup.warnf("%s.ports: %q is reached on port %d: services share the pod's network, so host port %s is not published", field, portStr, port, host)
			}
			// Listing a port twice ("80", "8080:80") still opens it once.
			if !slices.Contains(svc.Ports, port) {
				svc.Ports = append(svc.Ports, port)
			}
		}

		svc.Mounts, err = convertVolumes(eval, field, field, append(append([]string{}, spec.Volumes...), opts.volumes...), false)
		if err != nil {
			return nil, err
		}

		if spec.Credentials != nil {
			auth, err := pullAuth(eval, field, image, spec.Credentials, setup)
			if err != nil {
				return nil, err
			}
			setup.addPullAuth(auth)
		}

		if isBuildKitImage(svc.Image) {
			applyBuildKitDefaults(&svc)
		}
		result = append(result, svc)
	}
	if err := checkPortClashes(result); err != nil {
		return nil, err
	}
	assignHostnames(result, setup)
	return result, nil
}

// checkPortClashes fails a job whose services declare the same port (#29).
// Services are sidecars sharing the pod's network namespace, so the second
// to bind a port would crash-loop; better to say so before any pod exists.
// Ports compare by number: drawbar opens every service port as TCP.
func checkPortClashes(services []k8s.ServiceSpec) error {
	owner := map[int32]string{}
	for _, svc := range services {
		for _, port := range svc.Ports {
			if first, ok := owner[port]; ok {
				return fmt.Errorf("services %s and %s both listen on port %d: services share the job pod's network, so each port can serve one service only", first, svc.Name, port)
			}
			owner[port] = svc.Name
		}
	}
	return nil
}

// hostLabel is a hostname the pod's hostAliases accept: one DNS-1123 label.
var hostLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// reservedHosts are the names kubelet writes into every pod's /etc/hosts
// besides the pod's own; a service must not shadow them.
var reservedHosts = []string{"localhost", "ip6-localhost", "ip6-loopback", "ip6-localnet", "ip6-mcastprefix", "ip6-allnodes", "ip6-allrouters"}

// assignHostnames sets each service's Hostname, the name its key is
// reached by, as on GitHub when the job runs in a container (#29): the
// builder maps them to 127.0.0.1, since services share the pod's network.
// A key that is a hostname as it is keeps it and wins over one normalized
// to it (lowercased, _ to -). A key with a dot could shadow a real host
// the job needs (the forge, the cache, a proxy), so it gets none, nor
// does a reserved name or one no normalization makes a hostname; each
// such service is reached at localhost only, with a warning.
func assignHostnames(services []k8s.ServiceSpec, setup *containerSetup) {
	taken := map[string]bool{}
	for i := range services {
		name := services[i].Name
		if hostLabel.MatchString(name) && !slices.Contains(reservedHosts, name) {
			services[i].Hostname = name
			taken[name] = true
		}
	}
	for i := range services {
		svc := &services[i]
		if svc.Hostname != "" {
			continue
		}
		field := "services." + svc.Name
		norm := strings.ReplaceAll(strings.ToLower(svc.Name), "_", "-")
		switch {
		case strings.Contains(svc.Name, "."):
			setup.warnf("%s: %q is not usable as a hostname: a name with a dot could shadow a real host; reach the service at localhost", field, svc.Name)
		case slices.Contains(reservedHosts, norm):
			setup.warnf("%s: %q is not usable as a hostname: it would shadow the pod's own %s; reach the service at localhost", field, svc.Name, norm)
		case !hostLabel.MatchString(norm):
			setup.warnf("%s: %q is not usable as a hostname (letters, digits and - only, 63 at most, no - at either end); reach the service at localhost", field, svc.Name)
		case taken[norm]:
			setup.warnf("%s: %q would be reached as %q, which another service already has; reach the service at localhost", field, svc.Name, norm)
		default:
			svc.Hostname = norm
			taken[norm] = true
			setup.warnf("%s: %q is reached as %q: hostnames are lowercase, with - for _", field, svc.Name, norm)
		}
	}
}

// hostPort returns the host port of a docker port spec, "" if it has none.
func hostPort(spec string) string {
	parts := strings.Split(strings.Split(spec, "/")[0], ":")
	if len(parts) < 2 {
		return ""
	}
	return parts[len(parts)-2]
}

// pullAuth interpolates a credentials: block into the pull credential for
// image's registry. Like act, it takes exactly a username and a password,
// neither empty. The password is masked in the job log, and so is a
// username from an expression; a literal one is public in the workflow.
func pullAuth(eval *expressions.Evaluator, field, image string, creds map[string]string, setup *containerSetup) (k8s.RegistryAuth, error) {
	field += ".credentials"
	for k := range creds {
		if k != "username" && k != "password" {
			return k8s.RegistryAuth{}, fmt.Errorf("%s: unknown key %q, only username and password", field, k)
		}
	}
	var vals [2]string
	for i, k := range []string{"username", "password"} {
		raw, ok := creds[k]
		if !ok {
			return k8s.RegistryAuth{}, fmt.Errorf("%s: %s is required", field, k)
		}
		v, err := eval.InterpolateStrict(raw)
		if err != nil {
			return k8s.RegistryAuth{}, fmt.Errorf("%s.%s: %w", field, k, err)
		}
		if v == "" {
			return k8s.RegistryAuth{}, fmt.Errorf("%s.%s is empty", field, k)
		}
		vals[i] = v
		if k == "password" || strings.Contains(raw, "${{") {
			setup.masks = append(setup.masks, v)
		}
	}
	return k8s.RegistryAuth{Registry: registryAuthKey(image), Username: vals[0], Password: vals[1]}, nil
}

// registryAuthKey is the dockerconfigjson "auths" key the kubelet matches
// image against: its registry host, or Docker Hub's key. As in docker, the
// first path component is a registry only if it has a dot or a port, or
// is localhost.
func registryAuthKey(image string) string {
	first, _, ok := strings.Cut(image, "/")
	if !ok || !strings.ContainsAny(first, ".:") && first != "localhost" {
		return k8s.DockerHubAuthKey
	}
	switch first {
	case "docker.io", "index.docker.io", "registry-1.docker.io":
		return k8s.DockerHubAuthKey
	}
	return first
}

// drawbarPaths are where drawbar mounts its own volumes in the runner.
var drawbarPaths = []string{"/workspace", "/shim", "/actions", "/cache", "/drawbar-manifest"}

// convertVolumes maps volumes: entries (and -v options) onto emptyDirs.
// A named volume ("name:/path[:ro]") is shared by every container that
// names it; an anonymous one ("/path") is the container's own. A host
// path is refused: a job pod never mounts the node's filesystem. owner
// keys anonymous volumes; runner reserves drawbar's own mount points.
func convertVolumes(eval *expressions.Evaluator, field, owner string, vols []string, runner bool) ([]k8s.WorkflowMount, error) {
	field += ".volumes"
	var out []k8s.WorkflowMount
	for i, raw := range vols {
		v, err := interpolateField(eval, field, raw)
		if err != nil {
			return nil, err
		}
		parts := strings.Split(v, ":")
		m := k8s.WorkflowMount{Volume: fmt.Sprintf("anon/%s/%d", owner, i)}
		switch len(parts) {
		case 1:
			m.Path = parts[0]
		case 2, 3:
			src := parts[0]
			if src == "" || strings.HasPrefix(src, "/") || strings.HasPrefix(src, ".") || strings.HasPrefix(src, "~") {
				return nil, fmt.Errorf("%s: %q is not allowed: job pods can't mount host paths; use a named volume (name:/path)", field, v)
			}
			m.Volume = "named/" + src
			m.Path = parts[1]
			if len(parts) == 3 {
				switch parts[2] {
				case "ro":
					m.ReadOnly = true
				case "rw":
				default:
					return nil, fmt.Errorf("%s: %q: unsupported mode %q, only ro or rw", field, v, parts[2])
				}
			}
		default:
			return nil, fmt.Errorf("%s: %q is not name:/path[:ro]", field, v)
		}
		if !path.IsAbs(m.Path) || path.Clean(m.Path) == "/" {
			return nil, fmt.Errorf("%s: %q: the mount path must be absolute and not /", field, v)
		}
		m.Path = path.Clean(m.Path)
		if runner {
			for _, p := range drawbarPaths {
				if m.Path == p || strings.HasPrefix(m.Path, p+"/") {
					return nil, fmt.Errorf("%s: %q: %s is drawbar's", field, v, p)
				}
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// containerOptions is what an options: string asks for that drawbar maps.
type containerOptions struct {
	user, workdir string
	entrypoint    *string
	env           []envOption
	cpus, memory  string
	volumes       []string
	// computed is whether the string held an expression: its env values
	// may then carry anything, and go by the manifest Secret.
	computed bool
}

type envOption struct{ name, value string }

// Docker flags that take no value; every other flag takes one.
var (
	boolLongFlags = map[string]bool{
		"detach": true, "interactive": true, "tty": true, "init": true, "privileged": true,
		"publish-all": true, "read-only": true, "rm": true, "oom-kill-disable": true,
		"no-healthcheck": true, "disable-content-trust": true, "quiet": true, "sig-proxy": true,
		"use-api-socket": true, "help": true,
	}
	boolShortFlags = map[byte]string{'d': "detach", 'i': "interactive", 't': "tty", 'P': "publish-all", 'q': "quiet"}
	// valued shorthands drawbar knows the long name of.
	valueShortFlags = map[byte]string{
		'e': "env", 'u': "user", 'w': "workdir", 'm': "memory", 'v': "volume",
		'a': "attach", 'c': "cpu-shares", 'h': "hostname", 'l': "label", 'p': "publish",
	}
	// refusedFlags touch privileges or the host. A pod would lose the
	// isolation drawbar gives job pods (#6, #10, #18), and Pod Security or
	// the admission policy would reject most of them anyway: fail early
	// and say why.
	refusedFlags = map[string]bool{
		"privileged": true, "cap-add": true, "pid": true, "ipc": true, "device": true,
		"security-opt": true, "gpus": true, "volumes-from": true, "device-cgroup-rule": true,
		"cgroup-parent": true,
	}
	// hostOnlyFlags are refused only when set to host.
	hostOnlyFlags = map[string]bool{"network": true, "net": true, "userns": true, "uts": true, "cgroupns": true}
)

// parseContainerOptions interpolates an options: string and parses it as
// docker run flags. Flags touching privileges or the host fail; flags
// drawbar doesn't map are warned about and ignored.
func parseContainerOptions(eval *expressions.Evaluator, field, raw string, setup *containerSetup) (containerOptions, error) {
	var opts containerOptions
	field += ".options"
	if strings.TrimSpace(raw) == "" {
		return opts, nil
	}
	opts.computed = strings.Contains(raw, "${{")
	s, err := interpolateField(eval, field, raw)
	if err != nil {
		return opts, err
	}
	words, err := splitWords(s)
	if err != nil {
		return opts, fmt.Errorf("%s: %w", field, err)
	}
	for i := 0; i < len(words); i++ {
		w := words[i]
		if !strings.HasPrefix(w, "-") || w == "-" || w == "--" {
			setup.warnf("%s: %q is ignored: not a flag", field, w)
			continue
		}
		var name, value string
		var hasValue bool
		display := w
		if strings.HasPrefix(w, "--") {
			name, value, hasValue = strings.Cut(w[2:], "=")
		} else {
			// Shorthands: a bundle of boolean ones (-it), or one taking a
			// value that may be attached (-e=A=1, -eA=1).
			bundle := w[1:]
			allBool := true
			for j := 0; j < len(bundle); j++ {
				if _, ok := boolShortFlags[bundle[j]]; !ok {
					allBool = false
				}
			}
			if allBool {
				setup.warnf("%s: %s is ignored", field, w)
				continue
			}
			long, ok := valueShortFlags[bundle[0]]
			if !ok {
				setup.warnf("%s: %s is ignored: unknown flag", field, w)
				continue
			}
			name = long
			if len(bundle) > 1 {
				value, hasValue = strings.TrimPrefix(bundle[1:], "="), true
			}
		}
		if !boolLongFlags[name] && !hasValue {
			if i+1 >= len(words) {
				return opts, fmt.Errorf("%s: %s needs a value", field, w)
			}
			i++
			value, hasValue = words[i], true
			display = w + " " + value
		}

		if refusedFlags[name] {
			return opts, fmt.Errorf("%s: %s is not allowed: job pods can't get extra privileges or reach the host", field, display)
		}
		if hostOnlyFlags[name] && value == "host" {
			return opts, fmt.Errorf("%s: %s is not allowed: job pods can't share the host's namespaces", field, display)
		}
		switch name {
		case "user":
			opts.user = value
		case "workdir":
			opts.workdir = value
		case "entrypoint":
			opts.entrypoint = &value
		case "env":
			k, v, ok := strings.Cut(value, "=")
			if !ok || k == "" {
				setup.warnf("%s: %s is ignored: only NAME=value is supported, there is no host environment to copy", field, display)
				continue
			}
			opts.env = append(opts.env, envOption{k, v})
		case "cpus":
			opts.cpus = value
		case "memory":
			opts.memory = value
		case "volume":
			if strings.HasPrefix(value, "/") && strings.Contains(value, ":") || strings.HasPrefix(value, ".") || strings.HasPrefix(value, "~") {
				return opts, fmt.Errorf("%s: %s is not allowed: job pods can't mount host paths; use a named volume (name:/path)", field, display)
			}
			opts.volumes = append(opts.volumes, value)
		case "mount":
			if strings.Contains(value, "type=bind") {
				return opts, fmt.Errorf("%s: %s is not allowed: job pods can't mount host paths", field, display)
			}
			setup.warnf("%s: %s is ignored: use volumes", field, display)
		case "network", "net":
			setup.warnf("%s: %s is ignored: the job container and services share the pod's network", field, display)
		default:
			if boolLongFlags[name] {
				setup.warnf("%s: %s is ignored", field, display)
			} else {
				setup.warnf("%s: %s is ignored: unsupported flag", field, display)
			}
		}
	}
	return opts, nil
}

// apply maps --user, --workdir, --cpus and --memory onto a container.
// resources is capped: the options can lower the configured limits, never
// raise them (#5).
func (o containerOptions) apply(field string, user **k8s.ContainerUser, workdir *string, resources *corev1.ResourceRequirements, setup *containerSetup) error {
	field += ".options"
	if o.user != "" {
		u, err := parseUser(o.user)
		if err != nil {
			return fmt.Errorf("%s: --user %s: %w", field, o.user, err)
		}
		*user = u
	}
	if o.workdir != "" {
		if !path.IsAbs(o.workdir) {
			return fmt.Errorf("%s: --workdir %s: must be an absolute path", field, o.workdir)
		}
		*workdir = o.workdir
	}
	if o.cpus == "" && o.memory == "" {
		return nil
	}
	r := resources.DeepCopy()
	if r.Limits == nil {
		r.Limits = corev1.ResourceList{}
	}
	set := func(flag, value string, name corev1.ResourceName, q resource.Quantity) {
		if limit, ok := r.Limits[name]; ok && q.Cmp(limit) > 0 {
			setup.warnf("%s: %s %s is capped at the configured limit of %s", field, flag, value, limit.String())
			q = limit
		}
		r.Limits[name] = q
		if req, ok := r.Requests[name]; ok && req.Cmp(q) > 0 {
			r.Requests[name] = q
		}
	}
	if o.cpus != "" {
		f, err := strconv.ParseFloat(o.cpus, 64)
		if err != nil || f <= 0 || math.IsInf(f, 0) {
			return fmt.Errorf("%s: --cpus %s: not a positive number", field, o.cpus)
		}
		set("--cpus", o.cpus, corev1.ResourceCPU, *resource.NewMilliQuantity(int64(math.Round(f*1000)), resource.DecimalSI))
	}
	if o.memory != "" {
		b, err := parseDockerBytes(o.memory)
		if err != nil {
			return fmt.Errorf("%s: --memory %s: %w", field, o.memory, err)
		}
		set("--memory", o.memory, corev1.ResourceMemory, *resource.NewQuantity(b, resource.BinarySI))
	}
	*resources = *r
	return nil
}

// parseUser maps a --user value onto a pod: only a numeric uid[:gid],
// since a pod can't look names up in the image's /etc/passwd.
func parseUser(s string) (*k8s.ContainerUser, error) {
	uidStr, gidStr, hasGID := strings.Cut(s, ":")
	uid, err := strconv.ParseInt(uidStr, 10, 64)
	if err != nil || uid < 0 {
		return nil, errors.New("only a numeric uid[:gid] can be set on a pod")
	}
	u := &k8s.ContainerUser{UID: uid}
	if hasGID {
		gid, err := strconv.ParseInt(gidStr, 10, 64)
		if err != nil || gid < 0 {
			return nil, errors.New("only a numeric uid[:gid] can be set on a pod")
		}
		u.GID = &gid
	}
	return u, nil
}

var dockerBytes = regexp.MustCompile(`^(?i)(\d+(?:\.\d+)?)\s*([kmgtp]?)(i?b)?$`)

// parseDockerBytes parses a docker memory size (512m, 1g, 1GiB, 2048): the
// units are binary, as in docker.
func parseDockerBytes(s string) (int64, error) {
	m := dockerBytes.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, errors.New("not a size like 512m or 2g")
	}
	f, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, err
	}
	exp := strings.Index("kmgtp", strings.ToLower(m[2])) + 1
	if m[2] == "" {
		exp = 0
	}
	b := int64(f * math.Pow(1024, float64(exp)))
	if b <= 0 {
		return 0, errors.New("must be positive")
	}
	return b, nil
}

// splitWords splits s into words as a POSIX shell would, with quotes and
// backslash escapes but no expansion.
func splitWords(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		case c == '\\':
			if i+1 >= len(s) {
				return nil, errors.New("trailing backslash")
			}
			i++
			cur.WriteByte(s[i])
			inWord = true
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("unterminated single quote")
			}
			cur.WriteString(s[i+1 : i+1+end])
			i += end + 1
			inWord = true
		case c == '"':
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\\\"$`", s[i+1]) >= 0 {
					i++
				}
				cur.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, errors.New("unterminated double quote")
			}
			inWord = true
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words, nil
}
