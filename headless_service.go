package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	headlessUnit       = "crocgui.service"
	serviceRestartCode = 75
)

type serviceUpdate struct{ request string }

func (u serviceUpdate) Error() string { return "the service has a staged update" }

func serviceUnit(exe, state, croc, listen string) string {
	args := []string{exe, "--no-tray", "--systemd", "--state-dir=" + state, "--peer-listen=" + listen}
	if croc != "" {
		args = append(args, "--croc="+croc)
	}
	for i, arg := range args {
		args[i] = strconv.Quote(strings.ReplaceAll(arg, "%", "%%"))
	}
	return "[Unit]\nDescription=Croc GUI headless\n\n[Service]\nExecStart=:" + strings.Join(args, " ") +
		fmt.Sprintf("\nRestart=on-failure\nRestartSec=3s\nRestartForceExitStatus=%d\nTimeoutStopSec=60s\n\n[Install]\nWantedBy=default.target\n", serviceRestartCode)
}

func installUserService(opt options) error {
	if runtime.GOOS != "linux" {
		return errors.New("a systemd user service is available on Linux")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	state, err := filepath.Abs(opt.StateDir)
	if err != nil {
		return err
	}
	croc := opt.Croc
	if croc != "" {
		croc, err = filepath.Abs(croc)
		if err != nil {
			return err
		}
	}
	config, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	target := filepath.Join(config, "systemd", "user", headlessUnit)
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return err
	}
	data := []byte(serviceUnit(exe, state, croc, opt.PeerListen))
	f, err := os.CreateTemp(filepath.Dir(target), ".crocgui-unit-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return errors.Join(err, closeErr)
	}
	if err = os.Rename(f.Name(), target); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run() != nil {
		return fmt.Errorf("unit written to %s, but the systemd user manager could not reload it", target)
	}
	return nil
}

func (a *api) isHeadlessLinux() bool { return runtime.GOOS == "linux" && a.headless }

func (a *api) headlessStatus(w http.ResponseWriter, r *http.Request) {
	if !a.isHeadlessLinux() {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	view := map[string]string{"status": "systemd user manager unavailable", "enabled": "unknown", "linger": "unknown"}
	data, _ := exec.CommandContext(ctx, "systemctl", "--user", "show", headlessUnit, "--property=ActiveState,UnitFileState,LoadState").Output()
	for line := range strings.SplitSeq(string(data), "\n") {
		key, value, _ := strings.Cut(line, "=")
		switch key {
		case "ActiveState":
			view["status"] = value
		case "UnitFileState":
			if value != "" {
				view["enabled"] = value
			}
		case "LoadState":
			if value == "not-found" {
				view["enabled"] = "unit missing"
			}
		}
	}
	if data, err := exec.CommandContext(ctx, "loginctl", "show-user", strconv.Itoa(os.Getuid()), "--property=Linger", "--value").Output(); err == nil {
		if value := strings.TrimSpace(string(data)); value == "yes" || value == "no" {
			view["linger"] = value
		}
	}
	reply(w, view, nil)
}
