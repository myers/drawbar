package actions

import (
	"encoding/base64"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myers/drawbar/internal/gittest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testRepo is a bare repo at <root>/<org>/<repo>.git plus a work tree to
// commit from.
type testRepo struct {
	t    *testing.T
	work string
	bare string
}

func newTestRepo(t *testing.T, root, org, repo string) *testRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	r := &testRepo{t: t, work: t.TempDir(), bare: filepath.Join(root, org, repo+".git")}
	run(t, "", "git", "init", "-q", "--bare", "-b", "main", r.bare)
	run(t, r.work, "git", "init", "-q", "-b", "main")
	run(t, r.work, "git", "config", "user.email", "test@test.com")
	run(t, r.work, "git", "config", "user.name", "Test")
	run(t, r.work, "git", "remote", "add", "origin", r.bare)
	return r
}

// commit commits an action named name to main, pushes, and returns the
// commit ID.
func (r *testRepo) commit(name string) string {
	r.t.Helper()
	yml := "name: " + name + "\nruns:\n  using: node20\n  main: index.js\n"
	require.NoError(r.t, os.WriteFile(filepath.Join(r.work, "action.yml"), []byte(yml), 0o644))
	run(r.t, r.work, "git", "add", ".")
	run(r.t, r.work, "git", "commit", "-q", "-m", name)
	run(r.t, r.work, "git", "push", "-q", "-f", "origin", "main", "--tags")
	out, err := exec.Command("git", "-C", r.work, "rev-parse", "HEAD").Output()
	require.NoError(r.t, err)
	return strings.TrimSpace(string(out))
}

func (r *testRepo) tag(name string) {
	r.t.Helper()
	run(r.t, r.work, "git", "tag", "-f", "-a", "-m", name, name)
	run(r.t, r.work, "git", "push", "-q", "-f", "origin", "refs/tags/"+name)
}

// clock is a settable ActionCache clock.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newHTTPCache(t *testing.T, p Policy) (*ActionCache, *clock) {
	c := NewActionCache(t.TempDir())
	c.SetPolicy(p)
	clk := &clock{t: time.Now()}
	c.now = clk.now
	return c, clk
}

func TestLoadAction_PinnedToCommitSHA(t *testing.T) {
	root := t.TempDir()
	repo := newTestRepo(t, root, "acme", "act")
	first := repo.commit("first")
	repo.commit("second")
	srv := gittest.Serve(t, root)
	cache, _ := newHTTPCache(t, Policy{})

	meta, err := cache.LoadAction(&ActionRef{Org: "acme", Repo: "act", Ref: first}, srv.URL, "")
	require.NoError(t, err)
	assert.Equal(t, first, meta.Commit)
	assert.Equal(t, "first", meta.Action.Name, "a SHA gets that commit, not the branch tip")
	assert.Equal(t, srv.URL+"/acme/act.git", meta.Source)

	// A SHA's clone is reused forever, with no request upstream.
	n := srv.Requests()
	_, err = cache.LoadAction(&ActionRef{Org: "acme", Repo: "act", Ref: first}, srv.URL, "")
	require.NoError(t, err)
	assert.Equal(t, n, srv.Requests())
}

func TestLoadAction_TagResolvesToCommit(t *testing.T) {
	root := t.TempDir()
	repo := newTestRepo(t, root, "acme", "act")
	c1 := repo.commit("v1-release")
	repo.tag("v1")
	repo.commit("later")
	srv := gittest.Serve(t, root)
	cache, _ := newHTTPCache(t, Policy{})

	meta, err := cache.LoadAction(&ActionRef{Org: "acme", Repo: "act", Ref: "v1"}, srv.URL, "")
	require.NoError(t, err)
	assert.Equal(t, c1, meta.Commit, "annotated tag is peeled to its commit")
	assert.Equal(t, "v1-release", meta.Action.Name)
}

func TestLoadAction_RefreshesMovedRefAfterInterval(t *testing.T) {
	root := t.TempDir()
	repo := newTestRepo(t, root, "acme", "act")
	c1 := repo.commit("one")
	srv := gittest.Serve(t, root)
	cache, clk := newHTTPCache(t, Policy{RefreshAfter: time.Hour})
	ref := &ActionRef{Org: "acme", Repo: "act", Ref: "main"}

	m1, err := cache.LoadAction(ref, srv.URL, "")
	require.NoError(t, err)
	assert.Equal(t, c1, m1.Commit)

	c2 := repo.commit("two")
	clk.t = clk.t.Add(30 * time.Minute)
	m, err := cache.LoadAction(ref, srv.URL, "")
	require.NoError(t, err)
	assert.Equal(t, c1, m.Commit, "within the interval the clone is reused")

	clk.t = clk.t.Add(2 * time.Hour)
	m2, err := cache.LoadAction(ref, srv.URL, "")
	require.NoError(t, err)
	assert.Equal(t, c2, m2.Commit, "past the interval the ref is fetched again")
	assert.Equal(t, "two", m2.Action.Name)
	assert.NotEqual(t, m1.Dir, m2.Dir)
	actions := filepath.Join(cache.Dir(), "actions-repo-cache")
	assert.DirExists(t, filepath.Join(actions, m1.Dir), "the previous commit stays for jobs already resolved to it")

	c3 := repo.commit("three")
	clk.t = clk.t.Add(2 * time.Hour)
	m3, err := cache.LoadAction(ref, srv.URL, "")
	require.NoError(t, err)
	assert.Equal(t, c3, m3.Commit)
	assert.NoDirExists(t, filepath.Join(actions, m1.Dir), "two moves back is pruned")
	assert.DirExists(t, filepath.Join(actions, m2.Dir))
}

func TestLoadAction_RefreshFailureKeepsLastCommit(t *testing.T) {
	root := t.TempDir()
	repo := newTestRepo(t, root, "acme", "act")
	c1 := repo.commit("one")
	srv := gittest.Serve(t, root)
	cache, clk := newHTTPCache(t, Policy{})
	ref := &ActionRef{Org: "acme", Repo: "act", Ref: "main"}

	_, err := cache.LoadAction(ref, srv.URL, "")
	require.NoError(t, err)

	require.NoError(t, os.RemoveAll(repo.bare)) // upstream gone
	clk.t = clk.t.Add(48 * time.Hour)
	m, err := cache.LoadAction(ref, srv.URL, "")
	require.NoError(t, err)
	assert.Equal(t, c1, m.Commit)
}

func TestLoadAction_HostIsPartOfTheCacheKey(t *testing.T) {
	good, evil := t.TempDir(), t.TempDir()
	newTestRepo(t, good, "actions", "checkout").commit("good")
	newTestRepo(t, evil, "actions", "checkout").commit("evil")
	goodSrv, evilSrv := gittest.Serve(t, good), gittest.Serve(t, evil)
	cache, _ := newHTTPCache(t, Policy{})

	u, _ := url.Parse(evilSrv.URL)
	evilRef, err := ParseActionRef(evilSrv.URL + "/actions/checkout@main")
	require.NoError(t, err)
	require.Equal(t, u.Scheme+"://"+u.Host, evilRef.URL)
	me, err := cache.LoadAction(evilRef, goodSrv.URL, "")
	require.NoError(t, err)
	assert.Equal(t, "evil", me.Action.Name)

	mg, err := cache.LoadAction(&ActionRef{Org: "actions", Repo: "checkout", Ref: "main"}, goodSrv.URL, "")
	require.NoError(t, err)
	assert.Equal(t, "good", mg.Action.Name, "another host's clone must not stand in for the default host's")
	assert.NotEqual(t, me.Dir, mg.Dir)
}

func TestLoadAction_Policy(t *testing.T) {
	root := t.TempDir()
	repo := newTestRepo(t, root, "acme", "act")
	sha := repo.commit("one")
	srv := gittest.Serve(t, root)
	host := strings.TrimPrefix(srv.URL, "http://")

	tests := []struct {
		name    string
		policy  Policy
		ref     *ActionRef
		base    string
		wantErr string
	}{
		{"file scheme", Policy{}, &ActionRef{URL: "file://", Org: "acme", Repo: "act", Ref: "main"}, srv.URL, "only http and https"},
		{"local path", Policy{}, &ActionRef{Org: "acme", Repo: "act", Ref: "main"}, root, "only http and https"},
		{"ssh scheme", Policy{}, &ActionRef{URL: "ssh://" + host, Org: "acme", Repo: "act", Ref: "main"}, srv.URL, "only http and https"},
		{"credentials in URL", Policy{}, &ActionRef{URL: "http://u:p@" + host, Org: "acme", Repo: "act", Ref: "main"}, srv.URL, "no credentials"},
		{"host not allowed", Policy{AllowedHosts: []string{"github.com"}}, &ActionRef{Org: "acme", Repo: "act", Ref: "main"}, srv.URL, "not in runner.actions_allowed_hosts"},
		{"host allowed", Policy{AllowedHosts: []string{"github.com", host}}, &ActionRef{Org: "acme", Repo: "act", Ref: "main"}, srv.URL, ""},
		{"host allowed without port", Policy{AllowedHosts: []string{"127.0.0.1"}}, &ActionRef{Org: "acme", Repo: "act", Ref: "main"}, srv.URL, "not in runner.actions_allowed_hosts"},
		{"sha required, tag given", Policy{RequireSHA: true}, &ActionRef{Org: "acme", Repo: "act", Ref: "main"}, srv.URL, "full commit SHA"},
		{"sha required, short sha", Policy{RequireSHA: true}, &ActionRef{Org: "acme", Repo: "act", Ref: sha[:7]}, srv.URL, "full commit SHA"},
		{"sha required, sha given", Policy{RequireSHA: true}, &ActionRef{Org: "acme", Repo: "act", Ref: sha}, srv.URL, ""},
		{"refspec", Policy{}, &ActionRef{Org: "acme", Repo: "act", Ref: "main:refs/heads/x"}, srv.URL, "invalid action ref"},
		{"option", Policy{}, &ActionRef{Org: "acme", Repo: "act", Ref: "--upload-pack=touch"}, srv.URL, "invalid action ref"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache, _ := newHTTPCache(t, tt.policy)
			_, err := cache.LoadAction(tt.ref, tt.base, "")
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestLoadAction_TokenOnlyToForgeAndNeverShared(t *testing.T) {
	forgeRoot, otherRoot := t.TempDir(), t.TempDir()
	newTestRepo(t, forgeRoot, "chaos", "private").commit("private")
	newTestRepo(t, otherRoot, "acme", "public").commit("public")
	forge, other := gittest.Serve(t, forgeRoot), gittest.Serve(t, otherRoot)
	forgeHost := strings.TrimPrefix(forge.URL, "http://")
	cache, _ := newHTTPCache(t, Policy{TokenHosts: []string{forgeHost}})

	// Another host never sees the job's token.
	_, err := cache.LoadAction(&ActionRef{Org: "acme", Repo: "public", Ref: "main"}, other.URL, "job-token")
	require.NoError(t, err)
	for _, a := range other.Authorizations() {
		assert.Empty(t, a)
	}

	// The forge gets it, as basic auth, on every load: a cached clone of a
	// private action must not reach a job whose token can't read it.
	ref := &ActionRef{URL: forge.URL, Org: "chaos", Repo: "private", Ref: "main"}
	_, err = cache.LoadAction(ref, other.URL, "job-token")
	require.NoError(t, err)
	n := forge.Requests()
	require.NotZero(t, n)
	_, err = cache.LoadAction(ref, other.URL, "job-token")
	require.NoError(t, err)
	assert.Greater(t, forge.Requests(), n, "forge actions are fetched for every job")
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:job-token"))
	for _, a := range forge.Authorizations() {
		assert.Equal(t, want, a)
	}
}

func TestIsCommitSHA(t *testing.T) {
	assert.True(t, IsCommitSHA(strings.Repeat("a", 40)))
	assert.True(t, IsCommitSHA(strings.Repeat("F", 64)))
	assert.False(t, IsCommitSHA("v4"))
	assert.False(t, IsCommitSHA(strings.Repeat("a", 39)))
	assert.False(t, IsCommitSHA(strings.Repeat("g", 40)))
}
