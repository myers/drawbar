package config

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobSecretAllows(t *testing.T) {
	push := JobScope{Repo: "org/app", Ref: "refs/heads/main", Event: "push"}
	cases := []struct {
		name   string
		secret JobSecret
		scope  JobScope
		want   bool
		why    string
	}{
		{"repo listed", JobSecret{Repos: []string{"org/app"}}, push, true, ""},
		{"repo not listed", JobSecret{Repos: []string{"org/lib"}}, push, false, "repository not in repos"},
		{"owner glob", JobSecret{Repos: []string{"org/*"}}, push, true, ""},
		{"owner glob other owner", JobSecret{Repos: []string{"org/*"}}, JobScope{Repo: "mallory/app", Ref: "refs/heads/main", Event: "push"}, false, "repository not in repos"},
		{"repo case-insensitive", JobSecret{Repos: []string{"Org/App"}}, push, true, ""},
		{"no repo in task", JobSecret{Repos: []string{"*/*"}}, JobScope{Event: "push"}, false, "repository not in repos"},
		{"ref listed", JobSecret{Repos: []string{"org/app"}, Refs: []string{"refs/heads/main"}}, push, true, ""},
		{"ref glob", JobSecret{Repos: []string{"org/app"}, Refs: []string{"refs/tags/v*"}}, JobScope{Repo: "org/app", Ref: "refs/tags/v1.2", Event: "push"}, true, ""},
		{"ref not listed", JobSecret{Repos: []string{"org/app"}, Refs: []string{"refs/heads/main"}}, JobScope{Repo: "org/app", Ref: "refs/heads/dev", Event: "push"}, false, "ref not in refs"},
		{"pull request denied by default", JobSecret{Repos: []string{"org/app"}}, JobScope{Repo: "org/app", Event: "pull_request"}, false, "pull request event not in events"},
		{"pull_request_target denied by default", JobSecret{Repos: []string{"org/app"}}, JobScope{Repo: "org/app", Event: "pull_request_target"}, false, "pull request event not in events"},
		{"no event denied by default", JobSecret{Repos: []string{"org/app"}}, JobScope{Repo: "org/app"}, false, "no event name in the task"},
		{"event listed", JobSecret{Repos: []string{"org/app"}, Events: []string{"workflow_dispatch"}}, JobScope{Repo: "org/app", Event: "workflow_dispatch"}, true, ""},
		{"event not listed", JobSecret{Repos: []string{"org/app"}, Events: []string{"workflow_dispatch"}}, push, false, "event not in events"},
		{"pull request opted in", JobSecret{Repos: []string{"org/app"}, Events: []string{"pull_request"}}, JobScope{Repo: "org/app", Event: "pull_request"}, true, ""},
		{"fork refused", JobSecret{Repos: []string{"org/app"}, Events: []string{"pull_request"}}, JobScope{Repo: "org/app", Event: "pull_request", Fork: true}, false, "pull request from a fork"},
		{"fork opted in", JobSecret{Repos: []string{"org/app"}, Events: []string{"pull_request"}, AllowForks: true}, JobScope{Repo: "org/app", Event: "pull_request", Fork: true}, true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, why := c.secret.Allows(c.scope)
			assert.Equal(t, c.want, got)
			assert.Equal(t, c.why, why)
		})
	}
}

func TestValidateJobSecrets(t *testing.T) {
	ok := JobSecret{Name: "registry-creds", MountPath: "/run/secrets/registry", Repos: []string{"org/app"}}
	require.NoError(t, validateJobSecrets(nil))
	require.NoError(t, validateJobSecrets([]JobSecret{ok}))
	require.NoError(t, validateJobSecrets([]JobSecret{{Name: "env-style", Repos: []string{"org/*"},
		Refs: []string{"refs/heads/main"}, Events: []string{"push", "pull_request"}, AllowForks: true}}))

	bad := map[string]JobSecret{
		"repos is required":           {Name: "registry-creds"},
		"name":                        {Name: "Bad_Name", Repos: []string{"org/app"}},
		"mount_path must be absolute": {Name: "x", MountPath: "certs", Repos: []string{"org/app"}},
		"want owner/name":             {Name: "x", Repos: []string{"app"}},
		"bad pattern":                 {Name: "x", Repos: []string{"org/[app"}},
		"want a full ref":             {Name: "x", Repos: []string{"org/app"}, Refs: []string{"main"}},
		"want an event name":          {Name: "x", Repos: []string{"org/app"}, Events: []string{"pull_*"}},
		"allow_forks needs":           {Name: "x", Repos: []string{"org/app"}, AllowForks: true},
	}
	for want, s := range bad {
		err := validateJobSecrets([]JobSecret{s})
		require.Error(t, err, want)
		assert.Contains(t, err.Error(), want)
	}
	err := validateJobSecrets([]JobSecret{ok, ok})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listed twice")
}

// A config written before #11, with an unscoped job secret, must stop the
// controller with an error naming the fix, not load org-wide.
func TestLoad_UnscopedJobSecretRejected(t *testing.T) {
	tmp, err := os.CreateTemp(t.TempDir(), "cfg-*.yaml")
	require.NoError(t, err)
	_, err = tmp.WriteString("server:\n  url: https://example\nrunner:\n  labels: [\"x:docker://alpine\"]\n" +
		"  job_secrets:\n    - name: registry-creds\n")
	require.NoError(t, err)
	tmp.Close()
	cfg, err := Load(tmp.Name())
	require.NoError(t, err)
	err = cfg.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "runner.job_secrets[0] (registry-creds): repos is required")
}

func TestLoad_ScopedJobSecret(t *testing.T) {
	tmp, err := os.CreateTemp(t.TempDir(), "cfg-*.yaml")
	require.NoError(t, err)
	_, err = tmp.WriteString("server:\n  url: https://example\nrunner:\n  labels: [\"x:docker://alpine\"]\n" +
		"  job_secrets:\n    - name: registry-creds\n      mount_path: /run/secrets/registry\n" +
		"      repos: [org/app]\n      refs: [refs/heads/main]\n      events: [push]\n")
	require.NoError(t, err)
	tmp.Close()
	cfg, err := Load(tmp.Name())
	require.NoError(t, err)
	require.NoError(t, cfg.Validate())
	assert.Equal(t, []JobSecret{{Name: "registry-creds", MountPath: "/run/secrets/registry",
		Repos: []string{"org/app"}, Refs: []string{"refs/heads/main"}, Events: []string{"push"}}}, cfg.Runner.JobSecrets)
}
