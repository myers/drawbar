//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSyncFilesystem(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syncFilesystem(dir); err != nil {
		t.Fatalf("syncFilesystem(%s): %v", dir, err)
	}
}

func TestSyncFilesystemMissingRoot(t *testing.T) {
	if err := syncFilesystem(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("syncFilesystem of a missing root returned nil")
	}
}
