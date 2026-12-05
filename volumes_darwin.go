package main

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func volumePaths() []string {
	paths := []string{"/"}
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil || n <= 0 {
		return paths
	}
	mounts := make([]unix.Statfs_t, n)
	n, err = unix.Getfsstat(mounts, unix.MNT_NOWAIT)
	if err != nil {
		return paths
	}
	for _, mount := range mounts[:min(n, len(mounts))] {
		if mount.Flags&unix.MNT_LOCAL != 0 {
			paths = append(paths, unix.ByteSliceToString(mount.Mntonname[:]))
		}
	}
	return paths
}

// Finder paths can use system aliases and APFS firmlinks. Map those to the
// actual volume before the same no-follow traversal used for remote requests.
// Arbitrary symlinks are still rejected by that traversal.
func nativeSourcePath(name string) string {
	const dataVolume = "/System/Volumes/Data"
	for _, alias := range []string{"/etc", "/tmp", "/var"} {
		if name == alias || strings.HasPrefix(name, alias+"/") {
			candidate := "/private" + name
			if samePathEntry(name, candidate) {
				name = candidate
			}
			break
		}
	}
	if name == dataVolume || strings.HasPrefix(name, dataVolume+"/") {
		return name
	}
	var mount unix.Statfs_t
	if err := unix.Statfs(name, &mount); err == nil && unix.ByteSliceToString(mount.Mntonname[:]) == dataVolume {
		candidate := filepath.Join(dataVolume, strings.TrimPrefix(name, "/"))
		if samePathEntry(name, candidate) {
			return candidate
		}
	}
	return name
}

func samePathEntry(a, b string) bool {
	first, err := os.Lstat(a)
	if err != nil {
		return false
	}
	second, err := os.Lstat(b)
	return err == nil && os.SameFile(first, second)
}
