# Future Work

## Per-Job Cache Isolation (Multi-Tenant Security)

Done (issue #2): every job gets `ACTIONS_CACHE_URL=http://<ip>:9300/cache/<token>/`
with a random token the controller registers for the task's lifetime
(`cache.Handler.RegisterJob`). Entries are tagged with repo and ref; a job
restores from its own ref, then the PR base branch, then the default branch,
and writes only under its own ref. Per-job byte budget: `cache.max_job_bytes`.

Still open: `pull_request_target` jobs run with the base ref and so write to
the base branch's scope, as on GitHub.

---

## Kubernetes User Namespaces for Job Pods

**Problem**: CI job pods currently run without `RunAsNonRoot` because popular images like `node:22-bookworm` run as root. While we drop all capabilities and disallow privilege escalation, the container still has UID 0 inside.

**Idea**: Use Kubernetes User Namespaces (`hostUsers: false` on the pod spec) to map container root (UID 0) to an unprivileged UID on the host.

### Prerequisites

- Kubernetes 1.30+ (User Namespaces GA)
- Linux kernel 6.3+ on nodes
- containerd 1.7+

### Implementation

One-line change: set `hostUsers: false` in the job pod's `PodSecurityContext`. Make configurable via Helm values since not all clusters support it.

---

## Action Cache Expiration

The controller caches cloned action repos on the PVC at `/cache/actions-repo-cache/`. Currently cached forever.

- **Problem**: Actions pinned to branches (`@main`) serve stale code forever
- **Solution**: TTL-based expiration (default: 7 days). Check clone age on each LoadAction call, re-clone if stale. Tags (`@v4`) could cache longer since they're immutable.
- **Manual invalidation**: CLI command or API endpoint to flush the action cache

---

## Recreate Deployment Strategy

**Problem**: The cache server uses BoltDB which takes an exclusive file lock. During rolling updates, the new pod can't open the database until the old pod fully terminates, causing "Open(bolt.db): timeout" crashes.

**Solution**: Use `strategy: Recreate` in the Helm deployment template instead of `RollingUpdate`. This kills the old pod before starting the new one, avoiding the lock conflict. Trade-off: brief downtime during updates (acceptable for a CI runner).

Alternative: retry BoltDB open with backoff instead of failing immediately.

---

## Standalone Cache Server

act_runner has a `cache-server` subcommand that runs the HTTP cache as a standalone process. Useful for multiple runner replicas sharing one cache. Currently each drawbar instance runs its own embedded cache server.

Low priority — BoltDB's exclusive lock means you can't share the cache PVC between replicas anyway. Would need a different storage backend (SQLite WAL, or S3-compatible) to make this useful.
