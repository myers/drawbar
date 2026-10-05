//go:build linux

package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// syncFilesystem flushes everything written to the filesystem holding root,
// including pages dirtied through mmap.
//
// The controller snapshots the cache volume once the job pod ends. A
// snapshot captures only what ZFS has written back, and a file a linker wrote
// through mmap (lld, which rustc uses by default) is not written back until
// something syncs it: the snapshot then holds the file at full size with
// all-zero contents, and a warm job restoring it fails (zarn's proc-macro
// .so files, rustc E0463).
func syncFilesystem(root string) error {
	f, err := os.Open(root)
	if err != nil {
		return fmt.Errorf("opening %s: %w", root, err)
	}
	defer f.Close()
	if err := unix.Syncfs(int(f.Fd())); err != nil {
		return fmt.Errorf("syncing %s: %w", root, err)
	}
	return nil
}
