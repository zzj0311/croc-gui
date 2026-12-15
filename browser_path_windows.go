package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/windows"
)

func browserPathKey(file *os.File, path string) string {
	name, ok := windowsHandlePath(windows.Handle(file.Fd()))
	runtime.KeepAlive(file)
	if ok {
		if host, unc := strings.CutPrefix(name, `\\?\UNC\`); unc {
			return filepath.Clean(`\\` + host)
		}
		if name = strings.TrimPrefix(name, `\\?\`); filepath.IsAbs(name) {
			return filepath.Clean(name)
		}
	}
	return filepath.Clean(path)
}
