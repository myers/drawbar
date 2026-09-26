package config

import (
	"fmt"
	"path"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// JobSecret is a k8s Secret the controller hands to the jobs its scope
// allows, and to no other job (#11). Every job pod runs whatever code its
// commit contains, so a secret given to a job is a secret given to whoever
// can push that commit or open that pull request.
//
// A job receives the secret only when all of these hold:
//   - its repository matches one of Repos;
//   - Refs is empty, or its ref (github.ref) matches one of them;
//   - its event (github.event_name) is in Events, or, with Events empty, is
//     not a pull request event (any event named pull_request*);
//   - it is not a pull request from a fork, unless AllowForks is set.
type JobSecret struct {
	Name string `yaml:"name"` // k8s Secret name, in the job namespace
	// MountPath mounts the Secret's keys as read-only files under this
	// absolute path. Empty injects them as environment variables (envFrom)
	// instead, which every child process inherits and dumps of the
	// environment show: prefer a mount.
	MountPath string `yaml:"mount_path"`
	// Repos lists the repositories ("owner/name") whose jobs may receive the
	// secret. Required. Patterns use path.Match syntax, so "owner/*" is the
	// whole of one owner's repositories; there is no default of every repo.
	Repos []string `yaml:"repos"`
	// Refs, when set, limits the secret to jobs on these full refs
	// ("refs/heads/main", "refs/tags/v*"). path.Match syntax: "*" does not
	// cross "/", so "refs/heads/*" misses "refs/heads/feature/x".
	Refs []string `yaml:"refs"`
	// Events, when set, lists the only events (github.event_name: push,
	// workflow_dispatch, schedule, pull_request...) whose jobs receive the
	// secret. Empty means every event except pull requests.
	Events []string `yaml:"events"`
	// AllowForks gives the secret to pull requests whose head is in another
	// repository. Only meaningful with a pull request event in Events.
	AllowForks bool `yaml:"allow_forks"`
}

// JobScope is what a JobSecret is matched against: one job's repository
// ("owner/name"), full ref, event name, and whether it is a pull request
// from a fork.
type JobScope struct {
	Repo  string
	Ref   string
	Event string
	Fork  bool
}

// IsPullRequestEvent reports whether event is one of the pull request
// family (pull_request, pull_request_target, pull_request_review, ...),
// whose jobs run code from the pull request's author.
func IsPullRequestEvent(event string) bool {
	return strings.HasPrefix(event, "pull_request")
}

// Allows reports whether a job in scope j may receive the secret, and when
// it may not, why.
func (s JobSecret) Allows(j JobScope) (bool, string) {
	if j.Repo == "" || !matchAny(s.Repos, strings.ToLower(j.Repo), true) {
		return false, "repository not in repos"
	}
	if len(s.Refs) > 0 && (j.Ref == "" || !matchAny(s.Refs, j.Ref, false)) {
		return false, "ref not in refs"
	}
	if len(s.Events) > 0 {
		if !contains(s.Events, j.Event) {
			return false, "event not in events"
		}
	} else if j.Event == "" {
		return false, "no event name in the task"
	} else if IsPullRequestEvent(j.Event) {
		return false, "pull request event not in events"
	}
	if j.Fork && !s.AllowForks {
		return false, "pull request from a fork"
	}
	return true, ""
}

func matchAny(patterns []string, s string, fold bool) bool {
	for _, p := range patterns {
		if fold {
			p = strings.ToLower(p)
		}
		if ok, _ := path.Match(p, s); ok {
			return true
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// validateJobSecrets rejects any job secret without a scope. Before #11 a
// job secret went to every job of every repository; such an entry now
// stops the controller at startup rather than being silently narrowed or
// silently kept org-wide.
func validateJobSecrets(secrets []JobSecret) error {
	seen := map[string]bool{}
	for i, s := range secrets {
		where := fmt.Sprintf("runner.job_secrets[%d] (%s)", i, s.Name)
		if errs := validation.IsDNS1123Subdomain(s.Name); len(errs) > 0 {
			return fmt.Errorf("%s: name: %s", where, strings.Join(errs, "; "))
		}
		if seen[s.Name] {
			return fmt.Errorf("%s: listed twice", where)
		}
		seen[s.Name] = true
		if s.MountPath != "" && !path.IsAbs(s.MountPath) {
			return fmt.Errorf("%s: mount_path must be absolute, got %q", where, s.MountPath)
		}
		if len(s.Repos) == 0 {
			return fmt.Errorf("%s: repos is required: job secrets are no longer given to every repository (drawbar#11); "+
				"list the repositories that may receive it (owner/name, or owner/* for all of an owner's)", where)
		}
		for _, r := range s.Repos {
			if strings.Count(r, "/") != 1 || strings.HasPrefix(r, "/") || strings.HasSuffix(r, "/") {
				return fmt.Errorf("%s: repos: want owner/name, got %q", where, r)
			}
			if _, err := path.Match(r, ""); err != nil {
				return fmt.Errorf("%s: repos: bad pattern %q: %w", where, r, err)
			}
		}
		for _, r := range s.Refs {
			if !strings.HasPrefix(r, "refs/") {
				return fmt.Errorf("%s: refs: want a full ref like refs/heads/main, got %q", where, r)
			}
			if _, err := path.Match(r, ""); err != nil {
				return fmt.Errorf("%s: refs: bad pattern %q: %w", where, r, err)
			}
		}
		hasPR := false
		for _, e := range s.Events {
			if e == "" || strings.ContainsAny(e, " */") {
				return fmt.Errorf("%s: events: want an event name like push, got %q", where, e)
			}
			hasPR = hasPR || IsPullRequestEvent(e)
		}
		if s.AllowForks && !hasPR {
			return fmt.Errorf("%s: allow_forks needs a pull request event in events", where)
		}
	}
	return nil
}
