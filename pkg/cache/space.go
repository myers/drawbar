package cache

import (
	"errors"
	"io"
	"log/slog"
	"syscall"
)

// DefaultMinFreeBytes is the default free-space floor on the cache volume.
const DefaultMinFreeBytes int64 = 1 << 30

// spaceCheckEvery is how many uploaded bytes pass between free-space checks
// while an upload streams in. A var so tests can shrink it.
var spaceCheckEvery int64 = 16 << 20

var errNoSpace = errors.New("cache volume is below its free-space floor")

// SetMinFreeBytes sets the free space the cache keeps on its volume for the
// SQLite DB and the action clones that share it with the blobs. n < 0 means
// DefaultMinFreeBytes; 0 turns the floor off.
func (h *Handler) SetMinFreeBytes(n int64) {
	if n < 0 {
		n = DefaultMinFreeBytes
	}
	h.minFreeBytes.Store(n)
}

// statfsFree returns the bytes available to an unprivileged writer on the
// filesystem holding dir. On a ZFS dataset with a quota that is what is left
// of the quota.
func statfsFree(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil //nolint:unconvert // field types differ by OS
}

// makeRoom evicts least-recently-used complete entries, from any scope,
// until need more bytes fit on the volume above the floor. It returns
// errNoSpace when nothing is left to evict. Eviction only costs a cache
// miss; the free space it protects is what keeps every job's action fetch
// and the cache DB working.
func (h *Handler) makeRoom(need int64) error {
	floor := h.minFreeBytes.Load()
	if floor <= 0 {
		return nil
	}
	h.evictMu.Lock()
	defer h.evictMu.Unlock()

	free, err := h.freeSpace(h.dir)
	if err != nil {
		// Can't measure: don't turn a statfs hiccup into failed caching.
		slog.Warn("cache free-space check failed", "dir", h.dir, "error", err)
		return nil
	}
	for free-need < floor {
		c, err := OldestComplete(h.db)
		if err != nil {
			return err
		}
		if c == nil {
			return errNoSpace
		}
		h.storage.Remove(uint64(c.ID))
		if err := DeleteCache(h.db, c.ID); err != nil {
			return err
		}
		slog.Info("cache entry evicted for space", "id", c.ID, "repo", c.Repo, "size", c.Size)
		// Count the entry's size as freed rather than re-measuring: ZFS
		// frees asynchronously, so statfs lags behind the delete.
		if c.Size > 0 {
			free += c.Size
		}
	}
	return nil
}

// budgetReader charges every byte read against j.written and fails once the
// total passes max. Every spaceCheckEvery bytes it also makes sure the
// volume stays above the free-space floor.
type budgetReader struct {
	r          io.Reader
	j          *job
	max        int64
	h          *Handler
	sinceCheck int64
}

func (b *budgetReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if n > 0 {
		if b.j.written.Add(int64(n)) > b.max {
			return n, errOverBudget
		}
		b.sinceCheck += int64(n)
		if b.h != nil && b.sinceCheck >= spaceCheckEvery {
			b.sinceCheck = 0
			if err := b.h.makeRoom(0); err != nil {
				return n, err
			}
		}
	}
	return n, err
}
