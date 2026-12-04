//go:build linux || darwin

package main

import "os"

func makeSparse(*os.File) error { return nil }
