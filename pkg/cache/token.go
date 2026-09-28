package cache

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Job tokens are stateless: the controller signs a job's cache scope with a
// key it shares only with the cache server, and the cache server verifies
// the signature instead of looking the token up. That lets the cache server
// run in its own container, apart from the runner credentials and the
// controller's Kubernetes token (#17), and keep admitting running jobs
// across a restart of either container.
//
// A token is <payload>.<mac>, both base64url without padding, where payload
// is the JSON claims below and mac is HMAC-SHA256(key, payload). The
// alphabet is URL-path safe, so the token sits in ACTIONS_CACHE_URL as the
// in-process token did.
//
// A token dies when its job ends: the controller revokes it (see Issuer),
// and it expires on its own at the job's deadline in case the revocation
// is lost.

// KeySize is the size in bytes of the key job tokens are signed with.
const KeySize = 32

// claims is what a job token grants.
type claims struct {
	ID       string   `json:"id"`  // random, unique per job: revocation and budget key
	Exp      int64    `json:"exp"` // unix seconds
	Repo     string   `json:"repo,omitempty"`
	Ref      string   `json:"ref,omitempty"`
	ReadRefs []string `json:"read,omitempty"`
	Actions  []string `json:"act,omitempty"` // action source dirs the job may download
}

var b64 = base64.RawURLEncoding

func sign(key []byte, c claims) (string, error) {
	payload, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encoding cache token: %w", err)
	}
	p := b64.EncodeToString(payload)
	return p + "." + b64.EncodeToString(mac(key, p)), nil
}

func mac(key []byte, payload string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(payload))
	return m.Sum(nil)
}

var errBadToken = errors.New("unknown or expired cache token")

// verify checks token's signature and expiry and returns its claims.
func verify(key []byte, token string, now time.Time) (claims, error) {
	p, sig, ok := strings.Cut(token, ".")
	if !ok {
		return claims{}, errBadToken
	}
	got, err := b64.DecodeString(sig)
	if err != nil || !hmac.Equal(got, mac(key, p)) {
		return claims{}, errBadToken
	}
	payload, err := b64.DecodeString(p)
	if err != nil {
		return claims{}, errBadToken
	}
	var c claims
	if err := json.Unmarshal(payload, &c); err != nil || c.ID == "" {
		return claims{}, errBadToken
	}
	if now.Unix() >= c.Exp {
		return claims{}, errBadToken
	}
	return c, nil
}

// isSafeTokenID reports whether id can name a revocation file.
func isSafeTokenID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func randomID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("crypto/rand: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// Auth is what the cache server checks job tokens against: the signing key,
// and the directory the issuer marks revoked token IDs in (one empty file
// per ID). An empty RevokeDir keeps revocations in memory, for a server
// whose tokens are issued in-process.
type Auth struct {
	Key       []byte
	RevokeDir string
}

// Issuer mints job tokens for a cache server that runs elsewhere — in
// drawbar's chart, the cache container next to the controller. It shares
// only the key and the revocation directory with that server.
type Issuer struct {
	key     []byte
	baseURL string
	ttl     time.Duration
	revoke  func(id string)
	now     func() time.Time
}

// NewIssuer returns an Issuer whose tokens reach the cache server at
// baseURL (e.g. http://drawbar-cache.gitea.svc:9300), live at most ttl, and
// are revoked by creating a file named after them in revokeDir.
func NewIssuer(key []byte, baseURL string, ttl time.Duration, revokeDir string) *Issuer {
	i := &Issuer{key: key, baseURL: strings.TrimRight(baseURL, "/"), ttl: ttl, now: time.Now}
	i.revoke = func(id string) {
		if err := revokeFile(revokeDir, id, i.now(), ttl); err != nil {
			// The token still expires at the job's deadline.
			slog.Warn("cache token not revoked; it expires at the job's deadline", "error", err)
		}
	}
	return i
}

// RegisterJob admits a job to the cache under scope, and lets it download
// the action sources in actionDirs (see ActionURL). It returns the job's
// ACTIONS_CACHE_URL — a base URL carrying a signed token, ending in "/" as
// @actions/cache expects — and a release func to call when the job ends,
// after which the token is refused. A scope without a repository or ref
// gets no artifact cache, only its actions.
func (i *Issuer) RegisterJob(scope Scope, actionDirs ...string) (string, func()) {
	c := claims{
		ID:       randomID(),
		Exp:      i.now().Add(i.ttl).Unix(),
		Repo:     scope.Repo,
		Ref:      scope.Ref,
		ReadRefs: scope.ReadRefs,
		Actions:  actionDirs,
	}
	token, err := sign(i.key, c)
	if err != nil {
		// json.Marshal of strings cannot fail.
		panic(err)
	}
	return i.baseURL + "/cache/" + token + "/", func() { i.revoke(c.ID) }
}

// revokeFile marks id revoked in dir, and sweeps marks older than ttl:
// their tokens have expired anyway.
func revokeFile(dir, id string, now time.Time, ttl time.Duration) error {
	if err := os.WriteFile(filepath.Join(dir, id), nil, 0o644); err != nil {
		return fmt.Errorf("revoking cache token: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > ttl+time.Hour {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return nil
}

// LoadOrCreateKey returns the key in path, creating it (mode 0600) with a
// fresh random key if there is none. Creation is atomic, so two processes
// racing on an empty path end up with the same key.
func LoadOrCreateKey(path string) ([]byte, error) {
	if key, err := readKey(path); err == nil {
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	key := make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generating cache token key: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".key-*")
	if err != nil {
		return nil, fmt.Errorf("creating cache token key: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(key); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("writing cache token key: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("writing cache token key: %w", err)
	}
	// Link, not rename: it fails if another process got there first, and
	// then its key is the one to use.
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("installing cache token key: %w", err)
	}
	return readKey(path)
}

// WaitForKey waits for the key in path to appear (the controller creates
// it) and returns it.
func WaitForKey(ctx context.Context, path string) ([]byte, error) {
	for {
		key, err := readKey(path)
		if err == nil {
			return key, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for cache token key %s: %w", path, ctx.Err())
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func readKey(path string) ([]byte, error) {
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(key) != KeySize {
		return nil, fmt.Errorf("cache token key %s: want %d bytes, got %d", path, KeySize, len(key))
	}
	return key, nil
}
