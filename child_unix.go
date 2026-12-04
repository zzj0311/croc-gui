//go:build linux || darwin

package main

import "os/exec"

func hideChildWindow(_ *exec.Cmd) {}
