# drawbar

> **Early Alpha** — written by a coding agent, has not been used yet. YOU HAVE BEEN WARNED.

A Kubernetes-native runner for [Gitea Actions](https://docs.gitea.com/usage/actions/overview) and [Forgejo Actions](https://forgejo.org/docs/latest/user/actions/). Executes workflow jobs as unprivileged Kubernetes pods — no Docker-in-Docker required.

## Why

The existing runner (`act_runner`) requires Docker-in-Docker to run on Kubernetes. DinD means privileged containers, broken resource accounting, overlay-on-overlay filesystem overhead, and no k8s scheduling benefits.

drawbar replaces DinD with native Kubernetes primitives:

- Each **workflow job** becomes a Kubernetes **Job**
- Each **step** runs sequentially inside a **single container** via an entrypoint shim
- **Service containers** (postgres, redis, BuildKit) run as **native k8s sidecars**
- **Image builds** use a **BuildKit sidecar** — no Docker socket needed
- The **workspace** is a shared **emptyDir** volume
- **Zero privileged containers**, ever

## Features

- **Single container per job** — entrypoint shim orchestrates steps sequentially
- **`$GITHUB_ENV` / `$GITHUB_PATH` / `$GITHUB_OUTPUT`** — full inter-step state propagation
- **Service containers** — postgres, redis, etc. as k8s native sidecars (k8s 1.28+)
- **Expression evaluation** — `${{ github.* }}`, `${{ env.* }}`, `${{ secrets.* }}`, step `if:` conditions
- **Action support** — Node.js, composite, Go, and shell actions via direct exec
- **Local actions** (`uses: ./path`) — read from the job's checkout when the step runs, so check the repository out first. Node.js and composite local actions work; a node action's `pre:` is not run (as on GitHub). A local composite action can use other local actions but not remote ones, since those are fetched before the job starts; that fails the job
- **`actions/checkout@v4`** — works natively (loaded as a Node.js action, auth via `GITHUB_TOKEN`)
- **Action cache server** — GitHub Actions cache protocol with BoltDB + PVC storage
- **Action repo caching** — actions cloned once to PVC, mounted via k8s subPath (zero copy per build)
- **BuildKit sidecar** — auto-detected, rootless, unprivileged container builds
- **ZFS snapshot cache** — O(1) workspace restore via VolumeSnapshot (optional)
- **Artifact upload/download** — via `actions/upload-artifact@v3` / `actions/download-artifact@v3`
- **OIDC tokens** — cloud auth actions (`aws-actions`, `google-github-actions`) supported
- **Helm chart** — RBAC, ServiceAccount, PVC, health probes, cache Service
- **Log masking** — secret values replaced with `***` in the job log sent to the forge: the forge's secrets, granted `jobSecrets`, and `::add-mask::` values, each with its base64 (also inside a longer base64 stream), URL-encoded and JSON-escaped forms, and each line of a multi-line value. Values under 4 characters are not masked (the controller logs a warning). Masking is a guard against accidents, not against a job that sets out to leak a secret, and it happens in the controller: `kubectl logs` on a job pod shows the output unmasked
- **Crash recovery** — orphaned jobs cleaned up on controller restart

## Limitations

- **Docker actions** (`runs.using: docker`) are not supported: a job that uses one (or a `uses: docker://` step) fails. Use Node.js, composite, Go, or shell actions instead. This is by design — the single-container architecture is incompatible with per-step image switching.
- **`actions/upload-artifact@v4`** and **`actions/download-artifact@v4`** do not work with Gitea/Forgejo — they throw `GHESNotSupportedError` for non-github.com servers. Use **v3** instead.
- **`GITHUB_STEP_SUMMARY`** — the file is created for each step but the content is not sent to the server (Gitea's runner protocol has no summary field).

## Quick Start

```bash
helm install runner oci://ghcr.io/myers/charts/drawbar --version 0.1.0 \
  --namespace drawbar --create-namespace \
  --set server.url=https://gitea.example.com \
  --set server.registrationToken=<token>
```

Get a registration token: **Site Administration > Runners > Create Registration Token**.

### URL Configuration

drawbar needs two URLs:

- **`server.url`** — Your Gitea external hostname (e.g., `https://gitea.example.com`). Used for runner registration, API calls, and as `GITHUB_SERVER_URL` in workflows. Gitea's `ROOT_URL` should match this — it's used to generate artifact signed upload URLs that job pods must be able to reach.

- **`runner.gitCloneUrl`** (optional) — Base URL job pods use for Gitea's artifact API (`ACTIONS_RUNTIME_URL`, `ACTIONS_RESULTS_URL`), with their runtime token. Defaults to `server.url`; leave it unset unless pods can't reach that. Checkout does not use it (`actions/checkout` clones from `GITHUB_SERVER_URL`). It must be `https` when `server.url` is: the controller refuses a plain `http` one, which would send the token in clear over the pod network.

## Architecture

```
Controller Pod
+-- Poller: FetchTask from Gitea/Forgejo via Connect RPC
+-- Cache server: GitHub Actions cache protocol on PVC
+-- Health server: /healthz + /readyz on :8081
+-- Task handler:
    +-- Parse workflow YAML
    +-- Evaluate expressions
    +-- Resolve actions (clone to PVC cache)
    +-- Build step manifest JSON
    +-- Create k8s Job:
        initContainers:
          - svc-* (sidecars, restartPolicy: Always)
          - wait-for-services (TCP readiness probes)
          - setup-shim (copies entrypoint binary + manifest)
        containers:
          - runner (entrypoint executes all steps sequentially)
```

The entrypoint binary runs inside the job container, executing each step as a child process. Between steps it reads `$GITHUB_ENV` / `$GITHUB_PATH` / `$GITHUB_OUTPUT` files and propagates state. Step lifecycle events are written to `/shim/state.jsonl` (not parseable from stdout — prevents spoofing by user steps).

## Service Containers

A job's `services:` run as native sidecars in the job pod, so they share its
network namespace. A step reaches each service two ways:

- by its key as a hostname, as on GitHub when the job runs in `container:`
  (`postgres:5432` for `services: postgres:`). The pod's `hostAliases` map
  every key to `127.0.0.1`. A key is lowercased with `-` for `_`
  (`My_DB` becomes `my-db`); one with a dot, `localhost`, or one that still
  isn't a hostname gets no name, since it could shadow a real host. The job
  log warns about each. With an apt proxy configured, the names are in
  `no_proxy`, so HTTP to a service doesn't go through the proxy.
- at `localhost`, as on GitHub when the job runs on the host.

Everything shares one network, so ports work differently than with Docker:

- A service is reached on its **container port**. In `8080:80`, port 80 is
  open and 8080 is not, and the job log says so. There is no host to publish
  a port on.
- Two services can't listen on the same port. Declared ports that clash fail
  the task before the pod is created, naming both services. A clash on a port
  nobody declared shows up as a crash-looping sidecar instead, which fails the
  job once it exceeds `runner.crash_loop_restarts`.
- `container.ports` is ignored with a warning: the job container's ports are
  already reachable from the services at `localhost`.

The traffic never leaves the pod, so the job namespace's NetworkPolicy has no
say in it.

## BuildKit Sidecar

drawbar has no Docker daemon. For container image builds, use a [BuildKit](https://github.com/moby/buildkit) sidecar:

```yaml
services:
  buildkit:
    image: moby/buildkit:rootless
    ports:
      - 1234

steps:
  - uses: actions/checkout@v4
  - run: |
      buildctl --addr tcp://localhost:1234 build \
        --frontend dockerfile.v0 \
        --local context=. \
        --local dockerfile=. \
        --output type=image,name=registry.example.com/myapp:latest,push=true
```

**How it works**: drawbar auto-detects `moby/buildkit` images in service containers and configures them for rootless operation:

- Sets `seccompProfile: Unconfined` (required for user namespace creation)
- Adds `SETUID` + `SETGID` capabilities (required by `newuidmap`/`newgidmap`)
- Injects `--oci-worker-no-process-sandbox` (avoids needing `SYS_ADMIN`)
- Injects `--addr=tcp://0.0.0.0:{port}` for each declared port (BuildKit defaults to Unix socket only)

No workflow-level annotations needed — the auto-detection keeps your YAML clean.

**Note**: The job container image must include `buildctl`. Either use an image that has it pre-installed, or download it in a prior step.

### Registry Authentication

Pass credentials via workflow secrets and create a docker config inline:

```yaml
- run: |
    mkdir -p $HOME/.docker
    AUTH=$(printf '%s:%s' "${{ secrets.REGISTRY_USER }}" "${{ secrets.REGISTRY_PASS }}" | base64)
    printf '{"auths":{"%s":{"auth":"%s"}}}\n' "registry.example.com" "$AUTH" > $HOME/.docker/config.json
    buildctl --addr tcp://localhost:1234 build ...
```

## ZFS Snapshot Cache

Optional feature that restores workspace dependencies (e.g., `target/`, `node_modules/`) from a ZFS VolumeSnapshot in O(1) time — compared to minutes for tar.gz over HTTP.

### How It Works

1. Workflow declares cache paths via the `drawbar/cache` action
2. Controller looks up an existing VolumeSnapshot matching the cache key
3. If found: creates a PVC from the snapshot (ZFS clone — instant, copy-on-write)
4. Bind-mounts the cached paths into `/workspace` before the job starts
5. On job success: snapshots the workspace PVC for future reuse
6. Snapshots older than `retentionDays` are garbage-collected hourly

### Prerequisites

- A CSI driver with snapshot support. Recommended: [OpenEBS ZFS LocalPV](https://github.com/openebs/zfs-localpv)
- A `VolumeSnapshotClass` and `StorageClass` configured for the driver

### Enabling

```yaml
# Helm values
snapshot:
  enabled: true
  class: openebs-zfs-snapshot      # VolumeSnapshotClass name
  storageClass: openebs-zfs        # StorageClass for PVCs
  size: 10Gi                       # Workspace PVC size
  retentionDays: 7                 # GC snapshots older than this
```

### Workflow Usage

```yaml
steps:
  - uses: drawbar/cache@v1
    with:
      key: rust-${{ hashFiles('Cargo.lock') }}
      path: target
      restore-keys: |
        rust-
  - run: cargo build
```

The `drawbar/cache` action is a no-op at runtime — the controller reads `key`, `path`, and `restore-keys` from the step environment at job-build time and sets up bind mounts before the pod starts.

A fresh checkout writes every source file with a new mtime, which would make mtime-based tools (cargo, make) rebuild everything the workspace owns. So at job end the runner records each clean tracked file's blob id and mtime in the cache, and after the next job's checkout it restores the recorded mtime to every file whose content is unchanged. Changed files keep their fresh mtime and are rebuilt.

## Artifacts

Use `actions/upload-artifact@v3` and `actions/download-artifact@v3` for passing data between jobs:

```yaml
jobs:
  build:
    steps:
      - run: echo "result" > output.txt
      - uses: actions/upload-artifact@v3
        with:
          name: my-output
          path: output.txt

  test:
    needs: build
    steps:
      - uses: actions/download-artifact@v3
        with:
          name: my-output
```

**Important**: `@v4` does NOT work with Gitea/Forgejo — it throws `GHESNotSupportedError`. Use `@v3`.

**Gitea configuration**: The server's `ROOT_URL` must be set to a URL reachable from job pods (e.g., `http://gitea.gitea.svc:80/`). Signed artifact upload URLs are derived from `ROOT_URL`.

## Configuration

### Helm Values

| Value | Description | Default |
|---|---|---|
| `image.repository` | Controller image | `ghcr.io/myers/drawbar` |
| `image.tag` | Image tag (empty = chart `appVersion`) | `""` |
| `image.pullPolicy` | Image pull policy | `IfNotPresent` |
| `server.url` | Gitea/Forgejo instance URL | (required) |
| `server.registrationToken` | Runner registration token | (required for first install) |
| `server.insecure` | Skip TLS certificate verification | `false` |
| `runner.name` | Runner name | `k8s-runner` |
| `runner.labels` | Runner labels (image mapping) | `["ubuntu-latest:docker://node:24-trixie"]` |
| `runner.capacity` | Max concurrent jobs | `1` |
| `runner.timeout` | Job timeout | `30m` |
| `runner.fetchInterval` | Task poll interval; idle polls keep this pace, only fetch errors back off (doubling, capped at 60s) | `2s` |
| `runner.fetchTimeout` | FetchTask RPC timeout | `30s` |
| `runner.gitCloneUrl` | Override URL for the artifact API in job pods; `https` if `server.url` is | (uses `server.url`) |
| `runner.jobNamespace` | Namespace for job pods | (release namespace) |
| `runner.buildkitJobNamespace` | Namespace for jobs with a `moby/buildkit` service, which need Unconfined seccomp and so can't run under Pod Security baseline | (`runner.jobNamespace`) |
| `runner.legacyJobNamespaces` | Namespaces jobs used to run in: cleanup-only Role; orphaned Jobs are swept and old snapshots age out there | `[]` |
| `runner.jobSecrets` | K8s Secrets handed to job pods, each scoped to repos (and optionally refs and events); see Job Secrets | `[]` |
| `runner.actionsAllowedHosts` | The only hosts `uses:` actions may be fetched from (e.g. `[github.com]`); empty allows any http(s) host. Other schemes are always refused | `[]` |
| `runner.actionsRequireSha` | Refuse actions not pinned to a full commit SHA | `false` |
| `runner.actionsRefreshInterval` | How long a tag or branch of an action is reused before it is fetched again (commit SHAs are kept forever) | `1h` |
| `cache.enabled` | Enable action cache server | `true` |
| `cache.storage` | PVC size for cache | `5Gi` |
| `cache.port` | Cache proxy port | `9300` |
| `snapshot.enabled` | Enable ZFS snapshot cache | `false` |
| `snapshot.class` | VolumeSnapshotClass name | `""` |
| `snapshot.storageClass` | StorageClass for snapshot PVCs | `""` |
| `snapshot.size` | Workspace PVC size | `10Gi` |
| `snapshot.retentionDays` | GC snapshots older than this | `7` |
| `log.level` | Log level (debug, info, warn, error) | `info` |
| `resources` | Controller pod resource requests/limits | 100m CPU, 128Mi-256Mi memory |
| `serviceAccount.create` | Create a ServiceAccount | `true` |
| `jobServiceAccount.create` | Create the job pods' ServiceAccount (`<fullname>-job`, no pull secrets). With `false` and no `name`, job pods run as the namespace default and inherit its `imagePullSecrets` | `true` |
| `jobServiceAccount.name` | Job pods' ServiceAccount name | `""` |
| `rbac.create` | Create RBAC roles | `true` |
| `jobAdmissionPolicy.enabled` | Create a ValidatingAdmissionPolicy denying hostNetwork, hostPID, hostIPC, hostPorts and non-Default procMount to every pod in the job namespaces, plus, with a separate `runner.buildkitJobNamespace`, one enforcing Pod Security baseline there except Unconfined seccomp on a `moby/buildkit` container (cluster-scoped) | `true` |
| `jobNamespaces.create` | Create the job namespaces with Pod Security labels (`podSecurity`: baseline enforced, restricted warn/audit; `buildkitPodSecurity`: privileged, baseline warn/audit). They must differ from the release namespace | `false` |
| `networkPolicy.enabled` | Default-deny NetworkPolicy per job namespace; egress to DNS, the artifact cache, `extraEgress`, and the internet outside `internet.except` | `false` |
| `jobLimitRange.enabled` | LimitRange per job namespace (`default`, `defaultRequest`, `max`) | `false` |
| `jobComputeQuota.enabled` | Compute ResourceQuota per job namespace (`hard`) | `false` |

#### Job Secrets

Hand Kubernetes Secrets (e.g., registry credentials, TLS certs) to the job
pods that need them. A job runs whatever code its commit holds, so a secret
given to a job is given to anyone who can push that commit or open that pull
request: each secret names the repositories it goes to, and nothing else gets
it.

```yaml
runner:
  jobSecrets:
    - name: registry-creds
      mountPath: /run/secrets/registry   # files; omit to inject env vars (leakier)
      repos: [myorg/app]                 # required: owner/name or owner/*
      refs: [refs/heads/main, "refs/tags/v*"]  # optional; empty = any ref
      events: [push, workflow_dispatch]  # optional; empty = all but pull_request*
    - name: buildkit-client-certs
      mountPath: /certs
      repos: ["myorg/*"]
      events: [push, pull_request]       # same-repo PRs only...
      allowForks: false                  # ...unless this is true
```

A job gets a secret only when its repository matches `repos`, its ref
matches `refs` (if set), its event is in `events` (if unset: any event but a
pull request), and it is not a pull request from a fork unless `allowForks`
is set. Patterns are `path.Match` globs, where `*` does not cross `/`. An
entry without `repos` (the pre-#11 shape, which went to every job) stops the
controller with an error. The controller logs, per job, which secrets it
granted and which it withheld and why. The controller reads each granted
secret to mask its values in the job log, so the chart gives it `get` on
these Secrets by name; a job whose granted secret can't be read fails.

### Environment Variable Overrides

All config values can be overridden with environment variables:

| Env Var | Config Field |
|---|---|
| `SERVER_URL` | `server.url` |
| `RUNNER_NAME` | `runner.name` |
| `RUNNER_LABELS` | `runner.labels` (comma-separated) |
| `RUNNER_CAPACITY` | `runner.capacity` |
| `RUNNER_EPHEMERAL` | `runner.ephemeral` |
| `RUNNER_GIT_CLONE_URL` | `runner.git_clone_url` |
| `RUNNER_ACTIONS_URL` | `runner.actions_url` |
| `RUNNER_ACTIONS_ALLOWED_HOSTS` | `runner.actions_allowed_hosts` (comma-separated) |
| `RUNNER_ACTIONS_REQUIRE_SHA` | `runner.actions_require_sha` |
| `RUNNER_ACTIONS_REFRESH_INTERVAL` | `runner.actions_refresh_interval` |
| `CONTROLLER_IMAGE` | `runner.controller_image` |
| `CACHE_ENABLED` | `cache.enabled` |
| `CACHE_DIR` | `cache.dir` |
| `CACHE_PORT` | `cache.port` |
| `CACHE_SERVICE_NAME` | `cache.service_name` |
| `SNAPSHOT_ENABLED` | `snapshot.enabled` |
| `SNAPSHOT_CLASS` | `snapshot.class` |
| `SNAPSHOT_STORAGE_CLASS` | `snapshot.storage_class` |
| `SNAPSHOT_SIZE` | `snapshot.size` |
| `SNAPSHOT_RETENTION_DAYS` | `snapshot.retention_days` |
| `LOG_LEVEL` | `log.level` |

## Autoscaling with KEDA

drawbar exposes a `/metrics/active-jobs` JSON endpoint on port 8081 that reports active job count and capacity:

```json
{"active": 1, "capacity": 1}
```

[KEDA](https://keda.sh) can use this to scale the drawbar deployment based on load.

### Setup

1. Install KEDA:

```bash
kubectl apply --server-side -f https://github.com/kedacore/keda/releases/download/v2.19.0/keda-2.19.0.yaml
```

2. Create a Service for the metrics endpoint:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: runner-metrics
  namespace: drawbar
spec:
  selector:
    app: drawbar                    # match your deployment pod labels
  ports:
  - port: 8081
    targetPort: 8081
```

3. Create a ScaledObject:

```yaml
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: drawbar-scaler
  namespace: drawbar
spec:
  scaleTargetRef:
    name: runner-runner             # your drawbar Deployment name
  minReplicaCount: 1
  maxReplicaCount: 5
  pollingInterval: 5                # check every 5 seconds
  cooldownPeriod: 30                # scale down 30s after jobs finish
  triggers:
  - type: metrics-api
    metadata:
      targetValue: "1"
      url: "http://runner-metrics.drawbar.svc:8081/metrics/active-jobs"
      valueLocation: "active"
```

When active jobs reach the threshold, KEDA scales up additional replicas. When jobs finish, it scales back down after the cooldown period. Multiple replicas can share the same cache PVC (SQLite WAL mode allows concurrent access).

**Note**: If using Forgejo, you can alternatively use KEDA's native `forgejo-runner` scaler which polls the Forgejo API directly for pending jobs. This provides better scaling signals (pending queue depth vs active count) but requires Forgejo-specific API endpoints that Gitea doesn't have.

## Troubleshooting

### Runner not picking up tasks

```bash
# Check the controller is registered and polling
kubectl logs -n drawbar -l app=drawbar --tail=20

# Look for: "runner is online, polling for tasks"
# If missing: check server.url, registration token, network connectivity
```

If the runner polls but never receives tasks:
- Verify the runner appears in Gitea's admin UI under Runners
- Check the runner labels match your workflow's `runs-on:`
- If using Gitea (not Forgejo): see [GITEA_FETCHTASK_BUG.md](GITEA_FETCHTASK_BUG.md) for a known issue with lost tasks under concurrent load

### Job pod stuck in Init or CrashLoopBackOff

```bash
# Check which init container is failing
kubectl describe pod -n drawbar <pod-name>

# Check service sidecar logs (e.g., BuildKit, postgres)
kubectl logs -n drawbar <pod-name> -c svc-buildkit

# Check the setup-shim init container
kubectl logs -n drawbar <pod-name> -c setup-shim
```

Common causes:
- **Image pull failure**: job image or service image can't be pulled (check registry access, image name)
- **BuildKit sidecar crash**: if `moby/buildkit:rootless` fails with `newuidmap: operation not permitted`, the drawbar image may be outdated (auto-detection of seccomp/caps was added recently)
- **wait-for-services timeout**: service container is listening on a different port than declared

### Step fails inside job pod

```bash
# Get the runner container logs (all step output goes here)
kubectl logs -n drawbar <pod-name> -c runner
```

The runner container's stdout/stderr contains all step output, including `::error::` and `::debug::` workflow commands. Each step failure prints `Step N (name) failed with exit code X`.

### Debug mode

As on GitHub, set a repository secret or variable `ACTIONS_STEP_DEBUG` (or `ACTIONS_RUNNER_DEBUG`) to `true` to turn on debug mode for the repository's jobs. drawbar then shows `::debug::` messages, sets `RUNNER_DEBUG=1` in every step's environment, and makes `${{ runner.debug }}` evaluate to `'1'` (empty otherwise). Tools don't get verbose on their own; opt in per workflow, e.g.

```yaml
jobs:
  build:
    env:
      CARGO_TERM_VERBOSE: ${{ runner.debug == '1' }}
```

Remove the secret or variable to turn debug mode off again.

### Node action fails silently (exit 0, no output)

This usually means the action caught an error internally. Common causes:
- **`actions/upload-artifact@v4`**: throws `GHESNotSupportedError` on non-github.com servers. Use `@v3` instead.
- **Missing env vars**: check that `GITHUB_RUN_ID`, `GITHUB_REPOSITORY`, `ACTIONS_RUNTIME_TOKEN` are set. Run a `run: env | sort` step to inspect.
- **`RUNNER_TEMP` not set**: some actions require this (drawbar sets it to `/tmp`).

### Cache not working

```bash
# Check cache server is running
kubectl logs -n drawbar -l app=drawbar | grep "cache server"

# Test the cache endpoint from inside the cluster
kubectl run test --rm -i --restart=Never --image=alpine -- \
  wget -qO- http://runner-runner-cache.drawbar.svc:9300/_apis/artifactcache/cache?keys=test&version=v1
```

The cache uses SQLite WAL (`cache.db`), not BoltDB. If upgrading from an older version, the old `bolt.db` is ignored — cache entries repopulate on next CI run.

### Artifacts not uploading

- Use `actions/upload-artifact@v3` (v4 doesn't work with Gitea/Forgejo)
- Gitea's `ROOT_URL` must be reachable from job pods — if it's set to `localhost`, signed upload URLs won't work. Set it to your external hostname (see [URL Configuration](#url-configuration))
- Check that `ACTIONS_RUNTIME_TOKEN` is set (requires cache to be enabled, or `gitea_runtime_token` in task context)

### Log level

Set `log.level: debug` in the Helm values (or `LOG_LEVEL=debug` env var) for verbose output from the controller, including expression evaluation, action loading, and cache operations.

## Known Issues

See [BUGS.md](BUGS.md) for known bugs and [GITEA_FETCHTASK_BUG.md](GITEA_FETCHTASK_BUG.md) for a Gitea server-side issue affecting task reliability under concurrent load (fixed in Forgejo, not yet in Gitea).

## Development

The project includes a fully automated dev environment:

```bash
# Full setup: k3d cluster + Gitea + runner
./hack/dev-env.sh up

# Fast iteration: rebuild + redeploy runner only
./hack/dev-env.sh rebuild

# Other commands
./hack/dev-env.sh status   # show pod status
./hack/dev-env.sh logs     # tail runner logs
./hack/dev-env.sh token    # print registration token
./hack/dev-env.sh down     # tear down cluster

# Use Forgejo instead of Gitea
SERVER=forgejo ./hack/dev-env.sh up
```

### Building

```bash
make build    # controller + entrypoint binaries
make test     # run all tests
make image    # build Docker image
make push     # push to registry
```

## License

MIT
