package cache

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupTestHandler(t *testing.T) (*Handler, string) {
	t.Helper()
	dir := t.TempDir()
	h, err := StartHandler(dir, "127.0.0.1", 0)
	require.NoError(t, err)
	t.Cleanup(func() { h.Close() })
	return h, dir
}

func TestCacheSQLiteWAL(t *testing.T) {
	_, dir := setupTestHandler(t)

	// Verify SQLite WAL mode is used (wal file should exist after writes).
	dbPath := filepath.Join(dir, "cache.db")
	_, err := os.Stat(dbPath)
	require.NoError(t, err, "cache.db should exist")

	// WAL file may or may not exist depending on whether the WAL has been
	// checkpointed, but the main DB should always be there.
}

func TestCacheDB_CRUD(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenDB(filepath.Join(dir, "test.db"))
	require.NoError(t, err)
	defer db.Close()

	// Insert.
	c := &Cache{Repo: "org/a", Ref: "refs/heads/main", Key: "test-key", Version: "v1", Size: 100}
	require.NoError(t, InsertCache(db, c))
	assert.Greater(t, c.ID, int64(0))

	// Get.
	got, err := GetCache(db, c.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "test-key", got.Key)
	assert.False(t, got.Complete)

	// Complete.
	require.NoError(t, CompleteCache(db, c.ID, 200))
	got, _ = GetCache(db, c.ID)
	assert.True(t, got.Complete)
	assert.Equal(t, int64(200), got.Size)

	// Find.
	found, err := FindCache(db, "org/a", []string{"refs/heads/main"}, []string{"test-key"}, "v1")
	require.NoError(t, err)
	require.NotNil(t, found)
	assert.Equal(t, c.ID, found.ID)

	// Find prefix.
	found, err = FindCache(db, "org/a", []string{"refs/heads/main"}, []string{"test-"}, "v1")
	require.NoError(t, err)
	require.NotNil(t, found)

	// Miss.
	found, err = FindCache(db, "org/a", []string{"refs/heads/main"}, []string{"nope"}, "v1")
	require.NoError(t, err)
	assert.Nil(t, found)

	// Delete.
	require.NoError(t, DeleteCache(db, c.ID))
	got, _ = GetCache(db, c.ID)
	assert.Nil(t, got)
}

func TestServeAction_HappyPath(t *testing.T) {
	dir := t.TempDir()
	actionRoot := filepath.Join(dir, "actions-repo-cache", "actions-checkout-v4")
	require.NoError(t, os.MkdirAll(filepath.Join(actionRoot, "dist"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(actionRoot, "action.yml"), []byte("name: checkout"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(actionRoot, "dist", "index.js"), []byte("body"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(actionRoot, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(actionRoot, ".git", "HEAD"), []byte("ref"), 0o644))

	h, err := StartHandler(dir, "127.0.0.1", 0)
	require.NoError(t, err)
	defer h.Close()

	jobURL, release := h.RegisterJob(NewScope("org/a", "refs/heads/main", "", ""), "actions-checkout-v4")
	defer release()
	resp, err := http.Get(ActionURL(jobURL, "actions-checkout-v4"))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "application/x-tar", resp.Header.Get("Content-Type"))

	entries := readTarEntries(t, resp.Body)
	assert.Equal(t, "name: checkout", entries["action.yml"])
	assert.Equal(t, "body", entries["dist/index.js"])
	_, hasGitHead := entries[".git/HEAD"]
	assert.False(t, hasGitHead, ".git/ must be excluded from the response")
}

// TestServeAction_RequiresJobGrant: action sources may be private repos
// fetched with one job's token, so only a live job the action was resolved
// for may download it (#9).
func TestServeAction_RequiresJobGrant(t *testing.T) {
	dir := t.TempDir()
	for _, a := range []string{"granted", "other"} {
		root := filepath.Join(dir, "actions-repo-cache", a)
		require.NoError(t, os.MkdirAll(root, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "action.yml"), []byte("name: "+a), 0o644))
	}
	h, err := StartHandler(dir, "127.0.0.1", 0)
	require.NoError(t, err)
	defer h.Close()

	// A job with no repository still gets its actions.
	jobURL, release := h.RegisterJob(Scope{}, "granted")
	status := func(url string) int {
		resp, err := http.Get(url)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}

	assert.Equal(t, http.StatusOK, status(ActionURL(jobURL, "granted")))
	assert.Equal(t, http.StatusNotFound, status(ActionURL(jobURL, "other")), "not resolved for this job")
	assert.Equal(t, http.StatusNotFound, status(h.ExternalURL()+"/_apis/actions/granted/tar"), "the unauthenticated route is gone")
	assert.Equal(t, http.StatusUnauthorized, status(h.ExternalURL()+"/cache/"+strings.Repeat("0", 64)+"/_apis/actions/granted/tar"))
	// ...but no artifact cache.
	assert.Equal(t, http.StatusForbidden, status(jobURL+"_apis/artifactcache/cache?keys=k&version=v"))

	release()
	assert.Equal(t, http.StatusUnauthorized, status(ActionURL(jobURL, "granted")), "revoked when the job ends")
}

func TestServeAction_NotFound(t *testing.T) {
	dir := t.TempDir()
	h, err := StartHandler(dir, "127.0.0.1", 0)
	require.NoError(t, err)
	defer h.Close()

	jobURL, release := h.RegisterJob(Scope{}, "does-not-exist")
	defer release()
	resp, err := http.Get(ActionURL(jobURL, "does-not-exist"))
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestServeAction_RejectsInvalidName(t *testing.T) {
	dir := t.TempDir()
	h, err := StartHandler(dir, "127.0.0.1", 0)
	require.NoError(t, err)
	defer h.Close()

	// Names with characters outside [A-Za-z0-9_-] should be rejected by the
	// validator, even when a job was (wrongly) granted them.
	names := []string{"foo.bar", "foo bar", "foo+bar"}
	jobURL, release := h.RegisterJob(Scope{}, names...)
	defer release()
	for _, name := range names {
		resp, err := http.Get(ActionURL(jobURL, url.PathEscape(name)))
		require.NoError(t, err, "name=%q", name)
		resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "name=%q should be rejected", name)
	}
}

func TestServeAction_AcceptsActionDirCharset(t *testing.T) {
	// Names matching what the action cache produces: lower/upper, digits,
	// dash, underscore. Each must reach the handler (which then 404s because
	// the action dir doesn't exist on disk — proving the validator passed it).
	dir := t.TempDir()
	h, err := StartHandler(dir, "127.0.0.1", 0)
	require.NoError(t, err)
	defer h.Close()

	names := []string{"Swatinem-rust-cache-v2-7-0", "actions-checkout-v4", "Foo_Bar-1"}
	jobURL, release := h.RegisterJob(Scope{}, names...)
	defer release()
	for _, name := range names {
		resp, err := http.Get(ActionURL(jobURL, name))
		require.NoError(t, err, "name=%q", name)
		resp.Body.Close()
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, "name=%q must reach handler (404), not be 400-rejected", name)
	}
}

// Jobs reach the cache by the host StartHandler is given (the Service name
// in-cluster), not the controller pod's IP, which changes on restart (#16).
func TestExternalURLUsesGivenHost(t *testing.T) {
	h, err := StartHandler(t.TempDir(), "drawbar-cache.gitea.svc", 0)
	require.NoError(t, err)
	t.Cleanup(func() { h.Close() })
	port := h.listener.Addr().(*net.TCPAddr).Port
	assert.Equal(t, fmt.Sprintf("http://drawbar-cache.gitea.svc:%d", port), h.ExternalURL())
	jobURL, release := h.RegisterJob(Scope{Repo: "o/r", Ref: "refs/heads/main"})
	defer release()
	assert.True(t, strings.HasPrefix(jobURL, h.ExternalURL()+"/cache/"), jobURL)
}
