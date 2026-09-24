package cache

import (
	"bytes"
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDisk stands in for statfs on the cache volume: a volume of the given
// size holding the cache's blobs. Store a new size to shrink or grow it.
func fakeDisk(h *Handler, size int64) *atomic.Int64 {
	var f atomic.Int64
	f.Store(size)
	h.freeSpace = func(string) (int64, error) {
		var used int64
		err := filepath.WalkDir(h.storage.rootDir, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			info, err := d.Info()
			if err == nil {
				used += info.Size()
			}
			return err
		})
		return f.Load() - used, err
	}
	return &f
}

func TestCacheSpace_EvictsLeastRecentlyUsedToKeepFloor(t *testing.T) {
	h, _ := setupTestHandler(t)
	h.SetMinFreeBytes(100)
	fakeDisk(h, 150)
	a, relA := newJob(t, h, mainA)
	defer relA()

	old := a.save("old", bytes.Repeat([]byte("o"), 40))

	// 40 more bytes would leave 70 free, under the floor: "old" goes.
	a.save("new", bytes.Repeat([]byte("n"), 40))
	code, _ := a.get(old)
	assert.Equal(t, 404, code, "least recently used entry evicted")
	code, _ = a.find("new")
	assert.Equal(t, 200, code)
}

func TestCacheSpace_RefusesWhenNothingLeftToEvict(t *testing.T) {
	h, _ := setupTestHandler(t)
	h.SetMinFreeBytes(100)
	fakeDisk(h, 105)
	a, relA := newJob(t, h, mainA)
	defer relA()

	code, _ := a.reserve("big", 10)
	assert.Equal(t, 507, code)
}

func TestCacheSpace_UploadStopsBelowFloor(t *testing.T) {
	h, _ := setupTestHandler(t)
	h.SetMinFreeBytes(100)
	disk := fakeDisk(h, 1000)
	a, relA := newJob(t, h, mainA)
	defer relA()

	// Unknown size (old actions/cache) passes reserve; the volume then fills
	// from elsewhere before the upload.
	code, id := a.reserve("unsized", 0)
	require.Equal(t, 200, code)
	disk.Store(50)
	assert.Equal(t, 507, a.upload(id, []byte("data")))
	ok, err := h.storage.Exist(uint64(id))
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestCacheSpace_CheckedWhileStreaming(t *testing.T) {
	old := spaceCheckEvery
	spaceCheckEvery = 8
	defer func() { spaceCheckEvery = old }()

	h, _ := setupTestHandler(t)
	h.SetMinFreeBytes(100)
	var calls atomic.Int64
	// Plenty of room for the first checks, then the disk is full.
	h.freeSpace = func(string) (int64, error) {
		if calls.Add(1) > 2 {
			return 0, nil
		}
		return 1000, nil
	}
	a, relA := newJob(t, h, mainA)
	defer relA()

	code, id := a.reserve("stream", 64)
	require.Equal(t, 200, code)
	assert.Equal(t, 507, a.upload(id, bytes.Repeat([]byte("x"), 64)))
}

func TestCacheSpace_NoFloorWhenZero(t *testing.T) {
	h, _ := setupTestHandler(t)
	h.SetMinFreeBytes(0)
	fakeDisk(h, 0)
	a, relA := newJob(t, h, mainA)
	defer relA()
	a.save("k", []byte("fine"))
}

func TestReserve_BodyCapped(t *testing.T) {
	h, _ := setupTestHandler(t)
	a, relA := newJob(t, h, mainA)
	defer relA()

	code, _ := a.reserve(strings.Repeat("k", 1<<20), 1)
	assert.Equal(t, 400, code)
}
