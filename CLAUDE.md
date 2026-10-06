# drawbar

A Forgejo/Gitea Actions runner that executes workflow jobs as **native Kubernetes
Jobs** — one Job per workflow job, with services as real sidecars, secrets as
real Secrets, and no docker-in-docker anywhere. It is an alternative to
`gitea/act-runner` aimed at clusters that already speak Kubernetes.

Status: **early alpha**. APIs, on-disk layout, and Helm values are all subject
to change. There are no in-flight users to protect from breakage — develop
directly on `main`, no feature branches, no worktrees.

## Architecture

Three top-level pieces:

- **Controller** (`cmd/controller/`) — long-running pod. Registers as a runner
  with the forge, polls for tasks via the Forgejo runner gRPC (Connect) API,
  and per task: parses the workflow, resolves any `uses:` actions, builds a
  `batchv1.Job`, creates it, watches the pod, streams logs back to the forge,
  reports final status, and (if enabled) snapshots the workspace.
- **Entrypoint** (`cmd/entrypoint/`) — the in-pod runner. The controller
  injects this binary into each job pod via the `setup-shim` init container.
  It reads `/shim/manifest.json`, executes each step inside the runner
  container, evaluates each step's `${{ }}` expressions (`if:`, `run:`, `env:`,
  `with:`) just before it runs, accumulates `$GITHUB_ENV` /
  `$GITHUB_PATH` / `$GITHUB_OUTPUT` between steps, runs each `run:` step in
  its `shell:` and `working-directory:` (the controller folds in
  `defaults.run`, job over workflow; an action's parts keep their own, #23),
  and writes a
  `/shim/state.jsonl` lifecycle stream the controller parses out-of-band
  (so steps can't fake their state via stdout). It relays each step's
  output and tags every line with the time it was produced and its forge
  step (`types.FormatLogLine`); the controller places lines by the tag, not
  by when it reads them (#24).
- **Cache server** (`cmd/cache/`, `pkg/cache/`) — HTTP server on `:9300`
  implementing the GitHub Actions artifact-cache protocol. Backed by SQLite
  (WAL) + filesystem on a PVC. Used by `actions/cache@v4`,
  `actions/upload-artifact`, etc. It runs as its own container (`cache`,
  binary `/drawbar-cache`) in the controller's pod, with no ServiceAccount
  token, no credentials and the action clones read-only (#17). The
  controller signs each job's token (HMAC-SHA256 over its scope, key in the
  shared in-memory `cache.auth_dir`) and revokes it at task end by a file
  in `auth_dir/revoked/`; tokens also expire at the job deadline.

End-to-end task flow:

```
poll  ->  parse workflow  ->  resolve actions (clone to PVC)  ->
build Job spec  ->  kubectl create  ->  watch pod / tail logs  ->
parse state.jsonl + workflow commands  ->  UpdateLog/UpdateTask  ->
on success: snapshot workspace (optional)  ->  TTL cleanup
```

## Package map

`cmd/`

- `cmd/controller/` — controller entrypoint, top-level handler/run loop. The
  shim binary is **not** here — it lives in `cmd/entrypoint/`.
- `cmd/entrypoint/` — the binary copied into each job pod by `setup-shim`.
  Reads the manifest and runs steps in-container.
- `cmd/cache/` — the cache server binary (`/drawbar-cache`), run as the
  controller pod's `cache` container.

`pkg/`

- `pkg/actions/` — clones `uses:` action repos into the action cache,
  parses `action.yml`, resolves Docker/Node/composite/shell action types.
- `pkg/cache/` — GitHub Actions artifact-cache HTTP server (SQLite + FS).
- `pkg/config/` — YAML config + env overrides + validation.
- `pkg/expressions/` — wraps `nektos/act/pkg/exprparser` for `${{ ... }}`.
  Steps' expressions are evaluated shim-side (`cmd/entrypoint/expr.go`), where
  `steps.*`, `job.*` and `env.*` from `$GITHUB_ENV` are known; the manifest
  carries them raw, with remote composite actions' scopes as frames (#21).
  The controller evaluates only what it reads itself: snapshot cache keys,
  and the job's `container:` and `services:` (#26). A service env value from
  an expression reaches the container by `secretKeyRef` into the manifest
  Secret, `container.env` reaches the steps in the manifest's base env
  (below the job's `env:`), and `credentials:` go to per-task
  `drawbar-pull-<task>-<n>` dockerconfigjson Secrets in the pod's
  `imagePullSecrets`; secrets are refused elsewhere. The mapping of every
  other container field (`cmd/controller/containerspec.go`, #27): a service's
  `entrypoint:` is its command and `cmd:` its args; `options:` maps
  `--user`, `--workdir`, `--entrypoint`, `--env` and `--cpus`/`--memory`
  (capped at the configured limits), refuses flags that touch privileges or
  the host (`--privileged`, `--cap-add`, `--network host`, host `-v`, ...)
  with a task failure, and warns in the job log about the rest; `volumes:`
  are emptyDirs (a named one shared across containers), never host paths.
  Nothing is dropped silently. Services share the pod's network: each is
  reached at `localhost` and by its key as a hostname (`hostAliases` to
  127.0.0.1, `assignHostnames`; a key with a dot or a reserved name gets
  none), on its container port; two services declaring one port fail the
  task (#29).
- `pkg/k8s/` — `client.go` (in/out-of-cluster client), `builder.go` (the
  canonical `BuildJob` that turns a parsed workflow into a `batchv1.Job`),
  `watcher.go` (pod watch + log stream), `progress.go` (gives up on a job
  pod that can't make progress: a pull failing past
  `runner.image_pull_timeout`, a container crash-looping past
  `runner.crash_loop_restarts`, create/start errors at once, unschedulable
  or podless past `runner.unschedulable_timeout`; the handler then deletes
  the Job as for a cancelled run, #28). A failing container's report carries
  its failed instance's last log lines (`lastLogTail`: the previous instance
  after a restart, else the current one), or `(no logs: <reason>)`; the
  kubelet's own "unable to retrieve container logs" body is never shown as
  output (#32).
- `pkg/labels/` — parsing of `runs-on` label specs like
  `ubuntu-latest:docker://node:24-trixie`.
- `pkg/reporter/` — batches log rows + step state and pushes them to the
  forge via `UpdateLog` / `UpdateTask`. Also parses workflow commands
  (`::set-output::`, `::add-mask::`, etc.) and masks secrets in logs.
  A run cancelled on the forge comes back in the `UpdateTask` reply and
  closes `Reporter.Cancelled()`; the task handler then deletes the Job
  and reports CANCELLED (#30). `Close` stops the periodic flush and waits for it
  before the final upload, which runs under `closeTimeout`; a periodic flush
  cut short by `Close` is not logged as an error (#33).
- `pkg/server/` — Forgejo gRPC client, registration, credential store
  (`FileStore` for local dev, `SecretStore` for in-cluster), poll loop.
- `pkg/snapshot/` — VolumeSnapshot / PVC-from-snapshot lifecycle for the
  ZFS-backed workspace cache. GC by retention.
- `pkg/types/` — shared step/manifest types crossing the
  controller/entrypoint boundary (serialized as JSON in `manifest.json`).
  `StepDisplayName` names every step and composite part in the job log by
  GitHub's fallback (`name:`, `Run <uses>`, `Run <first script line>`, id,
  `Step N`), from the raw template (#25). A `name:` holding `${{ }}` is
  marked `NameExpr` and evaluated by the entrypoint in the step's scope
  before its first event, falling back to the raw text with a warning; the
  pod masks the job's secrets in it, and the controller masks the name
  again (`Reporter.Mask`) before logging it. A derived name is never
  evaluated. Gitea's own step list is built server-side from the workflow,
  so it shows `name:` raw: the runner protocol carries no step names (#35).
- `pkg/version/` — version + git commit, set via ldflags.
- `pkg/workflow/` — minimal wrapper around `act/model.ReadWorkflow` that
  enforces "exactly one job per task" (Forgejo pre-selects the job), and
  reads the job's `matrix`, `strategy` and `inputs` contexts from the task
  (#22; `strategy.job-index`/`job-total` aren't in the task).

`actions/` — internal/bundled actions used by some flows
(`build-push/action.yml`, `cache/action.yml` + `main.sh`).

## The three caches (don't confuse them)

drawbar has three independent caches. Mixing them up is a common source of
confusion:

1. **Actions source cache** — git clones of action repos themselves, e.g.
   `actions/checkout@v4`. Lives at `cfg.Cache.Dir/actions-repo-cache/`,
   one immutable directory per (source URL, commit), mounted only by the
   controller pod. A tag or branch is re-fetched after
   `runner.actions_refresh_interval`, a commit SHA never; actions from the
   forge's own host are fetched with the job's token for every job. The
   operator policy (`runner.actions_allowed_hosts`,
   `runner.actions_require_sha`, http(s) only) is `actions.Policy` (#9).
   Job pods receive action contents over HTTP from the cache server
   (`GET /cache/<job token>/_apis/actions/<dir>/tar`, only the dirs
   resolved for that job) into a pod-local `actions` emptyDir. The fetch logic is the `entrypoint
   setup` subcommand, run as part of the `setup-shim` init container.
   The HTTP-fetch design fixes bug 001 (shared PVC didn't work on RWO
   storage); see `docs/superpowers/specs/2026-04-30-actions-cache-http-fetch-design.md`.

2. **Workspace snapshot cache** (`pkg/snapshot`) — per-job PVCs created
   from `VolumeSnapshot` objects, keyed by `(repo, ref, cache-key)`; a job
   restores from its own ref, then the PR base, then the default branch,
   and writes only under its own ref. Designed
   for ZFS-backed CSI drivers where snapshot/clone is O(1). Bind-mounts
   declared paths (e.g. `target/`, `node_modules/`) into `/workspace`.
   Disabled by default; requires a snapshot-capable CSI driver.
   Each job's volume is `cache-<task>`, labelled with its task id. At job
   end the controller snapshots it, deletes the finished pod (else
   pvc-protection keeps the PVC Terminating until the Job's TTL) and the
   PVC. `reapCachePVCs` deletes any `cache-<task>` whose task the
   controller isn't running, at startup, hourly and before each new one.
   A job whose cache volume can't be looked up or created fails with the
   reason in its log rather than run cold; the job log says which
   snapshot it restored, or that it started empty (#40).
   The entrypoint also keeps sources' mtimes across jobs (#38,
   `cmd/entrypoint/mtimes.go`): at job end it records each clean tracked
   file's blob id and mtime in `/cache/.drawbar/workspace-mtimes.json`;
   after the next job's checkout it gives every file with the same blob
   id its recorded mtime, so cargo/make don't rebuild unchanged sources.
   Changed files keep their checkout mtime. Not commit times: under a
   prefix restore-key those can predate the cached build. Directories
   above tracked files get their recorded mtime back only if their
   entries (tracked or not) are unchanged, and no two tracked files keep
   one mtime (cargo fingerprints a build script without rerun-if-changed
   by the newest file's mtime *and path*; ties are broken by path).

3. **Artifact cache** (`pkg/cache`) — the GitHub Actions cache HTTP API
   on `:9300`, backed by SQLite + filesystem. Consumed by
   `actions/cache@v4`, `actions/upload-artifact`, etc. Independent of
   the other two.

## Build / test / run

From the `Makefile`:

- `make build` — builds both `bin/controller` and `bin/entrypoint`
  (CGO disabled, ldflags inject version).
- `make build-controller` / `make build-entrypoint` — individual binaries.
- `make test` — `go test ./...`.
- `make lint` — `golangci-lint run`.
- `make image` — `docker build` with version build args.
- `make push` / `make push-k3d` — push to `IMAGE` (default `localhost:5001/drawbar`).
- `make clean` — remove `bin/`.

For a local end-to-end loop there is `hack/dev-env.sh`:

- `./hack/dev-env.sh up` — k3d cluster + Gitea (or Forgejo via `SERVER=forgejo`)
  + drawbar runner.
- `./hack/dev-env.sh rebuild` — fast iteration (rebuild image + redeploy runner).
- `./hack/dev-env.sh down | status | logs | token`.

## Deployment

- `deploy/helm/drawbar/` — the canonical deployment artifact. `values.yaml`
  is the source of truth for what is configurable (image, server URL,
  registration token, runner labels/capacity, cache, snapshot, jobSecrets,
  RBAC, resources).
- `deploy/gir/` — the production deployment on gir: `values.yaml` for the
  chart, and `render.sh`, which CI runs on every push to `main` to render it
  with the just-pushed image pinned by digest. CI publishes the result as
  `oci://fj.monoloco.net/chaos-inc/drawbar/manifests` (`:latest` and
  `:<short sha>`), which Flux in fluxing deploys. Change gir's deployment
  here, not in fluxing. Secrets, the cache PVC and the VolumeSnapshotClass
  stay in fluxing (see the header of `values.yaml`).
- `deploy/forgejo-test.yaml` and `deploy/gitea-test.yaml` — reference
  manifests for the forge side; the dev-env script uses them.

Config flow: `pkg/config.Load(path)` reads YAML, applies defaults, then
overlays env vars (`SERVER_URL`, `RUNNER_LABELS`, `CACHE_*`, `SNAPSHOT_*`,
etc. — see `applyEnvOverrides` for the full list). Helm renders the YAML
into a ConfigMap; secrets come in via env from a Secret.

## Bugs and active work

Before assuming something is broken or unconsidered, check:

- `bugs/` — numbered bug docs with reproduction + design. Currently:
  `001-actions-cache-pvc-rwo-prevents-job-pod-mount.md`,
  `002-better-runner-registration-recovery.md`,
  `003-per-repo-zfs-datasets-for-workspace-cache.md`.
- `BUGS.md` — older / lighter bug list.
- `PLAN.md` — phased implementation plan, with phases 0-9 marked complete.
- `NEXT_STEPS.md`, `FUTURE.md` — roadmap notes.
- `GAP_ANALYSIS.md` — what's missing vs. `act_runner` / GitHub Actions.
- `PRD.md` — product requirements / scope.
- `GITEA_FETCHTASK_BUG.md` — known upstream issue worth knowing about.

New design specs land under `docs/superpowers/specs/` when that directory
exists.

## Conventions worth knowing

- **Logging**: `log/slog` everywhere. Structured key/value, not formatted
  strings. The level comes from `cfg.Log.Level`.
- **Errors**: `fmt.Errorf("doing X: %w", err)` — wrap with a verb-phrase
  prefix, no trailing punctuation. Match this style when adding new errors.
- **Config**: yaml-tagged structs in `pkg/config`, with both
  `Default()` + `applyEnvOverrides()`. When adding a knob, update Default,
  Validate, applyEnvOverrides, the Helm `values.yaml`, and the relevant
  template — all four.
- **Building k8s objects**: go through `pkg/k8s/builder.go::BuildJob`. It
  is the single place that knows the pod shape (init containers in order:
  service sidecars -> wait-for-services -> setup-shim, then the runner
  container). Security posture of job pods (#6):
  - Pod: `hostUsers: false` (user namespace), `seccompProfile:
    RuntimeDefault` (`runner.seccomp_profile`; gir's kubelet has
    `seccompDefault` off, so unset would mean Unconfined),
    `automountServiceAccountToken: false`, `enableServiceLinks: false`.
  - Containers running the job's image (runner, wait-for-services,
    services): run as the image's USER (often uid 0) inside the userns,
    no privilege escalation, drop ALL and add back SETUID, SETGID, CHOWN,
    FOWNER, DAC_OVERRIDE for package managers and tar. `RunAsNonRoot` is
    intentionally **not** set because common CI images run as root.
  - setup-shim and state-agent (drawbar's image): uid/gid 1000,
    `runAsNonRoot`, read-only root filesystem, drop ALL with no add-back.
    `/shim/state.jsonl` is 0666 so a runner of any uid can append.
  - Images (#8): workflow-chosen ones (`container:`, `services:`) are
    `imagePullPolicy: Always`, so a workflow can't run a private image
    some other pod left on the node; label images and drawbar's own image
    stay `IfNotPresent`. Pods run as `runner.job_service_account` (chart:
    `<fullname>-job`, no pull secrets). Never point that at an account
    with `imagePullSecrets` (such as a namespace default with a registry
    secret attached): every workflow could pull whatever it can read.
  - Exception: a `moby/buildkit` service (exact Docker Hub repository,
    `isBuildKitImage`) runs Unconfined seccomp with privilege escalation
    for rootlesskit. Such jobs go to `runner.buildkitJobNamespace`
    (`--buildkit-job-namespace`), so the job namespace can enforce PSA
    `baseline` (#18). The BuildKit namespace is PSA `privileged`, and the
    chart's `<fullname>-<ns>-buildkit-only` ValidatingAdmissionPolicy puts
    the rest of baseline back there (Unconfined only on a moby/buildkit
    container, `hostUsers: false` required). Keep its image regex in step
    with `isBuildKitImage`. Its `/etc/subuid` and `/etc/subgid` are
    replaced (`ServiceSpec.SubIDs`, from the manifest Secret) with ranges
    inside the pod's 65536-id user namespace; the image's `100000:65536`
    lies outside it and newuidmap fails with EPERM (#41).
- **Namespaces** (#18): the controller runs in the release namespace
  (credentials Secret, cache PVC); jobs run in `--job-namespace` and
  `--buildkit-job-namespace`. `--legacy-job-namespaces` are only swept
  (orphaned Jobs and PVCs at startup, snapshot GC hourly), never written.
  Snapshots are per namespace: a PVC can only be restored from a
  VolumeSnapshot in its own namespace.
- **Controller/entrypoint boundary**: anything crossing it goes through
  `pkg/types` (`Manifest`, `ManifestStep`, `EvalContext`, `StateEvent`,
  `StepResult`) and is JSON. Don't pass Go structs across by other means.
- **Runner protocol**: types from `code.gitea.io/actions-proto-go` over
  `connectrpc.com/connect`. Tests use the `PollerClient` / `ReporterClient`
  interfaces in `pkg/server` and `pkg/reporter` — prefer those over the
  concrete client when adding tests.
- **Workflow parsing**: one job per task is enforced in
  `pkg/workflow.ParseTask`. The forge selects the job; matrix expansion
  happens server-side.
- **Tests**: most packages have `_test.go` next to the file. Integration
  tests that touch real git/k8s use a `_integration_test.go` suffix.
