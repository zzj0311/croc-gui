//go:build !darwin && !windows

package main

import (
	"os"
	"path/filepath"
)

func browserPathKey(_ *os.File, path string) string {
	return filepath.Clean(path)
}
