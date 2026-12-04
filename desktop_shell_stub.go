//go:build !desktop

package main

import (
	"context"
	"errors"
)

func prepareDesktop(context.Context, *api, bool) (func() error, error) {
	return nil, errors.New("build the desktop package, or use --no-tray for headless testing")
}
