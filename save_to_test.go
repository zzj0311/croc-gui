package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSaveToRecoversCommitAfterPublication(t *testing.T) {
	dest := fixtureDevice(t, "fixture", relayConfig{})
	source := testStore(t)
	pairStores(t, dest.store, source, false)
	allowSaveTo(t, dest, source.id, true)
	root := t.TempDir()
	payload := filepath.Join(root, "payload")
	if err := os.Mkdir(payload, 0700); err != nil {
		t.Fatal(err)
	}
	data := []byte("verified before interruption")
	if err := os.WriteFile(filepath.Join(payload, "notes.txt"), data, 0600); err != nil {
		t.Fatal(err)
	}
	stamp, err := placementStamp(t.Context(), payload)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := placementIdentity(payload)
	if err != nil {
		t.Fatal(err)
	}
	id := randomID()
	key := placementKey(source.id, source.id, id)
	target := filepath.Join(root, "received")
	record := &filePlacement{
		placementView: placementView{Folder: root, State: "receiving"},
		Origin:        source.id, Source: source.id, ID: id, Default: root, Name: filepath.Base(target),
		Commit: &placementCommit{From: payload, To: target, Identity: identity, Stamp: stamp},
	}
	if err := dest.jobs.persistPlacement(key, record); err != nil {
		t.Fatal(err)
	}
	if err := publishPayload(payload, target); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	restarted := newJobs(ctx, dest.store, "fixture", dest.jobs.work)
	defer func() { cancel(); restarted.close() }()
	dest.jobs = restarted
	result := awaitPlacement(t, dest, source.id, placementRequest{ID: id, Source: source.id}, "saved")
	if result.Path != target || result.Moved {
		t.Fatalf("restart did not recognize the already published folder: %+v", result)
	}
	verifyFile(t, filepath.Join(target, "notes.txt"), data)
}

func allowSaveTo(t *testing.T, device testDevice, peer string, allow bool) {
	t.Helper()
	if err := device.store.update(func(cfg *settings) error {
		p := cfg.Peers[peer]
		p.Read = allow
		cfg.Peers[peer] = p
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func sameSaveFolder(path, folder string) bool {
	actual, first := os.Stat(filepath.Dir(path))
	expected, second := os.Stat(folder)
	return first == nil && second == nil && os.SameFile(actual, expected)
}

func awaitPlacement(t *testing.T, device testDevice, origin string, req placementRequest, state string) placementView {
	t.Helper()
	req.Action = "status"
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		result, err := device.jobs.placementAction(t.Context(), origin, req)
		if err != nil {
			t.Fatal(err)
		}
		view := result.(placementView)
		if view.State == state {
			return view
		}
		if view.State == "save-failed" {
			t.Fatalf("save failed while waiting for %s: %s", state, view.Error)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", state)
	return placementView{}
}

func TestSaveToGrantPlacementAndOneCompletedMove(t *testing.T) {
	dest := fixtureDevice(t, "fixture", relayConfig{})
	source := testStore(t)
	pairStores(t, dest.store, source, false)
	m := dest.jobs
	root := dest.store.snapshot().ReceiveDir
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	j, err := m.newLocked(source.id, "receive", "archive", "transferring")
	if err == nil {
		m.attachPlacementLocked(j, source.id, source.id, j.ID, root)
	}
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	req := placementRequest{ID: j.ID, Source: source.id, Folder: t.TempDir(), Action: "set"}
	if _, err := m.placementAction(t.Context(), source.id, req); err == nil {
		t.Fatal("a paired peer could change the folder without an opt-in grant")
	}
	allowSaveTo(t, dest, source.id, true)
	custom := t.TempDir()
	if volume := os.Getenv("CROCGUI_TEST_SAVE_VOLUME"); volume != "" {
		custom, err = os.MkdirTemp(volume, "crocgui-save-test-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(custom) })
	}
	if err := os.Mkdir(filepath.Join(custom, "Visible folder"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(custom, "hidden-from-picker.txt"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	list := req
	list.Action, list.Folder = "list", custom
	folders, err := m.placementAction(t.Context(), source.id, list)
	if err != nil {
		t.Fatal(err)
	}
	page := folders.(placementFolders)
	if page.Ref == nil || len(page.Names) != 1 || page.Names[0] != "Visible folder" {
		t.Fatalf("path listing did not return folders only: %+v", page)
	}
	req.Folder = dest.store.dir
	if _, err := m.placementAction(t.Context(), source.id, req); err == nil {
		t.Fatal("the save grant exposed the app data folder")
	}
	req.Folder = custom
	if _, err := m.placementAction(t.Context(), source.id, req); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(root, incomingPrefix+"fixture", "payload")
	if err := os.MkdirAll(filepath.Join(payload, "empty"), 0700); err != nil {
		t.Fatal(err)
	}
	body := []byte("validated file bytes")
	if err := os.WriteFile(filepath.Join(payload, "file.txt"), body, 0600); err != nil {
		t.Fatal(err)
	}
	stamp, err := placementStamp(t.Context(), payload)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	_, err = m.acceptPlacementLocked(j, payload, stamp)
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	first := awaitPlacement(t, dest, source.id, req, "saved")
	if first.Moved {
		t.Fatal("choosing a folder before validation consumed the completed move")
	}
	verifyFile(t, filepath.Join(first.Path, "file.txt"), body)
	if _, err := os.Stat(filepath.Join(first.Path, "empty")); err != nil {
		t.Fatal(err)
	}
	req.Folder = t.TempDir()
	collision := filepath.Join(req.Folder, filepath.Base(first.Path))
	if err := os.Mkdir(collision, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := m.placementAction(t.Context(), source.id, req); err != nil {
		t.Fatal(err)
	}
	_ = awaitPlacement(t, dest, source.id, req, "save-failed")
	verifyFile(t, filepath.Join(first.Path, "file.txt"), body)
	allowSaveTo(t, dest, source.id, false)
	req.Folder = t.TempDir()
	if _, err := m.placementAction(t.Context(), source.id, req); err == nil {
		t.Fatal("a revoked peer could move an already saved file")
	}
	status := req
	status.Action = "status"
	value, err := m.placementAction(t.Context(), source.id, status)
	if err != nil || !value.(placementView).Unavailable || value.(placementView).Path != "" {
		t.Fatalf("the revoked peer could not distinguish denial without learning the path: %+v, %v", value, err)
	}
	allowSaveTo(t, dest, source.id, true)
	cancelled, stop := context.WithCancel(t.Context())
	defer stop()
	m.mu.Lock()
	placement := m.placements[j.saveKey]
	placement.busy, placement.cancel, placement.State = true, stop, "saving"
	m.mu.Unlock()
	cancelRequest := req
	cancelRequest.Action = "cancel"
	if _, err := m.placementAction(t.Context(), source.id, cancelRequest); err != nil || cancelled.Err() != context.Canceled {
		t.Fatalf("the initiating peer did not cancel the save: %v", err)
	}
	verifyFile(t, filepath.Join(first.Path, "file.txt"), body)
	m.mu.Lock()
	placement.busy, placement.cancel, placement.State = false, nil, "save-failed"
	m.mu.Unlock()
	if _, err := m.placementAction(t.Context(), source.id, req); err != nil {
		t.Fatal(err)
	}
	last := awaitPlacement(t, dest, source.id, req, "saved")
	if !last.Moved || !sameSaveFolder(last.Path, req.Folder) {
		t.Fatalf("the completed move was not recorded: %+v", last)
	}
	verifyFile(t, filepath.Join(last.Path, "file.txt"), body)
	if _, err := os.Stat(first.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the former published folder remained after the move: %v", err)
	}
	req.Folder = t.TempDir()
	if _, err := m.placementAction(t.Context(), source.id, req); err == nil {
		t.Fatal("a second move was accepted")
	}
}

func TestPackagedSaveToFromInitiatingJobs(t *testing.T) {
	binary := integrationCroc(t)
	for _, kind := range []string{"send", "fetch", "copy"} {
		t.Run(kind, func(t *testing.T) {
			controller := fixtureDevice(t, binary, relayConfig{})
			source := controller
			dest := fixtureDevice(t, binary, relayConfig{})
			if kind == "fetch" {
				source = dest
				dest = controller
			} else if kind == "copy" {
				source = fixtureDevice(t, binary, relayConfig{})
			}
			if kind == "send" {
				pairStores(t, controller.store, dest.store, false)
				pairStores(t, dest.store, controller.store, false)
				connectFixtureDirect(t, controller, dest)
			} else {
				pairStores(t, controller.store, source.store, false)
				pairStores(t, source.store, controller.store, true)
				connectFixtureDirect(t, controller, source)
			}
			if kind == "copy" {
				pairStores(t, controller.store, dest.store, false)
				pairStores(t, dest.store, controller.store, false)
				pairStores(t, source.store, dest.store, false)
				pairStores(t, dest.store, source.store, false)
				connectFixtureDirect(t, controller, dest)
				connectFixtureDirect(t, source, dest)
			}
			if kind != "fetch" {
				allowSaveTo(t, dest, controller.store.id, true)
			}
			name := filepath.Join(t.TempDir(), "payload.txt")
			body := []byte("file moved from the initiating client")
			if err := os.WriteFile(name, body, 0600); err != nil {
				t.Fatal(err)
			}
			var job jobView
			var err error
			switch kind {
			case "send":
				job, err = controller.jobs.sendPaths(dest.store.id, []string{name})
			case "fetch":
				job, err = controller.jobs.fetch(source.store.id, []fileRef{fileReference(t, name)})
			case "copy":
				job, err = controller.jobs.copy(source.store.id, copyRequest{
					ID: randomID(), Target: dest.store.id, Refs: []fileRef{fileReference(t, name)},
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			waitForJob(t, controller.jobs, job.ID, "complete")
			before, err := controller.jobs.jobPlacement(t.Context(), job.ID, placementRequest{Action: "status"})
			if err != nil || before.(placementView).State != "saved" {
				t.Fatalf("the initiating job could not find the default save: %+v, %v", before, err)
			}
			folder := t.TempDir()
			if _, err := controller.jobs.jobPlacement(t.Context(), job.ID, placementRequest{Action: "set", Folder: folder}); err != nil {
				t.Fatal(err)
			}
			after := awaitPlacement(t, dest, controller.store.id, placementRequest{Source: source.store.id, ID: job.ID}, "saved")
			if !sameSaveFolder(after.Path, folder) || !after.Moved {
				t.Fatalf("the initiated move did not finish in the chosen directory: %+v", after)
			}
			verifyFile(t, filepath.Join(after.Path, filepath.Base(name)), body)
		})
	}
}
