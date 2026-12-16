package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestUpdateRetentionUsesOneVersionAcrossPlatformsAndWaitsForDelivery(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	old := makeCachedUpdateFixture(t, root, "CrocGUI-windows-amd64", "v0.2.17", now)
	unpin, err := pinUpdatePackage(root, "v0.2.17", old)
	if err != nil {
		t.Fatal(err)
	}
	defer unpin()
	otherOld := makeCachedUpdateFixture(t, root, "CrocGUI-linux-arm64", "v0.2.17", now)
	oldPartial := makeUpdateDownloadFixture(t, root, "v0.2.17", 2, now)
	newPartial := makeUpdateDownloadFixture(t, root, "v0.2.18", 3, now)
	releaseNew, err := pinUpdatePackage(root, "v0.2.18", newPartial)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseNew()
	if !updateDirectory(old) || !updateDirectory(newPartial) {
		t.Fatal("cleanup interrupted an active package user")
	}
	assertUpdateRemoved(t, otherOld)
	assertUpdateRemoved(t, oldPartial)
	if _, err := pinUpdatePackage(root, "v0.2.17", old); !errors.Is(err, errUpdateSelectionChanged) {
		t.Fatalf("a later request could select the superseded release: %v", err)
	}
	unpin()
	assertUpdateRemoved(t, old)
	verifyFile(t, filepath.Join(root, "update-version.json"), []byte(`"v0.2.18"`))
}

func TestUpdateRetentionExpiresBytesWithoutRenewingOnReuse(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	expired := now.Add(-savedPartialLifetime - time.Hour)
	oldPackage := makeCachedUpdateFixture(t, root, "CrocGUI-linux-amd64", "v0.2.18", expired)
	freshPackage := makeCachedUpdateFixture(t, root, "CrocGUI-windows-arm64", "v0.2.18", now)
	oldPartial := makeUpdateDownloadFixture(t, root, "v0.2.18", 2, expired)
	freshPartial := makeUpdateDownloadFixture(t, root, "v0.2.18", 3, now)
	pruneUpdateCache(root, now)
	assertUpdateRemoved(t, oldPackage)
	assertUpdateRemoved(t, oldPartial)
	_, release, err := pinCachedPeerUpdate(root, "CrocGUI-windows-arm64")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if !updateDirectory(freshPackage) || !updateDirectory(freshPartial) {
		t.Fatal("fresh packages were removed")
	}
	pruneUpdateCache(root, now.Add(savedPartialLifetime))
	assertUpdateRemoved(t, freshPackage)
	assertUpdateRemoved(t, freshPartial)
}

func makeCachedUpdateFixture(t *testing.T, root, platform, version string, when time.Time) string {
	t.Helper()
	dir := filepath.Join(root, "update-cache", platform, version)
	writeUpdateFixture(t, filepath.Join(dir, cachedUpdateMetadata), "{}")
	archive := filepath.Join(dir, "payload", platform+".zip")
	writeUpdateFixture(t, archive, "zip")
	if err := os.Chtimes(archive, when, when); err != nil {
		t.Fatal(err)
	}
	return dir
}

func makeUpdateDownloadFixture(t *testing.T, root, version string, id int64, when time.Time) string {
	t.Helper()
	asset := fixtureReleaseAsset([]byte("archive"))
	asset.ID = id
	dir := filepath.Join(root, "update-downloads", downloadKey(version, asset))
	part := filepath.Join(dir, "archive.part")
	writeUpdateFixture(t, part, "par")
	if err := os.Chtimes(part, when, when); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateJSON(filepath.Join(dir, "asset.json"), downloadRecord{
		Version: version, Asset: asset, Updated: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeUpdateFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func assertUpdateRemoved(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected cleanup of %s, got %v", path, err)
	}
}

func TestInstallerCleanupKeepsAnInterruptedInstallBackup(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	parent := filepath.Join(root, packageLabel())
	app, croc := filepath.Join(parent, "crocgui"), filepath.Join(parent, "croc")
	if runtime.GOOS == "windows" {
		app, croc = app+".exe", croc+".exe"
	}
	if runtime.GOOS == "darwin" {
		parent = root
		app = filepath.Join(root, "Croc GUI.app", "Contents", "MacOS", "crocgui")
		croc = filepath.Join(filepath.Dir(app), "croc")
	}
	writeUpdateFixture(t, app, "running")
	writeUpdateFixture(t, croc, "bundled")
	helper := filepath.Join(state, "updates", "request-1234")
	writeUpdateFixture(t, filepath.Join(helper, filepath.Base(app)), "old executable")
	ordinary := filepath.Join(state, "saved-receives", "important")
	writeUpdateFixture(t, ordinary, "partial transfer")

	request := func(id string) (requestDir, stage string) {
		requestDir = filepath.Join(state, "updates", "request-"+id)
		stage = filepath.Join(parent, ".crocgui-update-"+id)
		writeUpdateFixture(t, filepath.Join(requestDir, filepath.Base(app)), "worker")
		spec := installUpdate{StateDir: state, App: app, Staging: stage, Tracked: true}
		if err := writePrivateJSON(filepath.Join(requestDir, "update.json"), spec); err != nil {
			t.Fatal(err)
		}
		return requestDir, stage
	}
	abandoned, unpacked := request("2345")
	writeUpdateFixture(t, filepath.Join(unpacked, filepath.Base(app)), "not yet installed")
	interrupted, interruptedStage := request("3456")
	backup := filepath.Join(interruptedStage, ".previous-"+filepath.Base(app))
	writeUpdateFixture(t, backup, "backup")
	expired := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(interruptedStage, expired, expired); err != nil {
		t.Fatal(err)
	}
	complete, completeStage := request("4567")
	writeUpdateFixture(t, filepath.Join(complete, "installed"), "")
	writeUpdateFixture(t, filepath.Join(completeStage, ".previous-"+filepath.Base(app)), "previous")
	legacy := filepath.Join(parent, ".crocgui-update-5678")
	if runtime.GOOS != "darwin" {
		writeUpdateFixture(t, filepath.Join(legacy, ".previous-"+filepath.Base(app)), "previous")
		if err := os.Chtimes(legacy, expired, expired); err != nil {
			t.Fatal(err)
		}
	}
	cleanInstallerFiles(state, app, croc, time.Now())
	for _, path := range []string{helper, abandoned, unpacked, complete, completeStage, legacy} {
		assertUpdateRemoved(t, path)
	}
	if !updateDirectory(interrupted) {
		t.Fatal("the interrupted request lost its recovery metadata")
	}
	verifyFile(t, backup, []byte("backup"))
	verifyFile(t, ordinary, []byte("partial transfer"))
}
