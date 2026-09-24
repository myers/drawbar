package cache

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// jobClient speaks the actions/cache protocol against one job's scoped
// ACTIONS_CACHE_URL, the way @actions/cache does: base URL + "_apis/...".
type jobClient struct {
	t    *testing.T
	base string
}

func newJob(t *testing.T, h *Handler, s Scope) (*jobClient, func()) {
	t.Helper()
	url, release := h.RegisterJob(s)
	require.True(t, strings.HasSuffix(url, "/"), "ACTIONS_CACHE_URL must end in /: %q", url)
	return &jobClient{t: t, base: url}, release
}

func (c *jobClient) do(method, path string, body io.Reader, hdr map[string]string) (int, []byte) {
	c.t.Helper()
	req, err := http.NewRequest(method, c.base+path, body)
	require.NoError(c.t, err)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (c *jobClient) reserve(key string, size int) (int, int64) {
	c.t.Helper()
	body, _ := json.Marshal(map[string]any{"key": key, "version": "v1", "cacheSize": size})
	code, b := c.do("POST", "_apis/artifactcache/caches", bytes.NewReader(body), nil)
	var r struct {
		CacheID int64 `json:"cacheId"`
	}
	_ = json.Unmarshal(b, &r)
	return code, r.CacheID
}

func (c *jobClient) upload(id int64, data []byte) int {
	c.t.Helper()
	code, _ := c.do("PATCH", fmt.Sprintf("_apis/artifactcache/caches/%d", id), bytes.NewReader(data),
		map[string]string{"Content-Range": fmt.Sprintf("bytes 0-%d/*", len(data)-1)})
	return code
}

func (c *jobClient) commit(id int64, size int) int {
	c.t.Helper()
	body, _ := json.Marshal(map[string]any{"size": size})
	code, _ := c.do("POST", fmt.Sprintf("_apis/artifactcache/caches/%d", id), bytes.NewReader(body), nil)
	return code
}

// save runs reserve+upload+commit and returns the cache id.
func (c *jobClient) save(key string, data []byte) int64 {
	c.t.Helper()
	code, id := c.reserve(key, len(data))
	require.Equal(c.t, 200, code)
	require.Equal(c.t, 200, c.upload(id, data))
	require.Equal(c.t, 200, c.commit(id, len(data)))
	return id
}

// find returns the HTTP status and, on a hit, the archiveLocation.
func (c *jobClient) find(keys string) (int, string) {
	c.t.Helper()
	code, b := c.do("GET", "_apis/artifactcache/cache?keys="+keys+"&version=v1", nil, nil)
	var r struct {
		ArchiveLocation string `json:"archiveLocation"`
	}
	_ = json.Unmarshal(b, &r)
	return code, r.ArchiveLocation
}

func (c *jobClient) get(id int64) (int, []byte) {
	c.t.Helper()
	return c.do("GET", fmt.Sprintf("_apis/artifactcache/artifacts/%d", id), nil, nil)
}

func httpGet(t *testing.T, url string) (int, []byte) {
	t.Helper()
	resp, err := http.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

var (
	mainA = NewScope("org/a", "refs/heads/main", "", "main")
	mainB = NewScope("org/b", "refs/heads/main", "", "main")
	prA   = NewScope("org/a", "refs/pull/7/head", "main", "main")
)

func TestNewScope_ReadRefs(t *testing.T) {
	assert.Equal(t, []string{"refs/heads/main"}, mainA.ReadRefs)
	assert.Equal(t, "refs/pull/7/head", prA.Ref)
	assert.Equal(t, []string{"refs/pull/7/head", "refs/heads/main"}, prA.ReadRefs)

	feat := NewScope("org/a", "refs/heads/feat", "", "main")
	assert.Equal(t, []string{"refs/heads/feat", "refs/heads/main"}, feat.ReadRefs)

	// PR into a non-default branch reads its base, then the default branch.
	pr := NewScope("org/a", "refs/pull/8/head", "release", "main")
	assert.Equal(t, []string{"refs/pull/8/head", "refs/heads/release", "refs/heads/main"}, pr.ReadRefs)

	// Full refs pass through unchanged.
	pr = NewScope("org/a", "refs/pull/8/head", "refs/heads/release", "")
	assert.Equal(t, []string{"refs/pull/8/head", "refs/heads/release"}, pr.ReadRefs)
}

func TestScopedCache_RoundTrip(t *testing.T) {
	h, _ := setupTestHandler(t)
	job, release := newJob(t, h, mainA)
	defer release()

	data := []byte("hello cache world")
	id := job.save("go-build-abc123", data)

	code, loc := job.find("go-build-abc123")
	require.Equal(t, 200, code)
	require.NotEmpty(t, loc)
	code, got := httpGet(t, loc)
	assert.Equal(t, 200, code)
	assert.Equal(t, data, got)

	code, _ = job.find("go-build-")
	assert.Equal(t, 200, code)

	code, got = job.get(id)
	assert.Equal(t, 200, code)
	assert.Equal(t, data, got)
}

func TestScopedCache_UnscopedAndUnknownTokenRejected(t *testing.T) {
	h, _ := setupTestHandler(t)
	job, release := newJob(t, h, mainA)
	id := job.save("k", []byte("secret"))

	// The old unauthenticated routes are gone.
	code, _ := httpGet(t, fmt.Sprintf("%s%s/artifacts/%d", h.ExternalURL(), urlBase, id))
	assert.Equal(t, 404, code)
	code, _ = httpGet(t, h.ExternalURL()+urlBase+"/cache?keys=k&version=v1")
	assert.Equal(t, 404, code)

	// A made-up token is refused.
	bogus := &jobClient{t: t, base: h.ExternalURL() + "/cache/deadbeef/"}
	code, _ = bogus.get(id)
	assert.Equal(t, 401, code)
	code, _ = bogus.find("k")
	assert.Equal(t, 401, code)

	// Once the job ends, its token stops working.
	release()
	code, _ = job.get(id)
	assert.Equal(t, 401, code)
}

func TestScopedCache_OtherRepoCannotReadOrEnumerate(t *testing.T) {
	h, _ := setupTestHandler(t)
	a, relA := newJob(t, h, mainA)
	defer relA()
	b, relB := newJob(t, h, mainB)
	defer relB()

	id := a.save("Linux-node-abc", []byte("repo a"))

	code, _ := b.find("Linux-node-abc")
	assert.Equal(t, 204, code)
	code, _ = b.get(id)
	assert.Equal(t, 404, code)

	// Repo B's own entry with the same key stays separate.
	b.save("Linux-node-abc", []byte("repo b"))
	code, loc := a.find("Linux-node-abc")
	require.Equal(t, 200, code)
	_, got := httpGet(t, loc)
	assert.Equal(t, []byte("repo a"), got)
}

func TestScopedCache_PRWritesNeverReachBaseBranch(t *testing.T) {
	h, _ := setupTestHandler(t)
	m, relM := newJob(t, h, mainA)
	defer relM()
	pr, relPR := newJob(t, h, prA)
	defer relPR()

	// PR reads the base branch's cache.
	m.save("deps-1", []byte("from main"))
	code, loc := pr.find("deps-1")
	require.Equal(t, 200, code)
	_, got := httpGet(t, loc)
	assert.Equal(t, []byte("from main"), got)

	// PR's own write shadows main's for the PR, never for main.
	pr.save("deps-1", []byte("from pr"))
	code, loc = pr.find("deps-1")
	require.Equal(t, 200, code)
	_, got = httpGet(t, loc)
	assert.Equal(t, []byte("from pr"), got)

	code, loc = m.find("deps-1")
	require.Equal(t, 200, code)
	_, got = httpGet(t, loc)
	assert.Equal(t, []byte("from main"), got)

	prOnly := pr.save("pr-only", []byte("poison"))
	code, _ = m.find("pr-only")
	assert.Equal(t, 204, code)
	code, _ = m.get(prOnly)
	assert.Equal(t, 404, code)
}

func TestScopedCache_OnlyReserverCanUploadAndCommit(t *testing.T) {
	h, _ := setupTestHandler(t)
	a1, rel1 := newJob(t, h, mainA)
	defer rel1()
	a2, rel2 := newJob(t, h, mainA)
	defer rel2()

	code, id := a1.reserve("k", 4)
	require.Equal(t, 200, code)
	assert.Equal(t, 404, a2.upload(id, []byte("evil")))
	assert.Equal(t, 404, a2.commit(id, 4))
	assert.Equal(t, 200, a1.upload(id, []byte("good")))
	assert.Equal(t, 200, a1.commit(id, 4))
}

func TestScopedCache_JobByteBudget(t *testing.T) {
	h, _ := setupTestHandler(t)
	h.SetMaxJobBytes(10)
	job, release := newJob(t, h, mainA)
	defer release()

	// A declared size over budget is refused up front.
	code, _ := job.reserve("big", 11)
	assert.Equal(t, 400, code)

	code, id := job.reserve("ok", 6)
	require.Equal(t, 200, code)
	assert.Equal(t, 200, job.upload(id, []byte("123456")))
	code, _ = job.reserve("over", 5)
	assert.Equal(t, 400, code, "budget already spent")

	// Uploads are charged as they arrive, whatever size was declared, and
	// bytes sent past the budget stay spent.
	job2, release2 := newJob(t, h, mainA)
	defer release2()
	code, id = job2.reserve("sneaky", 4)
	require.Equal(t, 200, code)
	assert.Equal(t, 413, job2.upload(id, bytes.Repeat([]byte("x"), 11)))
	code, _ = job2.reserve("after", 1)
	assert.Equal(t, 400, code)
}

func TestScopedCache_ReservationCap(t *testing.T) {
	h, _ := setupTestHandler(t)
	job, release := newJob(t, h, mainA)
	defer release()

	for i := 0; i < maxJobReservations; i++ {
		code, _ := job.reserve(fmt.Sprintf("k%d", i), 1)
		require.Equal(t, 200, code)
	}
	code, _ := job.reserve("one-too-many", 1)
	assert.Equal(t, 429, code)
}

func TestFindDuplicates_ScopedPerRepoAndRef(t *testing.T) {
	db, err := OpenDB(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	defer db.Close()

	// Same key+version in three scopes: none is a duplicate of another, so a
	// newer PR write can never get main's entry garbage-collected.
	for _, s := range []struct{ repo, ref string }{
		{"org/a", "refs/heads/main"}, {"org/a", "refs/pull/1/head"}, {"org/b", "refs/heads/main"},
	} {
		c := &Cache{Repo: s.repo, Ref: s.ref, Key: "k", Version: "v1"}
		require.NoError(t, InsertCache(db, c))
		require.NoError(t, CompleteCache(db, c.ID, 1))
	}
	dups, err := FindDuplicates(db, 1<<62)
	require.NoError(t, err)
	assert.Empty(t, dups)
}

func TestOpenDB_MigratesUnscopedRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := OpenDB(path)
	require.NoError(t, err)
	// Simulate a pre-scoping database: drop the new columns' table and
	// recreate the old shape with one row.
	_, err = db.Exec(`DROP TABLE caches;
		CREATE TABLE caches (id INTEGER PRIMARY KEY AUTOINCREMENT, key TEXT NOT NULL,
		version TEXT NOT NULL, size INTEGER NOT NULL DEFAULT 0, complete INTEGER NOT NULL DEFAULT 0,
		used_at INTEGER NOT NULL, created_at INTEGER NOT NULL);
		INSERT INTO caches (key, version, size, complete, used_at, created_at) VALUES ('k','v1',1,1,1,1);`)
	require.NoError(t, err)
	db.Close()

	db, err = OpenDB(path)
	require.NoError(t, err)
	defer db.Close()

	// The legacy row has no scope, so no job can ever see it.
	got, err := FindCache(db, "", []string{""}, []string{"k"}, "v1")
	require.NoError(t, err)
	assert.Nil(t, got)
	old, err := FindExpired(db, "repo = ''")
	require.NoError(t, err)
	assert.Len(t, old, 1)
}
