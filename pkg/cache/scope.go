package cache

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"sync"
	"sync/atomic"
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

// job is a registered job's live cache session.
type job struct {
	scope    Scope
	written  atomic.Int64 // bytes uploaded so far, charged against the budget
	reserved sync.Map     // cache id (int64) -> struct{}: entries this job may upload/commit
	nReserve atomic.Int64
}

// RegisterJob admits a job to the cache under scope. It returns the job's
// ACTIONS_CACHE_URL — a base URL carrying a fresh random token, ending in
// "/" as @actions/cache expects — and a release func to call when the job
// ends, after which the token is refused.
func (h *Handler) RegisterJob(scope Scope) (string, func()) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand: " + err.Error())
	}
	token := hex.EncodeToString(b[:])
	h.jobs.Store(token, &job{scope: scope})
	return h.jobURL(token), func() { h.jobs.Delete(token) }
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

func (h *Handler) lookupJob(token string) *job {
	if v, ok := h.jobs.Load(token); ok {
		return v.(*job)
	}
	return nil
}
