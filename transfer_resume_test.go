package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRetainedReceiveSurvivesRestartAndProtectsActiveFolders(t *testing.T) {
	d := fixtureDevice(t, "local croc fixture", relayConfig{})
	peer := testStore(t)
	pairStores(t, d.store, peer, false)
	dest := d.store.snapshot().ReceiveDir
	if err := os.MkdirAll(dest, 0700); err != nil {
		t.Fatal(err)
	}
	family := randomID()
	req := offer{Resume: &transferResume{ID: family, Snapshot: randomID() + randomID()}}
	saved, _, err := d.jobs.claimReceive(&job{jobView: jobView{Peer: peer.id}}, req, dest)
	if err != nil {
		t.Fatal(err)
	}
	partial := filepath.Join(saved.Directory, "inbox", "file.bin")
	if err := os.WriteFile(partial, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if n, err := d.jobs.cleanRetained(time.Now(), true); err != nil || n != 0 {
		t.Fatalf("cleanup removed an active receive: %d %v", n, err)
	}
	d.jobs.releaseReceive(saved, false)

	m := newJobs(t.Context(), d.store, d.jobs.binary, d.jobs.work)
	t.Cleanup(m.close)
	reused, existing, err := m.claimReceive(&job{jobView: jobView{Peer: peer.id}}, req, dest)
	if err != nil || !existing || reused.Directory != saved.Directory {
		t.Fatalf("resume reused=%t: %v", existing, err)
	}
	verifyFile(t, partial, []byte("partial"))
	m.releaseReceive(reused, false)
	if n, err := m.cleanRetained(time.Now().Add(savedPartialLifetime-time.Hour), false); err != nil || n != 0 {
		t.Fatalf("partial expired before seven days: %d %v", n, err)
	}
	if n, err := m.cleanRetained(time.Now().Add(savedPartialLifetime+time.Hour), false); err != nil || n != 1 {
		t.Fatalf("partial survived expiry: %d %v", n, err)
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("partial still on disk: %v", err)
	}
}

func TestRetryRestoresSavedSourceAndFamily(t *testing.T) {
	d := fixtureDevice(t, "local croc fixture", relayConfig{})
	peer := testStore(t)
	pairStores(t, d.store, peer, true)
	src := filepath.Join(t.TempDir(), "snapshot.txt")
	if err := os.WriteFile(src, []byte("saved source"), 0600); err != nil {
		t.Fatal(err)
	}
	ref := fileReference(t, src)
	plan, err := d.jobs.tree.plan(t.Context(), []fileRef{ref})
	if err != nil {
		t.Fatal(err)
	}
	d.jobs.mu.Lock()
	j, err := d.jobs.newLocked(peer.id, "serve", "snapshot", "preparing")
	if err != nil {
		d.jobs.mu.Unlock()
		t.Fatal(err)
	}
	j.resumeID, j.remoteID, j.plan, j.refs = randomID(), randomID(), plan, []fileRef{ref}
	err = d.jobs.persistJobLocked(j)
	d.jobs.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	m := newJobs(t.Context(), d.store, d.jobs.binary, d.jobs.work)
	t.Cleanup(m.close)
	restored, err := m.previousFetchLocked(peer.id, j.resumeID, []fileRef{ref})
	if err != nil || restored == nil || !plan.sameSnapshot(restored) {
		t.Fatalf("receive retry lost its source snapshot: %v", err)
	}
}

func TestPackagedRetryUsesSavedPartialAndVerifiesIt(t *testing.T) {
	binary := integrationCroc(t)
	for _, corrupt := range []bool{false, true} {
		name := "same content"
		if corrupt {
			name = "corrupt retained chunk"
		}
		t.Run(name, func(t *testing.T) {
			a, b := fixtureDevice(t, binary, relayConfig{}), fixtureDevice(t, binary, relayConfig{})
			pairStores(t, a.store, b.store, false)
			pairStores(t, b.store, a.store, false)
			connectFixtureDirect(t, a, b)
			content := randomBytes(2 << 20)
			source := filepath.Join(t.TempDir(), "sample.bin")
			if err := os.WriteFile(source, content, 0600); err != nil {
				t.Fatal(err)
			}
			ref := fileReference(t, source)
			plan, err := a.jobs.tree.plan(t.Context(), []fileRef{ref})
			if err != nil {
				t.Fatal(err)
			}
			id := randomID()
			partial := make([]byte, len(content))
			copy(partial, content[:768<<10])
			if corrupt {
				partial[511] ^= 0xFF
			}
			stageFixtureBytes(t, b, a.store.id, (&job{resumeID: id, plan: plan}).resumeOffer(), partial)

			a.jobs.mu.Lock()
			original, err := a.jobs.newLocked(b.store.id, "send", "sample.bin", "preparing")
			if err == nil {
				original.resumeID, original.refs, original.plan, original.Bytes = id, []fileRef{ref}, plan, plan.Bytes
				a.jobs.cancelLocked(original)
			}
			a.jobs.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			retry, err := a.jobs.retry(original.ID)
			if err != nil {
				t.Fatal(err)
			}
			done := waitForJob(t, a.jobs, retry.ID, "complete")
			expected := int64(768 << 10)
			if corrupt {
				// Croc finds the mismatch and downloads the whole file again.
				expected = 0
			}
			if done.Resumed != expected {
				t.Fatalf("sender reports %d reused bytes, expected %d", done.Resumed, expected)
			}
			verifyPublishedResume(t, b, content)
		})
	}
}

func stageFixtureBytes(t *testing.T, receiver testDevice, peer string, snapshot *transferResume, data []byte) {
	t.Helper()
	dest := receiver.store.snapshot().ReceiveDir
	if err := os.MkdirAll(dest, 0700); err != nil {
		t.Fatal(err)
	}
	saved, _, err := receiver.jobs.claimReceive(&job{jobView: jobView{Peer: peer}}, offer{Resume: snapshot}, dest)
	if err != nil {
		t.Fatal(err)
	}
	defer receiver.jobs.releaseReceive(saved, false)
	payload := filepath.Join(saved.Directory, "inbox", "payload")
	if err := os.Mkdir(payload, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(payload, "sample.bin"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func verifyPublishedResume(t *testing.T, receiver testDevice, content []byte) {
	t.Helper()
	count := 0
	for _, received := range receiver.jobs.views() {
		if (received.Kind == "receive" || received.Kind == "fetch") && received.State == "complete" {
			verifyFile(t, filepath.Join(received.Destination, "sample.bin"), content)
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected one published receive, got %d", count)
	}
}

func restartFixtureJobs(t *testing.T, device testDevice) testDevice {
	t.Helper()
	old := device.jobs
	old.close()
	next := newJobs(t.Context(), device.store, old.binary, old.work)
	next.worker, next.links = old.worker, device.links
	device.links.rpc = next.handleRPC
	device.jobs = next
	t.Cleanup(next.close)
	return device
}

func TestPackagedFetchAndCopyRetryAfterRestart(t *testing.T) {
	binary := integrationCroc(t)
	for _, scenario := range []struct {
		name, kind string
		via        route
	}{
		{"fetch", "fetch", directRoute},
		{"copy via relay", "copy", relayRoute},
		{"copy with destination hosting", "copy", directRoute},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			kind := scenario.kind
			cfg := relayConfig{}
			if scenario.via == relayRoute {
				cfg = testStockRelay(t)
			}
			source := fixtureDevice(t, binary, cfg)
			destination := fixtureDevice(t, binary, cfg)
			controller := destination
			if kind == "copy" {
				controller = fixtureDevice(t, binary, cfg)
				pairStores(t, controller.store, destination.store, false)
			}
			pairStores(t, source.store, destination.store, kind == "fetch")
			pairStores(t, destination.store, source.store, false)
			if kind == "copy" {
				pairStores(t, source.store, controller.store, true)
				pairStores(t, controller.store, source.store, false)
			}
			content := randomBytes(2 << 20)
			filename := filepath.Join(t.TempDir(), "sample.bin")
			if err := os.WriteFile(filename, content, 0600); err != nil {
				t.Fatal(err)
			}
			refs := []fileRef{fileReference(t, filename)}
			plan, err := source.jobs.tree.plan(t.Context(), refs)
			if err != nil {
				t.Fatal(err)
			}
			family, oldCopyID := randomID(), randomID()
			sourceKind := "serve"
			if kind == "copy" {
				sourceKind = "send"
			}
			source.jobs.mu.Lock()
			previous, err := source.jobs.newLocked(destination.store.id, sourceKind, "sample.bin", "preparing")
			if err == nil {
				previous.plan, previous.refs, previous.resumeID, previous.Bytes = plan, refs, family, plan.Bytes
				if kind == "copy" {
					previous.requestedBy, previous.copyID = controller.store.id, oldCopyID
				}
				source.jobs.cancelLocked(previous)
			}
			source.jobs.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			const reused = 768 << 10
			data := make([]byte, len(content))
			copy(data, content[:reused])
			stageFixtureBytes(t, destination, source.store.id, previous.resumeOffer(), data)

			controller.jobs.mu.Lock()
			original, err := controller.jobs.newLocked(source.store.id, kind, "sample.bin", "waiting")
			if err == nil {
				original.refs, original.resumeID = refs, family
				if kind == "copy" {
					original.Target, original.remoteID, original.copyAccepted, original.Retry = destination.store.id, oldCopyID, true, true
				}
				controller.jobs.cancelLocked(original)
			}
			controller.jobs.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}

			source = restartFixtureJobs(t, source)
			destination = restartFixtureJobs(t, destination)
			if kind == "fetch" {
				controller = destination
				connectFixtureDirect(t, controller, source)
			} else {
				controller = restartFixtureJobs(t, controller)
				connectFixtureDirect(t, controller, source)
				if scenario.via == directRoute {
					connectFixtureOneWay(t, source, destination, false)
				} else {
					for _, device := range []testDevice{source, destination} {
						device.links.updateRelayWorkers(device.store.snapshot())
					}
					waitForRoute(t, source, destination.store.id, relayRoute)
				}
			}
			retry, err := controller.jobs.retry(original.ID)
			if err != nil {
				t.Fatal(err)
			}
			done := waitForJob(t, controller.jobs, retry.ID, "complete")
			if done.Route != scenario.via || kind == "copy" && scenario.via == directRoute &&
				(done.PayloadTransport != "direct-tcp" || done.FellBack || len(done.SourceAdapters) == 0 || len(done.DestinationAdapters) == 0) {
				t.Fatalf("unexpected payload path: %+v", done.transferPath)
			}
			if done.Resumed != reused {
				t.Fatalf("%s reports %d reused bytes", kind, done.Resumed)
			}
			verifyPublishedResume(t, destination, content)
			if kind == "copy" {
				if _, err := os.Stat(controller.store.snapshot().ReceiveDir); !os.IsNotExist(err) {
					t.Fatalf("copy wrote to the controller receive folder: %v", err)
				}
			}
		})
	}
}
