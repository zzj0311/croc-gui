//go:build !darwin && !windows

package main

func nativeSourcePath(name string) string { return name }
