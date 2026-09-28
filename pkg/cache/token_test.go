package cache

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tokenOf(t *testing.T, jobURL string) string {
	t.Helper()
	rest, ok := strings.CutPrefix(jobURL[strings.Index(jobURL, "/cache/"):], "/cache/")
	require.True(t, ok, jobURL)
	return strings.TrimSuffix(rest, "/")
}

func testKey(b byte) []byte {
	k := make([]byte, KeySize)
	for i := range k {
		k[i] = b
	}
	return k
}

func TestVerify(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	key := testKey(1)
	good, err := sign(key, claims{ID: randomID(), Exp: now.Add(time.Minute).Unix(), Repo: "o/r", Ref: "refs/heads/main"})
	require.NoError(t, err)

	c, err := verify(key, good, now)
	require.NoError(t, err)
	assert.Equal(t, "o/r", c.Repo)

	_, err = verify(testKey(2), good, now)
	assert.Error(t, err, "another key's token")
	_, err = verify(key, good, now.Add(time.Minute))
	assert.Error(t, err, "expired")

	// Rewriting the claims (another repo) breaks the MAC.
	p, sig, _ := strings.Cut(good, ".")
	forged, _ := sign(testKey(9), claims{ID: randomID(), Exp: now.Add(time.Hour).Unix(), Repo: "o/other", Ref: "refs/heads/main"})
	fp, _, _ := strings.Cut(forged, ".")
	_, err = verify(key, fp+"."+sig, now)
	assert.Error(t, err, "payload swapped under a valid MAC")
	for _, bad := range []string{"", ".", p, p + ".", "." + sig, strings.Repeat("0", 64)} {
		_, err = verify(key, bad, now)
		assert.Error(t, err, "%q", bad)
	}
}

func TestIssuer_TokensSurviveServerRestartAndDieOnRevoke(t *testing.T) {
	dir := t.TempDir()
	auth := Auth{Key: testKey(3), RevokeDir: t.TempDir()}
	h, err := StartHandlerAuth(dir, "127.0.0.1", 0, auth)
	require.NoError(t, err)

	iss := NewIssuer(auth.Key, h.ExternalURL(), time.Hour, auth.RevokeDir)
	url, release := iss.RegisterJob(NewScope("org/a", "refs/heads/main", "", ""))
	c := &jobClient{t: t, base: url}
	c.save("k", []byte("abc"))

	// The cache server restarts (its container, say): the token is still
	// good, since it is verified, not looked up.
	require.NoError(t, h.Close())
	port := h.listener.Addr().(*net.TCPAddr).Port
	h2, err := StartHandlerAuth(dir, "127.0.0.1", uint16(port), auth)
	require.NoError(t, err)
	defer h2.Close()
	code, _ := c.find("k")
	assert.Equal(t, http.StatusOK, code)

	// A server with another key refuses it.
	other, err := StartHandlerAuth(t.TempDir(), "127.0.0.1", 0, Auth{Key: testKey(4)})
	require.NoError(t, err)
	defer other.Close()
	code, _ = (&jobClient{t: t, base: other.jobURL(tokenOf(t, url))}).do("GET", "_apis/artifactcache/cache?keys=k&version=v1", nil, nil)
	assert.Equal(t, http.StatusUnauthorized, code)

	release()
	entries, err := os.ReadDir(auth.RevokeDir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "release marks the token revoked")
	code, _ = c.do("GET", "_apis/artifactcache/cache?keys=k&version=v1", nil, nil)
	assert.Equal(t, http.StatusUnauthorized, code, "revoked")
}

func TestIssuer_ExpiredTokenRefused(t *testing.T) {
	auth := Auth{Key: testKey(5), RevokeDir: t.TempDir()}
	h, err := StartHandlerAuth(t.TempDir(), "127.0.0.1", 0, auth)
	require.NoError(t, err)
	defer h.Close()
	iss := NewIssuer(auth.Key, h.ExternalURL(), time.Minute, auth.RevokeDir)
	iss.now = func() time.Time { return time.Now().Add(-2 * time.Minute) }
	url, _ := iss.RegisterJob(NewScope("org/a", "refs/heads/main", "", ""))
	code, _ := (&jobClient{t: t, base: url}).do("GET", "_apis/artifactcache/cache?keys=k&version=v1", nil, nil)
	assert.Equal(t, http.StatusUnauthorized, code)
}

func TestIssuer_ActionGrantIsSigned(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"granted", "other"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "actions-repo-cache", d), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "actions-repo-cache", d, "action.yml"), []byte("name: x\n"), 0o644))
	}
	auth := Auth{Key: testKey(6), RevokeDir: t.TempDir()}
	h, err := StartHandlerAuth(dir, "127.0.0.1", 0, auth)
	require.NoError(t, err)
	defer h.Close()
	url, release := NewIssuer(auth.Key, h.ExternalURL(), time.Hour, auth.RevokeDir).RegisterJob(Scope{}, "granted")
	defer release()
	get := func(u string) int {
		resp, err := http.Get(u)
		require.NoError(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusOK, get(ActionURL(url, "granted")))
	assert.Equal(t, http.StatusNotFound, get(ActionURL(url, "other")))
}

func TestRevokeFile_SweepsExpiredMarks(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, randomID())
	require.NoError(t, os.WriteFile(old, nil, 0o644))
	past := time.Now().Add(-3 * time.Hour)
	require.NoError(t, os.Chtimes(old, past, past))
	id := randomID()
	require.NoError(t, revokeFile(dir, id, time.Now(), time.Hour))
	_, err := os.Stat(old)
	assert.True(t, os.IsNotExist(err), "a mark past ttl is swept")
	_, err = os.Stat(filepath.Join(dir, id))
	assert.NoError(t, err)
}

func TestLoadOrCreateKey_RacersAgree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	keys := make([][]byte, 8)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			k, err := LoadOrCreateKey(path)
			assert.NoError(t, err)
			keys[i] = k
		}()
	}
	wg.Wait()
	for _, k := range keys {
		assert.Len(t, k, KeySize)
		assert.Equal(t, keys[0], k)
	}
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	got, err := WaitForKey(context.Background(), path)
	require.NoError(t, err)
	assert.Equal(t, keys[0], got)
}

func TestWaitForKey_TimesOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := WaitForKey(ctx, filepath.Join(t.TempDir(), "key"))
	assert.Error(t, err)
}

func TestStartHandlerAuth_RejectsBadKey(t *testing.T) {
	_, err := StartHandlerAuth(t.TempDir(), "127.0.0.1", 0, Auth{Key: []byte("short")})
	assert.Error(t, err)
}
