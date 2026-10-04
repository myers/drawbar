package actions

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/myers/drawbar/pkg/types"
	"github.com/nektos/act/pkg/model"
)

// ActionMeta contains the parsed action.yml plus resolved execution info.
type ActionMeta struct {
	Ref    *ActionRef
	Action *model.Action
	Dir    string // directory name in /actions volume
	Magic  bool   // drawbar-internal action handled at job-build time (e.g. drawbar/cache)
	// Source is the URL the action was fetched from, and Commit the commit
	// its files are from. Both are empty for magic actions.
	Source string
	Commit string
}

// DefaultRefreshAfter is how long a clone of a tag or branch is trusted
// before LoadAction asks the upstream again what the ref points at.
const DefaultRefreshAfter = time.Hour

// fetchTimeout bounds one git fetch of an action.
const fetchTimeout = 5 * time.Minute

// Policy is the operator's say over where actions come from (#9).
type Policy struct {
	// AllowedHosts, when non-empty, lists the only hosts ("github.com",
	// "gt.example.com:3000") actions may be fetched from, whether named in
	// `uses:` or implied by the default actions URL. Empty allows any
	// http(s) host.
	AllowedHosts []string
	// RequireSHA refuses any action not pinned to a full commit SHA.
	RequireSHA bool
	// RefreshAfter is how long a clone of a tag or branch is reused before
	// the ref is fetched again (0 = DefaultRefreshAfter). A commit SHA's
	// clone is reused forever: its contents can't change.
	RefreshAfter time.Duration
	// TokenHosts are the forge's own hosts. Only actions fetched from one
	// of them get the job's token (so private actions work), and those are
	// fetched afresh for every job, so a job never gets a private action
	// through a clone some other job's token made.
	TokenHosts []string
	// allowLocal lets tests fetch from a filesystem path.
	allowLocal bool
}

// ActionCache is a filesystem cache of fetched action repos, one directory
// per (source, commit): <key>-<commit[:12]>, where key comes from
// ActionRef.sourceKey. A directory is renamed into place complete and never
// changes afterwards, so a job always gets the commit it was resolved to.
// <key>.commit records the commit the ref resolved to last; its mtime is
// when.
type ActionCache struct {
	dir    string
	policy Policy
	locks  sync.Map // key -> *sync.Mutex: one fetch per source at a time
	now    func() time.Time
}

// NewActionCache creates an ActionCache rooted at dir.
// If dir is empty, os.TempDir() is used as a fallback.
func NewActionCache(dir string) *ActionCache {
	if dir == "" {
		dir = os.TempDir()
	}
	return &ActionCache{dir: dir, now: time.Now}
}

// SetPolicy sets the action source policy. Call it before the first
// LoadAction.
func (c *ActionCache) SetPolicy(p Policy) {
	if p.RefreshAfter <= 0 {
		p.RefreshAfter = DefaultRefreshAfter
	}
	c.policy = p
}

// Dir returns the cache root directory.
func (c *ActionCache) Dir() string {
	return c.dir
}

// magicActions are drawbar-internal action references that the controller
// handles at job-build time (e.g., reading with.key/path/restore-keys for the
// snapshot-cache machinery in cmd/controller/main.go:extractCacheInfo). They
// do not exist as cloneable repos; LoadAction returns a synthetic no-op meta
// so the workflow can proceed and the with: values flow through buildActionEnv
// into the step env, where extractCacheInfo can read them.
var magicActions = map[string]bool{
	"drawbar/cache": true,
}

// LoadAction resolves an action to a commit, fetching it unless the cache
// already holds that commit, and loads its metadata.
//
// A commit SHA is fetched once and reused forever. A tag or branch is
// reused for Policy.RefreshAfter, then fetched again, since upstream can
// move it; if that fetch fails, the last commit is used and a warning
// logged. An action from one of Policy.TokenHosts is fetched with token for
// every call. The source must pass the Policy first.
func (c *ActionCache) LoadAction(ref *ActionRef, defaultActionsURL, token string) (*ActionMeta, error) {
	if magicActions[ref.Org+"/"+ref.Repo] {
		return loadMagicAction(ref), nil
	}
	cloneURL := ref.CloneURL(defaultActionsURL)
	useToken, err := c.checkSource(ref, cloneURL)
	if err != nil {
		return nil, fmt.Errorf("action %s: %w", ref.String(), err)
	}
	if !useToken {
		token = ""
	}

	cacheDir := filepath.Join(c.dir, "actions-repo-cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating action cache dir: %w", err)
	}

	key := ref.sourceKey(cloneURL)
	commit, err := c.resolve(cacheDir, key, ref, cloneURL, token)
	if err != nil {
		return nil, err
	}
	dir := commitDir(key, commit)
	cachedPath := filepath.Join(cacheDir, dir)

	// Determine the action.yml path (may be in a subdirectory).
	actionDir := cachedPath
	if ref.Path != "" {
		actionDir = filepath.Join(cachedPath, ref.Path)
	}

	// Read action.yml or action.yaml.
	action, err := readActionYml(actionDir)
	if err != nil {
		return nil, fmt.Errorf("reading action.yml for %s: %w", ref.String(), err)
	}

	// Validate that action entry points don't escape the action directory.
	for name, value := range map[string]string{
		"runs.main":       action.Runs.Main,
		"runs.pre":        action.Runs.Pre,
		"runs.post":       action.Runs.Post,
		"runs.entrypoint": action.Runs.Entrypoint,
	} {
		if err := validatePath(name, value); err != nil {
			return nil, fmt.Errorf("action %s: %w", ref.String(), err)
		}
	}

	return &ActionMeta{
		Ref:    ref,
		Action: action,
		Dir:    dir,
		Source: cloneURL,
		Commit: commit,
	}, nil
}

// checkSource applies the policy to an action about to be fetched from
// cloneURL, and reports whether the job's token may be sent there.
func (c *ActionCache) checkSource(ref *ActionRef, cloneURL string) (bool, error) {
	if err := validateRef(ref.Ref); err != nil {
		return false, err
	}
	if c.policy.RequireSHA && !IsCommitSHA(ref.Ref) {
		return false, fmt.Errorf("this runner requires actions pinned to a full commit SHA, not %q", ref.Ref)
	}
	u, err := url.Parse(cloneURL)
	if err != nil {
		return false, fmt.Errorf("parsing action URL %q: %w", cloneURL, err)
	}
	if c.policy.allowLocal && u.Scheme == "" {
		return false, nil
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false, fmt.Errorf("action URL %q: only http and https are allowed", cloneURL)
	}
	if u.Host == "" || u.User != nil {
		return false, fmt.Errorf("action URL %q: want http(s)://host/org/repo, no credentials", cloneURL)
	}
	if len(c.policy.AllowedHosts) > 0 && !hostIn(u, c.policy.AllowedHosts) {
		return false, fmt.Errorf("action host %q is not in runner.actions_allowed_hosts", u.Host)
	}
	return hostIn(u, c.policy.TokenHosts), nil
}

// hostIn reports whether u's host, with or without its port, is in hosts.
func hostIn(u *url.URL, hosts []string) bool {
	for _, h := range hosts {
		if strings.EqualFold(h, u.Host) || strings.EqualFold(h, u.Hostname()) && u.Port() == "" {
			return true
		}
	}
	return false
}

// commitDir is the directory holding key's clone at commit.
func commitDir(key, commit string) string {
	return key + "-" + commit[:12]
}

func (c *ActionCache) lock(key string) func() {
	v, _ := c.locks.LoadOrStore(key, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// resolve returns the commit ref resolves to, making sure its clone is in
// cacheDir.
func (c *ActionCache) resolve(cacheDir, key string, ref *ActionRef, cloneURL, token string) (string, error) {
	defer c.lock(key)()

	pointer := filepath.Join(cacheDir, key+".commit")
	cached := ""
	var age time.Duration
	if b, err := os.ReadFile(pointer); err == nil {
		if id := strings.TrimSpace(string(b)); IsCommitSHA(id) {
			if info, err := os.Stat(filepath.Join(cacheDir, commitDir(key, id))); err == nil && info.IsDir() {
				cached = id
				if st, err := os.Stat(pointer); err == nil {
					age = c.now().Sub(st.ModTime())
				}
			}
		}
	}
	if cached != "" && token == "" && (IsCommitSHA(ref.Ref) || age < c.policy.refreshAfter()) {
		slog.Info("using cached action", "action", ref.String(), "source", cloneURL, "commit", cached)
		return cached, nil
	}

	slog.Info("fetching action", "action", ref.String(), "source", cloneURL, "authenticated", token != "")
	commit, err := c.fetch(cacheDir, key, cloneURL, ref.Ref, token)
	if err != nil {
		if cached != "" && token == "" {
			slog.Warn("refreshing action failed; using the last commit it resolved to",
				"action", ref.String(), "commit", cached, "age", age.Round(time.Second), "error", err)
			return cached, nil
		}
		return "", fmt.Errorf("fetching action %s: %w", ref.String(), err)
	}
	if IsCommitSHA(ref.Ref) && !strings.EqualFold(commit, ref.Ref) {
		return "", fmt.Errorf("fetching action %s: got commit %s", ref.String(), commit)
	}
	if err := writeFileAtomic(pointer, commit+"\n"); err != nil {
		return "", fmt.Errorf("recording action commit: %w", err)
	}
	if cached != "" && cached != commit {
		slog.Info("action ref moved upstream", "action", ref.String(), "from", cached, "to", commit)
		pruneClones(cacheDir, key, commit, cached)
	}
	slog.Info("action fetched", "action", ref.String(), "source", cloneURL, "commit", commit)
	return commit, nil
}

func (p Policy) refreshAfter() time.Duration {
	if p.RefreshAfter <= 0 {
		return DefaultRefreshAfter
	}
	return p.RefreshAfter
}

// fetch fetches ref from cloneURL into a fresh directory and renames it to
// its commit's directory, unless that already exists. It works for commit
// SHAs as well as tags and branches, which `git clone --branch` does not.
func (c *ActionCache) fetch(cacheDir, key, cloneURL, ref, token string) (string, error) {
	// Leftovers of a fetch that died; the key lock is held, so none is live.
	if stale, _ := filepath.Glob(filepath.Join(cacheDir, key+".tmp-*")); len(stale) > 0 {
		for _, d := range stale {
			os.RemoveAll(d)
		}
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	tmp := filepath.Join(cacheDir, key+".tmp-"+hex.EncodeToString(rnd[:]))
	defer os.RemoveAll(tmp)

	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if !c.policy.allowLocal {
		env = append(env, "GIT_ALLOW_PROTOCOL=http:https")
	}
	if token != "" {
		// Through the environment, not argv, so the token isn't in ps.
		// No redirects: the header would follow them to another host.
		basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		env = append(env,
			"GIT_CONFIG_COUNT=2",
			"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+basic,
			"GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false",
		)
	}
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s: %w\n%s", args[0], err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, err := git("init", "-q", tmp); err != nil {
		return "", err
	}
	if _, err := git("-C", tmp, "fetch", "-q", "--depth=1", "--no-tags", "--", cloneURL, ref); err != nil {
		return "", err
	}
	if _, err := git("-C", tmp, "checkout", "-q", "--detach", "FETCH_HEAD"); err != nil {
		return "", err
	}
	commit, err := git("-C", tmp, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if !IsCommitSHA(commit) {
		return "", fmt.Errorf("unexpected commit id %q", commit)
	}
	commit = strings.ToLower(commit)

	final := filepath.Join(cacheDir, commitDir(key, commit))
	if _, err := os.Stat(final); err == nil {
		return commit, nil // already have it; tmp is removed
	}
	if err := os.Rename(tmp, final); err != nil {
		return "", fmt.Errorf("moving fetched action into place: %w", err)
	}
	return commit, nil
}

// pruneClones removes key's clones other than keep, which include the
// current commit and the one it replaced: a job resolved just before the
// ref moved may not have fetched its copy yet.
func pruneClones(cacheDir, key string, keep ...string) {
	dirs, _ := filepath.Glob(filepath.Join(cacheDir, key+"-*"))
	for _, d := range dirs {
		suffix := strings.TrimPrefix(filepath.Base(d), key+"-")
		if len(suffix) != 12 {
			continue
		}
		kept := false
		for _, k := range keep {
			if strings.HasPrefix(k, suffix) {
				kept = true
			}
		}
		if !kept {
			os.RemoveAll(d)
		}
	}
}

func writeFileAtomic(path, content string) error {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// validatePath checks that a path doesn't escape its parent directory via traversal.
func validatePath(name, value string) error {
	if value == "" {
		return nil
	}
	for _, part := range strings.Split(filepath.ToSlash(value), "/") {
		if part == ".." {
			return fmt.Errorf("%s contains path traversal: %q", name, value)
		}
	}
	cleaned := filepath.Clean(value)
	if strings.HasPrefix(cleaned, "..") {
		return fmt.Errorf("%s escapes action directory: %q", name, value)
	}
	return nil
}

func readActionYml(dir string) (*model.Action, error) {
	for _, name := range []string{"action.yml", "action.yaml"} {
		action, err := tryReadActionFile(filepath.Join(dir, name))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		return action, nil
	}
	return nil, fmt.Errorf("no action.yml or action.yaml found in %s", dir)
}

func tryReadActionFile(path string) (*model.Action, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return model.ReadAction(f)
}

// ExpandCtx carries state through recursive composite action expansion.
type ExpandCtx struct {
	Cache      *ActionCache
	ActionsURL string
	Token      string
	visited    map[string]bool // cycle detection
	Nested     []*ActionMeta   // actions discovered during expansion (for cache PVC mounts)
}

// NewExpandCtx creates an expansion context for recursive action loading.
func NewExpandCtx(cache *ActionCache, actionsURL, token string) *ExpandCtx {
	return &ExpandCtx{
		Cache:      cache,
		ActionsURL: actionsURL,
		Token:      token,
		visited:    make(map[string]bool),
	}
}

// ToStepSpecs converts an action into one or more StepSpecs.
// If ectx is non-nil, nested uses: inside composite actions are recursively expanded.
func (m *ActionMeta) ToStepSpecs(stepWith map[string]string, stepEnv map[string]string, ectx *ExpandCtx) ([]types.StepSpec, error) {
	action := m.Action
	env := buildActionEnv(m, stepWith, stepEnv)

	if m.Magic {
		// Magic actions are no-ops at runtime. Emit a single shell step whose env
		// carries the INPUT_* values so the controller (extractCacheInfo etc.) can
		// read them when assembling the k8s job.
		return []types.StepSpec{{
			Name:   m.Ref.String(),
			Shell:  "sh",
			Script: ":",
			Env:    env,
		}}, nil
	}

	switch action.Runs.Using {
	case model.ActionRunsUsingNode12, model.ActionRunsUsingNode16,
		model.ActionRunsUsingNode20, model.ActionRunsUsingNode24:
		return m.nodeStepSpecs(env)

	case model.ActionRunsUsingDocker:
		return m.dockerStepSpecs()

	case model.ActionRunsUsingComposite:
		return m.compositeStepSpecs(stepWith, stepEnv, ectx)

	case model.ActionRunsUsingGo:
		return []types.StepSpec{{
			Name:   m.Ref.String(),
			Script: fmt.Sprintf("cd /actions/%s && go run .", m.Dir),
			Env:    env,
		}}, nil

	default:
		return nil, fmt.Errorf("unsupported action type: %s", action.Runs.Using)
	}
}

func (m *ActionMeta) nodeStepSpecs(env map[string]string) ([]types.StepSpec, error) {
	var specs []types.StepSpec
	action := m.Action
	actionPath := m.actionPath()

	// Node actions use direct exec (Args) instead of shell mode (Script)
	// because POSIX shells strip env vars with hyphens in their names
	// (e.g., INPUT_INCLUDE-HIDDEN-FILES), which breaks @actions/core getInput.
	if action.Runs.Pre != "" {
		specs = append(specs, types.StepSpec{
			Name:  fmt.Sprintf("Pre %s", m.Ref.String()),
			Stage: types.StagePre,
			If:    action.Runs.PreIf,
			Args:  []string{"node", fmt.Sprintf("/actions/%s/%s", actionPath, action.Runs.Pre)},
			Env:   env,
		})
	}

	if action.Runs.Main == "" {
		return nil, fmt.Errorf("action %s has no main entry point", m.Ref.String())
	}
	specs = append(specs, types.StepSpec{
		Name: m.Ref.String(),
		Args: []string{"node", fmt.Sprintf("/actions/%s/%s", actionPath, action.Runs.Main)},
		Env:  env,
	})

	if action.Runs.Post != "" {
		postIf := action.Runs.PostIf
		if postIf == "" {
			postIf = "always()"
		}
		specs = append(specs, types.StepSpec{
			Name:  fmt.Sprintf("Post %s", m.Ref.String()),
			Stage: types.StagePost,
			If:    postIf,
			Args:  []string{"node", fmt.Sprintf("/actions/%s/%s", actionPath, action.Runs.Post)},
			Env:   env,
		})
	}

	return specs, nil
}

// RefuseContainerStep returns an error for a `uses: docker://image` step,
// which drawbar cannot run for the same reason as dockerStepSpecs.
func RefuseContainerStep(uses string) error {
	if strings.HasPrefix(strings.TrimSpace(uses), "docker://") {
		return fmt.Errorf("step uses %s: drawbar does not support Docker container actions", uses)
	}
	return nil
}

// LocalActionPath reports whether uses names a local action (`./path`),
// and returns its directory relative to the workspace ("." for the root).
// A path that leaves the workspace is an error.
func LocalActionPath(uses string) (string, bool, error) {
	uses = strings.TrimSpace(uses)
	if !strings.HasPrefix(uses, "./") {
		return "", false, nil
	}
	dir := path.Clean(uses)
	if dir == ".." || strings.HasPrefix(dir, "../") {
		return "", true, fmt.Errorf("local action %s is outside the workspace", uses)
	}
	return dir, true, nil
}

// dockerStepSpecs refuses a container action. drawbar runs every step in
// the job's one runner container, so it cannot run an action's own image;
// the job fails here rather than passing a step that never ran (#16).
func (m *ActionMeta) dockerStepSpecs() ([]types.StepSpec, error) {
	return nil, fmt.Errorf("action %s runs in a container (runs.using: docker, image %q); drawbar does not support Docker container actions", m.Ref.String(), m.Action.Runs.Image)
}

// compositeStepSpecs expands a composite action into one spec per part (and
// per stage of a nested node action). Every spec carries the composite's
// frame: its inputs, the using step's env:, and its outputs:, which the
// entrypoint evaluates in the composite's own scope, as are the parts' ids
// and if:s (#21). A nested composite's frame gets this one as its parent.
func (m *ActionMeta) compositeStepSpecs(stepWith map[string]string, stepEnv map[string]string, ectx *ExpandCtx) ([]types.StepSpec, error) {
	frame := &types.CompositeFrame{
		Inputs: compositeInputs(m.Action, stepWith),
		Env:    stepEnv,
	}
	if len(m.Action.Outputs) > 0 {
		frame.Outputs = make(map[string]string, len(m.Action.Outputs))
		for name, out := range m.Action.Outputs {
			frame.Outputs[name] = out.Value
		}
	}

	var specs []types.StepSpec
	for i, step := range m.Action.Runs.Steps {
		partID := step.ID
		if partID == "" {
			partID = fmt.Sprintf("__%d", i)
		}
		// Named from the raw template (#25); a name: with expressions is
		// evaluated in the pod, in this composite's scope (#35).
		name := types.StepDisplayName(step.Name, step.Uses, step.Run, step.ID, i+1)
		nameExpr := types.NameHasExpr(step.Name)
		var part []types.StepSpec
		if step.Run != "" {
			part = []types.StepSpec{{
				Name:  name,
				Shell: step.Shell,
				// Relative to the workspace, raw: the entrypoint evaluates
				// it in the composite's scope (#23).
				WorkingDirectory: step.WorkingDirectory,
				Script:           step.Run,
				Env:              copyEnv(step.GetEnv()),
			}}
		} else if step.Uses != "" {
			if err := RefuseContainerStep(step.Uses); err != nil {
				return nil, fmt.Errorf("in %s: %w", m.Ref.String(), err)
			}
			// A local action inside a composite is relative to the job's
			// workspace, as at the top level (#20).
			if dir, ok, err := LocalActionPath(step.Uses); ok || err != nil {
				if err != nil {
					return nil, fmt.Errorf("in %s: %w", m.Ref.String(), err)
				}
				part = []types.StepSpec{{
					Name:        name,
					LocalAction: dir,
					With:        step.With,
					Env:         copyEnv(step.GetEnv()),
				}}
			} else {
				if ectx == nil || ectx.Cache == nil {
					slog.Warn("nested action in composite skipped (no expansion context)",
						"parent", m.Ref.String(), "nested", step.Uses)
					continue
				}

				ref, err := ParseActionRef(step.Uses)
				if err != nil {
					return nil, fmt.Errorf("in %s: %w", m.Ref.String(), err)
				}

				refKey := ref.String()
				if ectx.visited[refKey] {
					return nil, fmt.Errorf("circular composite action: %s → %s", m.Ref.String(), refKey)
				}
				ectx.visited[refKey] = true

				nested, err := ectx.Cache.LoadAction(ref, ectx.ActionsURL, ectx.Token)
				if err != nil {
					return nil, fmt.Errorf("loading nested action %s in %s: %w", refKey, m.Ref.String(), err)
				}

				part, err = nested.ToStepSpecs(step.With, step.GetEnv(), ectx)
				delete(ectx.visited, refKey)
				if err != nil {
					return nil, fmt.Errorf("expanding nested action %s: %w", refKey, err)
				}
				ectx.Nested = append(ectx.Nested, nested)
			}
		}
		for j := range part {
			sp := &part[j]
			if sp.Frame == nil {
				// A part of this composite (or a stage of a nested node
				// action): evaluated in this composite's scope, and shown
				// under the part's name.
				sp.Name = types.StageDisplayName(sp.Stage, name)
				sp.NameExpr = nameExpr
				sp.Frame = frame
				sp.FrameStepID = partID
				if sp.Stage == types.StageMain {
					sp.PartIf = step.If.Value
				}
				continue
			}
			// A part of a nested composite: hang its outermost frame
			// under this one, as this composite's step partID.
			root := sp.Frame
			for root.Parent != nil && root.Parent != frame {
				root = root.Parent
			}
			if root.Parent == nil {
				root.Parent = frame
				root.StepID = partID
				root.If = step.If.Value
			}
		}
		specs = append(specs, part...)
	}
	return specs, nil
}

// compositeInputs merges a composite's input defaults with the using step's
// with:, keyed lower case as input names are case-insensitive.
func compositeInputs(action *model.Action, with map[string]string) map[string]string {
	inputs := make(map[string]string)
	for name, in := range action.Inputs {
		if in.Default != "" {
			inputs[strings.ToLower(name)] = in.Default
		}
	}
	for k, v := range with {
		inputs[strings.ToLower(k)] = v
	}
	return inputs
}

func copyEnv(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (m *ActionMeta) actionPath() string {
	if m.Ref.Path != "" {
		return m.Dir + "/" + m.Ref.Path
	}
	return m.Dir
}

func buildActionEnv(meta *ActionMeta, stepWith map[string]string, stepEnv map[string]string) map[string]string {
	env := make(map[string]string)

	for k, v := range stepEnv {
		env[k] = v
	}
	for k, v := range meta.Action.Runs.Env {
		env[k] = v
	}
	for name, input := range meta.Action.Inputs {
		if input.Default != "" {
			envKey := "INPUT_" + strings.ToUpper(name)
			env[envKey] = input.Default
		}
	}
	for k, v := range stepWith {
		envKey := "INPUT_" + strings.ToUpper(k)
		env[envKey] = v
	}
	env["GITHUB_ACTION_PATH"] = "/actions/" + meta.actionPath()

	return env
}

// loadMagicAction returns an ActionMeta for a drawbar magic action.
// ToStepSpecs short-circuits on Magic=true and emits a no-op step whose env
// carries the workflow's with: values for the controller to read.
func loadMagicAction(ref *ActionRef) *ActionMeta {
	return &ActionMeta{
		Ref:    ref,
		Dir:    ref.ActionDir(),
		Action: &model.Action{Name: ref.String()},
		Magic:  true,
	}
}

// ReadAction is exported for testing.
func ReadAction(r io.Reader) (*model.Action, error) {
	return model.ReadAction(r)
}
