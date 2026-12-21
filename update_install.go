package main

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type installUpdate struct {
	StateDir    string
	Staging     string
	App         string
	RestartArgs []string
	Tracked     bool
}

type updateMove struct {
	Source      string
	Destination string
}

func (u installUpdate) destinations() (string, []updateMove, error) {
	if !filepath.IsAbs(u.App) || !filepath.IsAbs(u.Staging) || !filepath.IsAbs(u.StateDir) {
		return "", nil, errors.New("invalid update paths")
	}
	if runtime.GOOS == "darwin" {
		contents := filepath.Dir(filepath.Dir(u.App))
		bundle := filepath.Dir(contents)
		if filepath.Base(contents) != "Contents" || filepath.Base(filepath.Dir(u.App)) != "MacOS" ||
			!strings.HasSuffix(bundle, ".app") {
			return "", nil, errors.New("install the Croc GUI application bundle first")
		}
		return filepath.Dir(bundle), []updateMove{{
			Source: filepath.Join(u.Staging, "Croc GUI.app"), Destination: bundle,
		}}, nil
	}
	app, croc := "crocgui", "croc"
	if runtime.GOOS == "windows" {
		app, croc = app+".exe", croc+".exe"
	}
	if !strings.EqualFold(filepath.Base(u.App), app) {
		return "", nil, errors.New("run the app under its original filename to install updates")
	}
	parent := filepath.Dir(u.App)
	return parent, []updateMove{
		{filepath.Join(u.Staging, app), u.App},
		{filepath.Join(u.Staging, croc), filepath.Join(parent, croc)},
	}, nil
}

func unpackUpdate(archive, dir string) error {
	z, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer z.Close()
	root := packageLabel() + "/"
	var expanded uint64
	for _, f := range z.File {
		relative, exists := strings.CutPrefix(f.Name, root)
		if !exists || relative == "" || f.FileInfo().IsDir() {
			continue
		}
		if path.Clean(relative) != relative || strings.Contains(relative, "\\") ||
			!filepath.IsLocal(filepath.FromSlash(relative)) || !f.Mode().IsRegular() {
			return errors.New("the release archive contains an unsafe path")
		}
		if runtime.GOOS == "darwin" {
			if !strings.HasPrefix(relative, "Croc GUI.app/Contents/") {
				continue
			}
		} else {
			switch relative {
			case "crocgui", "croc", "crocgui.exe", "croc.exe":
			default:
				continue
			}
		}
		if f.UncompressedSize64 > 2*maxUpdateArchive-expanded {
			return errors.New("the expanded update package is too large")
		}
		expanded += f.UncompressedSize64
		target := filepath.Join(dir, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
			return err
		}
		entry, err := f.Open()
		if err != nil {
			return err
		}
		err = writeNewUpdateFile(target, entry, f.Mode().Perm(), int64(f.UncompressedSize64))
		_ = entry.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func writeNewUpdateFile(target string, from io.Reader, mode os.FileMode, size int64) error {
	file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode|0600)
	if err != nil {
		return err
	}
	n, err := io.Copy(file, io.LimitReader(from, size+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil || n != size {
		_ = os.Remove(target)
		return errors.New("an update file could not be copied completely")
	}
	return nil
}

func stageUpdate(m *jobs, prepareArchive func(string) error) (installUpdate, string, error) {
	app, err := os.Executable()
	if err != nil {
		return installUpdate{}, "", err
	}
	updatesDir := filepath.Join(m.store.dir, "updates")
	if err := makePrivateDir(updatesDir); err != nil {
		return installUpdate{}, "", err
	}
	private, err := os.MkdirTemp(updatesDir, "request-")
	if err != nil {
		return installUpdate{}, "", err
	}
	spec := installUpdate{StateDir: m.store.dir, Staging: private, App: app, RestartArgs: m.restartArgs, Tracked: true}
	parent, _, err := spec.destinations()
	if err != nil {
		_ = os.RemoveAll(private)
		return installUpdate{}, "", err
	}
	staging := filepath.Join(parent, ".crocgui-update-"+strings.TrimPrefix(filepath.Base(private), "request-"))
	spec.Staging = staging
	data, err := json.Marshal(spec)
	if err == nil {
		err = os.WriteFile(filepath.Join(private, "update.json"), data, 0600)
	}
	if err != nil {
		_ = os.RemoveAll(private)
		return installUpdate{}, "", err
	}
	if err := os.Mkdir(staging, 0700); err != nil {
		_ = os.RemoveAll(private)
		return installUpdate{}, "", errors.New("Croc GUI cannot write to its installation folder")
	}
	success := false
	defer func() {
		if !success {
			_ = os.RemoveAll(staging)
			_ = os.RemoveAll(private)
		}
	}()
	if err := os.WriteFile(filepath.Join(staging, ".update-attempt"), nil, 0600); err != nil {
		return installUpdate{}, "", err
	}
	archive := filepath.Join(private, "release.zip")
	if err := prepareArchive(archive); err != nil {
		return installUpdate{}, "", err
	}
	if err := unpackUpdate(archive, staging); err != nil {
		return installUpdate{}, "", err
	}
	_ = os.Remove(archive)
	if err := spec.checkFiles(); err != nil {
		return installUpdate{}, "", err
	}
	worker := filepath.Join(private, filepath.Base(app))
	if !m.supervised {
		input, err := os.Open(app)
		if err != nil {
			return installUpdate{}, "", err
		}
		defer input.Close()
		info, err := input.Stat()
		if err != nil {
			return installUpdate{}, "", err
		}
		if err := writeNewUpdateFile(worker, input, 0700, info.Size()); err != nil {
			return installUpdate{}, "", err
		}
	}
	success = true
	return spec, worker, nil
}

func (u installUpdate) checkFiles() error {
	_, moves, err := u.destinations()
	if err != nil {
		return err
	}
	for _, move := range moves {
		if _, err := os.Lstat(move.Source); err != nil {
			return errors.New("the update package is missing its application files")
		}
	}
	if runtime.GOOS == "darwin" {
		base := filepath.Join(moves[0].Source, "Contents")
		for _, file := range []string{"Info.plist", "MacOS/crocgui", "MacOS/croc"} {
			info, err := os.Lstat(filepath.Join(base, filepath.FromSlash(file)))
			if err != nil || !info.Mode().IsRegular() {
				return errors.New("the update package is missing part of the application bundle")
			}
		}
	}
	return nil
}

func applyUpdate(request string) error {
	return applyUpdateMode(request, true)
}

func applyUpdateMode(request string, restart bool) error {
	data, err := os.ReadFile(request)
	if err != nil {
		return err
	}
	var spec installUpdate
	if err := json.Unmarshal(data, &spec); err != nil {
		return err
	}
	defer func() {
		if !spec.Tracked {
			_ = os.Remove(request)
		}
		if !restart && !spec.Tracked {
			_ = os.Remove(filepath.Dir(request))
		}
	}()
	parent, moves, err := spec.destinations()
	if err != nil || filepath.Dir(spec.Staging) != parent ||
		!strings.HasPrefix(filepath.Base(spec.Staging), ".crocgui-update-") {
		return errors.New("invalid staged update")
	}
	if spec.Tracked {
		if !spec.ownsStaging(filepath.Dir(request), parent) {
			return errors.New("invalid update request directory")
		}
		worker, err := lockInstance(filepath.Join(filepath.Dir(request), "installer.lock"))
		if err != nil {
			return err
		}
		defer worker.Close()
	}
	if err := spec.checkFiles(); err != nil {
		return err
	}
	var lock *os.File
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		lock, err = lockInstance(filepath.Join(spec.StateDir, "instance.lock"))
		if err == nil {
			break
		}
		if !errors.Is(err, alreadyRunning) {
			return err
		}
		time.Sleep(150 * time.Millisecond)
	}
	if lock == nil {
		return errors.New("the running app did not quit for the update")
	}
	err = replaceInstall(spec.Staging, moves)
	note := "Croc GUI was updated."
	if err != nil {
		note = "Croc GUI could not install the update. Check installation folder permissions."
	} else {
		if spec.Tracked {
			_ = os.WriteFile(filepath.Join(filepath.Dir(request), "installed"), nil, 0600)
		}
		_ = os.RemoveAll(spec.Staging)
	}
	_ = os.WriteFile(filepath.Join(spec.StateDir, "update-status"), []byte(note), 0600)
	_ = lock.Close()
	if !restart {
		return err
	}
	args := spec.RestartArgs
	if len(args) == 0 {
		args = []string{"--state-dir", spec.StateDir}
	}
	cmd := exec.Command(spec.App, args...)
	restartErr := cmd.Start()
	if restartErr == nil {
		_ = cmd.Process.Release()
	}
	return errors.Join(err, restartErr)
}

var errUpdateTransfersActive = errors.New("wait for active transfers to finish before installing the update")

func (m *jobs) updateReadyLocked() error {
	if m.closing || m.ctx.Err() != nil {
		return errors.New("Croc GUI is already closing")
	}
	for _, p := range m.placements {
		if p.busy {
			return errUpdateTransfersActive
		}
	}
	for _, j := range m.items {
		if !terminal(j.State) || j.running || j.attempt != nil && !j.attempt.finished() {
			return errUpdateTransfersActive
		}
	}
	return nil
}

func (m *jobs) startUpdateWorker(worker, requestedBy string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.updateReadyLocked(); err != nil {
		return err
	}
	if requestedBy != "" {
		// Keep the grant valid through Start so a concurrent revocation takes
		// effect either before installation begins or after it has committed.
		m.store.mu.RLock()
		defer m.store.mu.RUnlock()
		if !m.store.settings.Peers[requestedBy].Update {
			return errRemoteUpdateDenied
		}
	}
	request := filepath.Join(filepath.Dir(worker), "update.json")
	if m.supervised {
		m.serviceUpdate, m.closing = request, true
		return nil
	}
	cmd := exec.Command(worker, "--apply-update", request)
	hideChildWindow(cmd)
	if err := cmd.Start(); err != nil {
		return errors.New("could not start the update installer")
	}
	_ = cmd.Process.Release()
	m.closing = true
	return nil
}

func replaceInstall(staging string, moves []updateMove) error {
	backups := make([]updateMove, 0, len(moves))
	installed := make([]updateMove, 0, len(moves))
	rollback := func() error {
		var rollbackErr error
		for i := len(installed) - 1; i >= 0; i-- {
			move := installed[i]
			rollbackErr = errors.Join(rollbackErr, os.Rename(move.Destination, move.Source))
		}
		for i := len(backups) - 1; i >= 0; i-- {
			move := backups[i]
			rollbackErr = errors.Join(rollbackErr, os.Rename(move.Source, move.Destination))
		}
		return rollbackErr
	}
	for _, move := range moves {
		backup := filepath.Join(staging, ".previous-"+filepath.Base(move.Destination))
		err := os.Rename(move.Destination, backup)
		if err == nil {
			backups = append(backups, updateMove{backup, move.Destination})
		} else if !os.IsNotExist(err) {
			return errors.Join(err, rollback())
		}
		if err := os.Rename(move.Source, move.Destination); err != nil {
			return errors.Join(err, rollback())
		}
		installed = append(installed, move)
	}
	return nil
}
