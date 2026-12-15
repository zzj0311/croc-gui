package main

import (
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

func browserPathKey(file *os.File, path string) string {
	// Use the opened object's spelling on case-insensitive APFS volumes.
	var buffer [unix.PathMax]byte
	_, _, err := unix.Syscall(unix.SYS_FCNTL, file.Fd(), unix.F_GETPATH, uintptr(unsafe.Pointer(&buffer[0])))
	runtime.KeepAlive(file)
	if err == 0 {
		if name := unix.ByteSliceToString(buffer[:]); filepath.IsAbs(name) {
			return filepath.Clean(name)
		}
	}
	return filepath.Clean(path)
}
