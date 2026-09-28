package cache

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultMaxJobBytes is the default per-job upload budget: the total bytes
// one job may write to the cache over its lifetime.
const DefaultMaxJobBytes int64 = 10 << 30

// maxJobReservations caps how many cache entries one job may reserve, so a
// job cannot flood the database with empty reservations.
const maxJobReservations = 64

// Scope is what one job may see and write in the cache. Entries are written
// under (Repo, Ref) and restored from (Repo, any of ReadRefs), in order —
// GitHub's model: a PR reads its base branch's entries, never the reverse.
type Scope struct {
	Repo     string
	Ref      string
	ReadRefs []string
}

// NewScope builds a job's scope from its task context. ref is the full ref
// the job runs on (github.ref); baseRef (github.base_ref, set for pull
// requests) and defaultBranch may be short branch names or full refs.
// Reads try ref, then baseRef, then defaultBranch.
func NewScope(repo, ref, baseRef, defaultBranch string) Scope {
	s := Scope{Repo: repo, Ref: ref}
	seen := map[string]bool{}
	for _, r := range []string{ref, fullBranchRef(baseRef), fullBranchRef(defaultBranch)} {
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		s.ReadRefs = append(s.ReadRefs, r)
	}
	return s
}

func fullBranchRef(b string) string {
	if b == "" || strings.HasPrefix(b, "refs/") {
		return b
	}
	return "refs/heads/" + b
}

func (s Scope) canRead(c *Cache) bool {
	if s.Repo == "" || c.Repo != s.Repo {
		return false
	}
	for _, r := range s.ReadRefs {
		if c.Ref == r {
			return true
		}
	}
	return false
}

// job is a live job's cache session, created on its token's first use.
// The token carries the scope; the budget and reservations live here, in
// memory, until the token expires.
type job struct {
	scope    Scope
	exp      int64        // unix seconds: the token's expiry
	written  atomic.Int64 // bytes uploaded so far, charged against the budget
	reserved sync.Map     // cache id (int64) -> struct{}: entries this job may upload/commit
	nReserve atomic.Int64
	actions  map[string]bool // action source dirs this job may download
}

// hasScope reports whether the job may use the artifact cache at all: a
// job registered without a repository or ref only fetches its actions.
func (j *job) hasScope() bool {
	return j.scope.Repo != "" && j.scope.Ref != ""
}

// RegisterJob mints a job token in-process, for when the controller and
// the cache server share a process (tests, local runs); see
// Issuer.RegisterJob. The release func revokes the token in memory.
func (h *Handler) RegisterJob(scope Scope, actionDirs ...string) (string, func()) {
	i := &Issuer{key: h.auth.Key, baseURL: h.ExternalURL(), ttl: 24 * time.Hour, now: time.Now}
	i.revoke = func(id string) { h.revoked.Store(id, struct{}{}) }
	return i.RegisterJob(scope, actionDirs...)
}

// ActionURL is where the job holding jobURL (from RegisterJob) downloads
// the action source in dir, as a tar.
func ActionURL(jobURL, dir string) string {
	return strings.TrimRight(jobURL, "/") + "/_apis/actions/" + dir + "/tar"
}

func (h *Handler) jobURL(token string) string {
	return h.ExternalURL() + "/cache/" + token + "/"
}

// SetMaxJobBytes sets the per-job upload budget. n <= 0 means
// DefaultMaxJobBytes.
func (h *Handler) SetMaxJobBytes(n int64) {
	if n <= 0 {
		n = DefaultMaxJobBytes
	}
	h.maxJobBytes.Store(n)
}

// lookupJob verifies token and returns its job's session, or nil if the
// token is forged, expired or revoked.
func (h *Handler) lookupJob(token string) *job {
	c, err := verify(h.auth.Key, token, time.Now())
	if err != nil || h.isRevoked(c.ID) {
		return nil
	}
	if v, ok := h.jobs.Load(c.ID); ok {
		return v.(*job)
	}
	j := &job{
		scope:   Scope{Repo: c.Repo, Ref: c.Ref, ReadRefs: c.ReadRefs},
		exp:     c.Exp,
		actions: map[string]bool{},
	}
	for _, d := range c.Actions {
		j.actions[d] = true
	}
	v, _ := h.jobs.LoadOrStore(c.ID, j)
	return v.(*job)
}

func (h *Handler) isRevoked(id string) bool {
	if _, ok := h.revoked.Load(id); ok {
		return true
	}
	if h.auth.RevokeDir == "" {
		return false
	}
	if !isSafeTokenID(id) {
		return true
	}
	_, err := os.Stat(filepath.Join(h.auth.RevokeDir, id))
	return err == nil
}

// pruneJobs forgets the sessions of expired tokens.
func (h *Handler) pruneJobs(now time.Time) {
	h.jobs.Range(func(k, v any) bool {
		if v.(*job).exp <= now.Unix() {
			h.jobs.Delete(k)
			h.revoked.Delete(k)
		}
		return true
	})
}
