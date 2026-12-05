//go:build linux || darwin

package main

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func sourceFileIdentity(_ *os.File, info os.FileInfo) (sourceIdentity, error) {
	stat := info.Sys().(*syscall.Stat_t)
	return sourceIdentity{Volume: uint64(stat.Dev), File: uint64(stat.Ino)}, nil
}

func readableFileStat(file *os.File) (os.FileInfo, error) { return file.Stat() }

func openSourceData(file *os.File, _ os.FileInfo) (*os.File, error) { return file, nil }

func makePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("the app data directory must be private to the current user (mode 0700)")
	}
	return nil
}

func openChild(parent *os.File, name string) (*os.File, error) {
	var before unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &before, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	kind := before.Mode & unix.S_IFMT
	if kind != unix.S_IFDIR && kind != unix.S_IFREG {
		return nil, excludedFile
	}
	flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	if kind == unix.S_IFDIR {
		flags |= unix.O_DIRECTORY
	}
	fd, err := unix.Openat(int(parent.Fd()), name, flags, 0)
	if err != nil {
		return nil, err
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || before.Dev != after.Dev ||
		before.Ino != after.Ino || after.Mode&unix.S_IFMT != kind {
		_ = unix.Close(fd)
		return nil, errors.New("file changed while opening")
	}
	return os.NewFile(uintptr(fd), filepath.Join(parent.Name(), name)), nil
}

func sameVolume(a, b os.FileInfo) bool {
	return a.Sys().(*syscall.Stat_t).Dev == b.Sys().(*syscall.Stat_t).Dev
}
