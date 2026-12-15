package main

import (
	"context"
	"os"
	"strings"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

func acquireSleepInhibitor(ctx context.Context) (func(), error) {
	release, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	if strings.Contains(strings.ToLower(string(release)), "microsoft") || os.Getenv("WSL_INTEROP") != "" {
		return nil, errSleepNotApplicable
	}
	bus, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	defer bus.Close()
	var fd dbus.UnixFD
	err = bus.Object("org.freedesktop.login1", "/org/freedesktop/login1").
		CallWithContext(ctx, "org.freedesktop.login1.Manager.Inhibit", 0,
			"sleep", "Croc GUI", "Active transfer", "block").Store(&fd)
	if err != nil {
		return nil, err
	}
	return func() { _ = unix.Close(int(fd)) }, nil
}
