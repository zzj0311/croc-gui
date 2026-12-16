package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func installerSuffix(name, prefix string) string {
	suffix, ok := strings.CutPrefix(name, prefix)
	if !ok || suffix == "" || len(suffix) > 10 || strings.Trim(suffix, "0123456789") != "" {
		return ""
	}
	return suffix
}

func (u installUpdate) ownsStaging(requestDir, parent string) bool {
	suffix := installerSuffix(filepath.Base(requestDir), "request-")
	return suffix != "" && filepath.Dir(requestDir) == filepath.Join(u.StateDir, "updates") &&
		u.Staging == filepath.Join(parent, ".crocgui-update-"+suffix)
}

func (a *api) cleanUpdateInstallers(ctx context.Context) {
	app, err := os.Executable()
	if err != nil {
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case a.update <- struct{}{}:
			a.jobs.mu.Lock()
			closing := a.jobs.closing
			a.jobs.mu.Unlock()
			if !closing && ctx.Err() == nil {
				cleanInstallerFiles(a.store.dir, app, a.jobs.binary, time.Now())
			}
			<-a.update
		default:
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func cleanInstallerFiles(stateDir, app, croc string, now time.Time) {
	probe := installUpdate{StateDir: stateDir, Staging: stateDir, App: app}
	parent, moves, err := probe.destinations()
	if err != nil {
		return
	}
	requests := filepath.Join(stateDir, "updates")
	tracked := make(map[string]bool)
	if updateDirectory(requests) {
		dirs, _ := os.ReadDir(requests)
		for _, entry := range dirs {
			path := filepath.Join(requests, entry.Name())
			if installerSuffix(entry.Name(), "request-") != "" && updateDirectory(path) {
				var spec installUpdate
				if readTransferRecord(filepath.Join(path, "update.json"), &spec, 32<<10) == nil &&
					spec.Tracked && spec.ownsStaging(path, parent) {
					tracked[spec.Staging] = true
				}
				cleanInstallerRequest(stateDir, app, parent, path)
			}
		}
	}
	// The older installer used unrelated random names for its request and
	// staging paths. Attribute backup-only directories to a running install
	// in its package folder after checking the bundled croc executable.
	if runtime.GOOS == "darwin" || !strings.EqualFold(filepath.Base(parent), packageLabel()) {
		return
	}
	bundled, err := os.Lstat(moves[1].Destination)
	checked, checkErr := os.Stat(croc)
	if err != nil || checkErr != nil || !bundled.Mode().IsRegular() ||
		!os.SameFile(bundled, checked) || updateFileTime(app).IsZero() {
		return
	}
	dirs, _ := os.ReadDir(parent)
	for _, dir := range dirs {
		stage := filepath.Join(parent, dir.Name())
		if tracked[stage] || installerSuffix(dir.Name(), ".crocgui-update-") == "" || !updateDirectory(stage) {
			continue
		}
		info, err := dir.Info()
		if err != nil || now.Sub(info.ModTime()) < time.Hour {
			continue
		}
		cleanLegacyInstallerStage(stage, moves)
	}
}

func cleanInstallerRequest(stateDir, app, parent, request string) {
	var spec installUpdate
	record := filepath.Join(request, "update.json")
	err := readTransferRecord(record, &spec, 32<<10)
	if errors.Is(err, os.ErrNotExist) {
		if installerFilesOnly(request, filepath.Base(app), "installer.lock") {
			_ = os.RemoveAll(request)
		}
		return
	}
	if err != nil || !spec.Tracked || spec.StateDir != stateDir || spec.App != app ||
		!spec.ownsStaging(request, parent) ||
		!installerFilesOnly(request, filepath.Base(app), "update.json", "installer.lock", "installed", "release.zip") {
		return
	}
	worker, err := lockInstance(filepath.Join(request, "installer.lock"))
	if err != nil {
		return
	}
	remove := retireTrackedStage(spec.Staging, request)
	_ = worker.Close()
	if remove {
		_ = os.RemoveAll(request)
	}
}

func retireTrackedStage(stage, request string) bool {
	if _, err := os.Lstat(stage); errors.Is(err, os.ErrNotExist) {
		return true
	}
	if !updateDirectory(stage) {
		return false
	}
	changes, err := os.ReadDir(stage)
	if err != nil {
		return false
	}
	if updateFileTime(filepath.Join(request, "installed")).IsZero() {
		for _, item := range changes {
			if strings.HasPrefix(item.Name(), ".previous-") {
				return false
			}
		}
	}
	return os.RemoveAll(stage) == nil
}

func cleanLegacyInstallerStage(stage string, moves []updateMove) {
	names := make([]string, 0, len(moves))
	for _, move := range moves {
		names = append(names, ".previous-"+filepath.Base(move.Destination))
	}
	if installerFilesOnly(stage, names...) {
		_ = os.RemoveAll(stage)
	}
}

func installerFilesOnly(dir string, names ...string) bool {
	items, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, item := range items {
		if !item.Type().IsRegular() {
			return false
		}
		match := false
		for _, name := range names {
			match = match || item.Name() == name
		}
		if !match {
			return false
		}
	}
	return true
}
