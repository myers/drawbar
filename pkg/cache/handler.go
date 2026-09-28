// Adapted from gitea.com/gitea/act pkg/artifactcache/handler.go
// Original: Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT
//
// Modified to use SQLite WAL instead of BoltDB. SQLite WAL allows concurrent
// readers + single writer without exclusive file locking, enabling rolling
// updates and multi-replica scaling.

package cache

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/julienschmidt/httprouter"
	"github.com/nektos/act/pkg/common"
)

const urlBase = "/_apis/artifactcache"

// jobPrefix is where the per-job cache routes live: /cache/<token>/_apis/...
// Every artifact-cache request must carry a job token (see token.go).
const jobPrefix = "/cache/:token"

// Handler implements the GitHub Actions cache protocol backed by SQLite + filesystem.
type Handler struct {
	dir      string
	db       *sql.DB
	storage  *Storage
	router   *httprouter.Router
	listener net.Listener
	server   *http.Server
	host     string // host part of ExternalURL: what job pods dial
	gcing    atomic.Bool
	gcAt     time.Time

	auth        Auth
	jobs        sync.Map // token ID -> *job
	revoked     sync.Map // token ID -> struct{}: revoked in-process (RegisterJob)
	maxJobBytes atomic.Int64

	minFreeBytes atomic.Int64
	freeSpace    func(dir string) (int64, error) // statfsFree; replaced in tests
	evictMu      sync.Mutex
}

// StartHandler creates and starts a cache server on the given port. host is
// the name job pods reach it by — in-cluster, the cache Service's DNS name,
// which survives controller restarts. Empty falls back to this machine's
// outbound IP, for running outside a cluster. Its job tokens are signed
// with a random key and issued in-process by RegisterJob.
func StartHandler(dir string, host string, port uint16) (*Handler, error) {
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generating cache token key: %w", err)
	}
	return StartHandlerAuth(dir, host, port, Auth{Key: key})
}

// StartHandlerAuth is StartHandler for job tokens issued elsewhere, by an
// Issuer holding auth's key.
func StartHandlerAuth(dir string, host string, port uint16, auth Auth) (*Handler, error) {
	if len(auth.Key) != KeySize {
		return nil, fmt.Errorf("cache token key: want %d bytes, got %d", KeySize, len(auth.Key))
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dir = filepath.Join(home, ".cache", "actcache")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	db, err := OpenDB(filepath.Join(dir, "cache.db"))
	if err != nil {
		return nil, err
	}

	storage, err := NewStorage(filepath.Join(dir, "cache"))
	if err != nil {
		db.Close()
		return nil, err
	}

	if host == "" {
		if ip := common.GetOutboundIP(); ip != nil {
			host = ip.String()
		} else {
			db.Close()
			return nil, fmt.Errorf("unable to determine outbound IP address")
		}
	}

	h := &Handler{
		dir:       dir,
		db:        db,
		storage:   storage,
		host:      host,
		auth:      auth,
		freeSpace: statfsFree,
	}
	h.maxJobBytes.Store(DefaultMaxJobBytes)
	h.minFreeBytes.Store(DefaultMinFreeBytes)

	router := httprouter.New()
	router.GET(jobPrefix+urlBase+"/cache", h.middleware(h.authed(h.find)))
	router.POST(jobPrefix+urlBase+"/caches", h.middleware(h.authed(h.reserve)))
	router.PATCH(jobPrefix+urlBase+"/caches/:id", h.middleware(h.authed(h.upload)))
	router.POST(jobPrefix+urlBase+"/caches/:id", h.middleware(h.authed(h.commit)))
	router.GET(jobPrefix+urlBase+"/artifacts/:id", h.middleware(h.authed(h.get)))
	router.POST(jobPrefix+urlBase+"/clean", h.middleware(h.authed(h.clean)))
	router.GET(jobPrefix+"/_apis/actions/:dir/tar", h.middleware(h.authedAction(h.serveAction)))
	h.router = router

	h.gcCache()

	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		db.Close()
		return nil, err
	}
	server := &http.Server{
		ReadHeaderTimeout: 2 * time.Second,
		Handler:           router,
	}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, net.ErrClosed) && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("cache server error", "error", err)
		}
	}()
	h.listener = listener
	h.server = server

	return h, nil
}

// ExternalURL returns the URL that job pods use to reach this cache server.
func (h *Handler) ExternalURL() string {
	return "http://" + net.JoinHostPort(h.host,
		strconv.Itoa(h.listener.Addr().(*net.TCPAddr).Port))
}

// Close shuts down the server and closes the database.
func (h *Handler) Close() error {
	if h == nil {
		return nil
	}
	var retErr error
	if h.server != nil {
		if err := h.server.Close(); err != nil {
			retErr = err
		}
	}
	if h.listener != nil {
		if err := h.listener.Close(); !errors.Is(err, net.ErrClosed) && err != nil {
			retErr = err
		}
	}
	if h.db != nil {
		if err := h.db.Close(); err != nil {
			retErr = err
		}
	}
	return retErr
}

// GET /_apis/artifactcache/cache
func (h *Handler) find(w http.ResponseWriter, r *http.Request, params httprouter.Params, j *job) {
	keys := strings.Split(r.URL.Query().Get("keys"), ",")
	for i, key := range keys {
		keys[i] = strings.ToLower(key)
	}
	version := r.URL.Query().Get("version")

	cache, err := FindCache(h.db, j.scope.Repo, j.scope.ReadRefs, keys, version)
	if err != nil {
		h.responseJSON(w, r, 500, err)
		return
	}
	if cache == nil {
		h.responseJSON(w, r, 204)
		return
	}

	if ok, err := h.storage.Exist(uint64(cache.ID)); err != nil {
		h.responseJSON(w, r, 500, err)
		return
	} else if !ok {
		_ = DeleteCache(h.db, cache.ID)
		h.responseJSON(w, r, 204)
		return
	}

	h.responseJSON(w, r, 200, map[string]any{
		"result":          "hit",
		"archiveLocation": fmt.Sprintf("%s_apis/artifactcache/artifacts/%d", h.jobURL(params.ByName("token")), cache.ID),
		"cacheKey":        cache.Key,
	})
}

// POST /_apis/artifactcache/caches
func (h *Handler) reserve(w http.ResponseWriter, r *http.Request, _ httprouter.Params, j *job) {
	var req struct {
		Key     string `json:"key"`
		Version string `json:"version"`
		Size    int64  `json:"cacheSize"`
	}
	// A reservation is a key, a version and a size; nothing legitimate
	// comes near this.
	body := http.MaxBytesReader(w, r.Body, maxReserveBody)
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		h.responseJSON(w, r, 400, err)
		return
	}
	req.Key = strings.ToLower(req.Key)

	if req.Size > h.maxJobBytes.Load()-j.written.Load() {
		h.responseJSON(w, r, 400, fmt.Errorf("cache %q: size %d exceeds the job's remaining budget", req.Key, req.Size))
		return
	}
	if j.nReserve.Add(1) > maxJobReservations {
		h.responseJSON(w, r, 429, fmt.Errorf("cache %q: job reserved more than %d entries", req.Key, maxJobReservations))
		return
	}
	if err := h.makeRoom(max(req.Size, 0)); err != nil {
		h.responseJSON(w, r, spaceStatus(err), fmt.Errorf("cache %q: %w", req.Key, err))
		return
	}

	cache := &Cache{
		Repo:    j.scope.Repo,
		Ref:     j.scope.Ref,
		Key:     req.Key,
		Version: req.Version,
		Size:    req.Size,
	}
	if cache.Size == 0 {
		cache.Size = -1 // old actions/cache@v2 doesn't send size
	}

	if err := InsertCache(h.db, cache); err != nil {
		h.responseJSON(w, r, 500, err)
		return
	}
	j.reserved.Store(cache.ID, struct{}{})
	h.responseJSON(w, r, 200, map[string]any{
		"cacheId": cache.ID,
	})
}

// PATCH /_apis/artifactcache/caches/:id
func (h *Handler) upload(w http.ResponseWriter, r *http.Request, params httprouter.Params, j *job) {
	id, err := strconv.ParseInt(params.ByName("id"), 10, 64)
	if err != nil {
		h.responseJSON(w, r, 400, err)
		return
	}
	if _, ok := j.reserved.Load(id); !ok {
		h.responseJSON(w, r, 404, fmt.Errorf("cache %d: not reserved by this job", id))
		return
	}

	cache, err := GetCache(h.db, id)
	if err != nil {
		h.responseJSON(w, r, 500, err)
		return
	}
	if cache == nil {
		h.responseJSON(w, r, 400, fmt.Errorf("cache %d: not reserved", id))
		return
	}
	if cache.Complete {
		h.responseJSON(w, r, 400, fmt.Errorf("cache %v %q: already complete", cache.ID, cache.Key))
		return
	}

	start, stop, err := parseContentRange(r.Header.Get("Content-Range"))
	if err != nil {
		h.responseJSON(w, r, 400, err)
		return
	}
	if start < 0 {
		h.responseJSON(w, r, 400, fmt.Errorf("cache %d: negative offset %d", id, start))
		return
	}
	if err := h.makeRoom(max(stop-start+1, 0)); err != nil {
		h.storage.Remove(uint64(cache.ID))
		h.responseJSON(w, r, spaceStatus(err), fmt.Errorf("cache %d: %w", id, err))
		return
	}
	// Charge the chunk against the job's budget as it streams in; one byte
	// past the budget aborts the upload, and so does the volume dropping
	// below its free-space floor.
	body := &budgetReader{r: r.Body, j: j, max: h.maxJobBytes.Load(), h: h}
	if err := h.storage.Write(uint64(cache.ID), start, body); err != nil {
		switch {
		case errors.Is(err, errOverBudget):
			h.storage.Remove(uint64(cache.ID))
			h.responseJSON(w, r, 413, fmt.Errorf("cache %d: %w", id, err))
		case errors.Is(err, errNoSpace):
			h.storage.Remove(uint64(cache.ID))
			h.responseJSON(w, r, 507, fmt.Errorf("cache %d: %w", id, err))
		default:
			h.responseJSON(w, r, 500, err)
		}
		return
	}
	TouchCache(h.db, id)
	h.responseJSON(w, r, 200)
}

// POST /_apis/artifactcache/caches/:id
func (h *Handler) commit(w http.ResponseWriter, r *http.Request, params httprouter.Params, j *job) {
	id, err := strconv.ParseInt(params.ByName("id"), 10, 64)
	if err != nil {
		h.responseJSON(w, r, 400, err)
		return
	}
	if _, ok := j.reserved.Load(id); !ok {
		h.responseJSON(w, r, 404, fmt.Errorf("cache %d: not reserved by this job", id))
		return
	}

	cache, err := GetCache(h.db, id)
	if err != nil {
		h.responseJSON(w, r, 500, err)
		return
	}
	if cache == nil {
		h.responseJSON(w, r, 400, fmt.Errorf("cache %d: not reserved", id))
		return
	}
	if cache.Complete {
		h.responseJSON(w, r, 400, fmt.Errorf("cache %v %q: already complete", cache.ID, cache.Key))
		return
	}

	size, err := h.storage.Commit(uint64(cache.ID), cache.Size)
	if err != nil {
		h.responseJSON(w, r, 500, err)
		return
	}

	if err := CompleteCache(h.db, id, size); err != nil {
		h.responseJSON(w, r, 500, err)
		return
	}
	h.responseJSON(w, r, 200)
}

// GET /_apis/artifactcache/artifacts/:id
func (h *Handler) get(w http.ResponseWriter, r *http.Request, params httprouter.Params, j *job) {
	id, err := strconv.ParseInt(params.ByName("id"), 10, 64)
	if err != nil {
		h.responseJSON(w, r, 400, err)
		return
	}
	cache, err := GetCache(h.db, id)
	if err != nil {
		h.responseJSON(w, r, 500, err)
		return
	}
	// Out-of-scope and missing entries look the same, so ids can't be probed.
	if cache == nil || !cache.Complete || !j.scope.canRead(cache) {
		h.responseJSON(w, r, 404, fmt.Errorf("cache %d: not found", id))
		return
	}
	TouchCache(h.db, id)
	h.storage.Serve(w, r, uint64(id))
}

// POST /_apis/artifactcache/clean
func (h *Handler) clean(w http.ResponseWriter, _ *http.Request, _ httprouter.Params, _ *job) {
	h.responseJSON(w, nil, 200)
}

// scopedHandle is an artifact-cache handler that runs for an authenticated job.
type scopedHandle func(http.ResponseWriter, *http.Request, httprouter.Params, *job)

// authed resolves the :token path segment to a registered job, refusing the
// request with 401 when there is none.
func (h *Handler) authed(handler scopedHandle) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
		j := h.lookupJob(params.ByName("token"))
		if j == nil {
			h.responseJSON(w, nil, 401, errors.New("unknown or expired cache token"))
			return
		}
		if !j.hasScope() {
			h.responseJSON(w, nil, 403, errors.New("job has no artifact cache scope"))
			return
		}
		handler(w, r, params, j)
	}
}

// authedAction admits a request for an action source only from a job it
// was resolved for: action sources can be private repos fetched with some
// job's token, so no other job may read them (#9).
func (h *Handler) authedAction(handler httprouter.Handle) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
		j := h.lookupJob(params.ByName("token"))
		if j == nil {
			http.Error(w, "unknown or expired cache token", http.StatusUnauthorized)
			return
		}
		if !j.actions[params.ByName("dir")] {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		handler(w, r, params)
	}
}

var errOverBudget = errors.New("job cache upload budget exceeded")

// maxReserveBody caps the JSON body of a reservation.
const maxReserveBody = 64 << 10

// spaceStatus is the HTTP status for a makeRoom error.
func spaceStatus(err error) int {
	if errors.Is(err, errNoSpace) {
		return http.StatusInsufficientStorage
	}
	return http.StatusInternalServerError
}

func (h *Handler) middleware(handler httprouter.Handle) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
		slog.Debug("cache request", "method", r.Method, "path", redactToken(r.URL.Path))
		handler(w, r, params)
		go h.gcCache()
	}
}

const (
	keepUsed   = 30 * 24 * time.Hour
	keepUnused = 7 * 24 * time.Hour
	keepTemp   = 5 * time.Minute
	keepOld    = 5 * time.Minute
)

func (h *Handler) gcCache() {
	if !h.gcing.CompareAndSwap(false, true) {
		return
	}
	defer h.gcing.Store(false)

	if time.Since(h.gcAt) < time.Hour {
		return
	}
	h.gcAt = time.Now()
	h.pruneJobs(h.gcAt)

	// Remove legacy entries written before caches were scoped to a repo
	// and ref: no job can read them.
	caches, _ := FindExpired(h.db, "repo = ''")
	for _, c := range caches {
		h.storage.Remove(uint64(c.ID))
		_ = DeleteCache(h.db, c.ID)
	}

	// Remove incomplete caches older than keepTemp.
	caches, _ = FindExpired(h.db,
		"used_at < ? AND complete = 0", time.Now().Add(-keepTemp).Unix())
	for _, c := range caches {
		h.storage.Remove(uint64(c.ID))
		_ = DeleteCache(h.db, c.ID)
	}

	// Remove unused caches older than keepUnused.
	caches, _ = FindExpired(h.db,
		"used_at < ?", time.Now().Add(-keepUnused).Unix())
	for _, c := range caches {
		h.storage.Remove(uint64(c.ID))
		_ = DeleteCache(h.db, c.ID)
	}

	// Remove all caches older than keepUsed.
	caches, _ = FindExpired(h.db,
		"created_at < ?", time.Now().Add(-keepUsed).Unix())
	for _, c := range caches {
		h.storage.Remove(uint64(c.ID))
		_ = DeleteCache(h.db, c.ID)
	}

	// Remove duplicate caches (same key+version), keep the newest.
	caches, _ = FindDuplicates(h.db, time.Now().Add(-keepOld).Unix())
	for _, c := range caches {
		h.storage.Remove(uint64(c.ID))
		_ = DeleteCache(h.db, c.ID)
	}
}

func (h *Handler) responseJSON(w http.ResponseWriter, r *http.Request, code int, v ...any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	var data []byte
	if len(v) == 0 || v[0] == nil {
		data, _ = json.Marshal(struct{}{})
	} else if err, ok := v[0].(error); ok {
		if r != nil {
			slog.Error("cache error", "method", r.Method, "path", redactToken(r.URL.Path), "error", err)
		}
		data, _ = json.Marshal(map[string]any{"error": err.Error()})
	} else {
		data, _ = json.Marshal(v[0])
	}
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

// redactToken hides the job token in a /cache/<token>/... path for logging.
func redactToken(path string) string {
	rest, ok := strings.CutPrefix(path, "/cache/")
	if !ok {
		return path
	}
	if _, tail, found := strings.Cut(rest, "/"); found {
		return "/cache/***/" + tail
	}
	return "/cache/***"
}

func parseContentRange(s string) (int64, int64, error) {
	s, _, _ = strings.Cut(strings.TrimPrefix(s, "bytes "), "/")
	s1, s2, _ := strings.Cut(s, "-")
	start, err := strconv.ParseInt(s1, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("parse %q: %w", s, err)
	}
	stop, err := strconv.ParseInt(s2, 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("parse %q: %w", s, err)
	}
	return start, stop, nil
}

// GET /cache/:token/_apis/actions/:dir/tar
func (h *Handler) serveAction(w http.ResponseWriter, r *http.Request, params httprouter.Params) {
	dir := params.ByName("dir")
	if !isSafeActionDir(dir) {
		http.Error(w, "invalid action dir", http.StatusBadRequest)
		return
	}
	actionPath := filepath.Join(h.dir, "actions-repo-cache", dir)
	info, err := os.Stat(actionPath)
	if err != nil || !info.IsDir() {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/x-tar")
	if err := tarDir(w, actionPath, []string{".git"}); err != nil {
		// Headers are already written; we can't switch to JSON error here.
		// Log and let the connection drop with a truncated tar — the client
		// will see archive/tar.ErrHeader on parse and retry.
		slog.Error("serve action tar", "dir", dir, "error", err)
	}
}

// isSafeActionDir validates that dir is a single component matching the charset
// produced by ActionRef.ActionDir() in pkg/actions/resolve.go: ASCII letters
// (either case), digits, dash, and underscore. No slashes, no dots — both
// would let path traversal escape the actions cache root.
func isSafeActionDir(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == '-':
		case r == '_':
		default:
			return false
		}
	}
	return true
}
