//go:build !crocworker

package main

import "context"

func runSourceWorker(context.Context) int { return 1 }
