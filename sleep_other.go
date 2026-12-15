//go:build !darwin && !linux && !windows

package main

import "context"

func acquireSleepInhibitor(context.Context) (func(), error) {
	return nil, errSleepNotApplicable
}
