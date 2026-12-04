package main

import "golang.org/x/sys/unix"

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
