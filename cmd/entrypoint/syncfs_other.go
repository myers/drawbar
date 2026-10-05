//go:build !linux

package main

// syncFilesystem is a no-op off Linux: job pods only run there.
func syncFilesystem(string) error { return nil }
