package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCopyBetweenPeers(t *testing.T) {
	binary := integrationCroc(t)
	for _, via := range []route{directRoute, relayRoute} {
		t.Run(string(via), func(t *testing.T) {
			var cfg relayConfig
			if via == relayRoute {
				cfg = testStockRelay(t)
			}
			controller := fixtureDevice(t, "", relayConfig{})
			source, destination := fixtureDevice(t, binary, cfg), fixtureDevice(t, binary, cfg)
			pairStores(t, controller.store, source.store, false)
			pairStores(t, controller.store, destination.store, false)
			pairStores(t, source.store, controller.store, true)
			pairStores(t, source.store, destination.store, false)
			pairStores(t, destination.store, controller.store, false)
			pairStores(t, destination.store, source.store, false)
			connectFixtureDirect(t, controller, source)
			if via == directRoute {
				connectFixtureDirect(t, source, destination)
			} else {
				source.links.updateRelayWorkers(source.store.snapshot())
				destination.links.updateRelayWorkers(destination.store.snapshot())
				waitForRoute(t, source, destination.store.id, relayRoute)
			}

			folder := filepath.Join(t.TempDir(), "Field notes")
			nested := filepath.Join(folder, "Nested")
			empty := filepath.Join(folder, "Empty")
			for _, dir := range []string{nested, empty} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			first := filepath.Join(t.TempDir(), "report.txt")
			second := filepath.Join(t.TempDir(), "report.txt")
			for path, data := range map[string]string{
				filepath.Join(nested, "notes.txt"): "end-to-end payload",
				first:                              "first report", second: "second report",
			} {
				if err := os.WriteFile(path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			req := copyRequest{ID: randomID(), Target: destination.store.id, Refs: []fileRef{
				fileReference(t, folder), fileReference(t, first), fileReference(t, second),
			}}

			var targets map[string]string
			if err := controller.links.call(t.Context(), source.store.id, "copy-targets", []string{req.Target}, &targets); err != nil || targets[req.Target] != "ready" {
				t.Fatalf("source could not reach destination: %v, %v", targets, err)
			}
			// The original submission reached the source. Repeat its ID to
			// exercise the dashboard recovering from a missing acknowledgement.
			if err := controller.links.call(t.Context(), source.store.id, "copy-start", req, nil); err != nil {
				t.Fatal(err)
			}
			view, err := controller.jobs.copy(source.store.id, req)
			if err != nil {
				t.Fatal(err)
			}
			if duplicate, err := controller.jobs.copy(source.store.id, req); err != nil || duplicate.ID != view.ID {
				t.Fatal("dashboard created a duplicate copy", err)
			}
			controller.links.drop(source.store.id)
			source.links.drop(controller.store.id)

			source.jobs.mu.Lock()
			sourceJob := source.jobs.copies[remoteKey{controller.store.id, req.ID}].job.ID
			source.jobs.mu.Unlock()
			if job := waitForJob(t, source.jobs, sourceJob, "complete"); job.Route != via {
				t.Fatalf("copy took %s instead of %s", job.Route, via)
			}
			connectFixtureDirect(t, controller, source)
			if job := waitForJob(t, controller.jobs, view.ID, "complete"); job.Route != via || job.Peer != source.store.id || job.Target != req.Target {
				t.Fatalf("dashboard did not recover source and destination progress: %+v", job)
			} else {
				adapter := socketAdapter(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
				requireTransferAdapters(t, job, adapter)
			}
			if err := controller.links.call(t.Context(), source.store.id, "copy-start", req, nil); err != nil {
				t.Fatal(err)
			}
			root := destination.store.snapshot().ReceiveDir
			items, err := os.ReadDir(root)
			if err != nil || len(items) != 1 {
				t.Fatalf("expected exactly one published destination folder: %v, %v", items, err)
			}
			received := filepath.Join(root, items[0].Name())
			verifyFile(t, filepath.Join(received, "Field notes", "Nested", "notes.txt"), []byte("end-to-end payload"))
			verifyFile(t, filepath.Join(received, "report.txt"), []byte("first report"))
			verifyFile(t, filepath.Join(received, "report (2).txt"), []byte("second report"))
			if info, err := os.Stat(filepath.Join(received, "Field notes", "Empty")); err != nil || !info.IsDir() {
				t.Fatal("copy lost empty folder", err)
			}
			if items, err := os.ReadDir(controller.jobs.work); err != nil || len(items) != 0 {
				t.Fatalf("controller wrote transfer payload: %v, %v", items, err)
			}
			if _, err := os.Stat(controller.store.snapshot().ReceiveDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("controller used its receive folder: %v", err)
			}
		})
	}
}

func TestCopyAccessAndCancellation(t *testing.T) {
	controller, other := testStore(t), testStore(t)
	source, destination := fixtureDevice(t, "test-croc", relayConfig{}), fixtureDevice(t, "", relayConfig{})
	pairStores(t, source.store, controller, false)
	pairStores(t, source.store, other, true)
	req := copyRequest{ID: randomID(), Target: destination.store.id, Refs: []fileRef{{randomID(), []string{"test.txt"}}}}
	if _, err := source.jobs.serveCopy(controller.id, req); !errors.Is(err, errCopyRead) {
		t.Fatal("missing read permission was accepted", err)
	}
	pairStores(t, source.store, controller, true)
	if _, err := source.jobs.serveCopy(controller.id, req); err == nil {
		t.Fatal("unpaired destination was accepted")
	}
	pairStores(t, source.store, destination.store, false)
	pairStores(t, destination.store, source.store, false)
	if _, err := source.jobs.serveCopy(controller.id, req); err == nil {
		t.Fatal("offline destination was accepted")
	}
	if got, err := source.jobs.copyStatus(controller.id, req.ID, true); err != nil || got.State != "cancelled" {
		t.Fatal("initial cancellation was not recorded", err)
	}
	connectFixtureDirect(t, source, destination)
	if got, err := source.jobs.serveCopy(controller.id, req); err != nil || got.Accepted {
		t.Fatal("a delayed start ignored the cancellation", err)
	}

	source.jobs.mu.Lock()
	job, err := source.jobs.newLocked(destination.store.id, "send", "copy", "transferring")
	if err == nil {
		job.requestedBy = controller.id
		source.jobs.copies[remoteKey{controller.id, req.ID}] = copyRecord{job: job}
	}
	source.jobs.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.jobs.copyStatus(other.id, req.ID, false); err == nil {
		t.Fatal("another paired device read this copy's status")
	}
	if _, err := source.jobs.copyStatus(other.id, req.ID, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := source.jobs.copyStatus(controller.id, req.ID, false); got.State != "transferring" {
		t.Fatal("another paired device cancelled this copy")
	}
	pairStores(t, source.store, controller, false)
	source.jobs.cancelPeer(controller.id, true)
	if got, err := source.jobs.copyStatus(controller.id, req.ID, false); err != nil || got.State != "cancelled" {
		t.Fatal("revoking the initiating peer did not cancel its copy", err)
	}
}

func TestPairingPermissionDefaults(t *testing.T) {
	receiver, defaults, optOut := testStore(t), testStore(t), testStore(t)
	a := &api{store: receiver}
	submit := func(path string, body map[string]any) deviceView {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		a.pair(w, httptest.NewRequest("POST", path, bytes.NewReader(payload)))
		var view deviceView
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil {
			t.Fatalf("pairing failed: status %d, %s", w.Code, w.Body)
		}
		return view
	}
	if preview := submit("/api/preview", map[string]any{"invite": defaults.invite()}); preview.Paired || !preview.Read || !preview.Update {
		t.Fatalf("new invite preview did not show the defaults: %+v", preview)
	}
	if pair := submit("/api/pair", map[string]any{"invite": defaults.invite(), "id": defaults.id}); !pair.Paired || !pair.Read || !pair.Update {
		t.Fatalf("new peer did not inherit defaults: %+v", pair)
	}
	args := map[string]any{"invite": optOut.invite(), "id": optOut.id, "read": false, "update": false}
	if pair := submit("/api/pair", args); pair.Read || pair.Update {
		t.Fatalf("new peer did not preserve opt-outs: %+v", pair)
	}
	args["read"], args["update"] = true, true
	if pair := submit("/api/pair", args); pair.Read || pair.Update {
		t.Fatalf("approving a saved invite reset its permissions: %+v", pair)
	}
}
