package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
)

func TestPeerUpdateBatchSnapshotsOnlineAndSkipsBusy(t *testing.T) {
	controller := fixtureDevice(t, "", relayConfig{})
	a := &api{store: controller.store, links: controller.links, jobs: controller.jobs}
	const version = "v12.3.4"
	type target struct {
		state    string
		platform string
	}
	var targets = []target{
		{"current", "CrocGUI-windows-amd64"},
		{"current", "CrocGUI-linux-arm64"},
		{"busy", "CrocGUI-darwin-arm64"},
		{"permission-denied", "CrocGUI-linux-amd64"},
		{"offline", "CrocGUI-linux-amd64"},
		{"updated", ""},
	}
	expected := make(map[string]string)
	var disconnected string
	for _, target := range targets {
		peer := fixtureDevice(t, "", relayConfig{})
		pairStores(t, controller.store, peer.store, false)
		pairStores(t, peer.store, controller.store, false)
		var upgraded atomic.Bool
		peer.links.rpc = func(_ *session, method string, _ json.RawMessage) (any, error) {
			switch method {
			case "update-info":
				installed := version
				if target.state == "updated" && !upgraded.Load() {
					installed = "v0.2.6"
				}
				return remoteUpdateInfo{Installed: installed, Platform: target.platform,
					Allowed: target.state != "permission-denied", Busy: target.state == "busy"}, nil
			case "update-install":
				if target.state == "updated" {
					upgraded.Store(true)
					return updateView{Latest: version, Available: true}, nil
				}
			}
			return nil, errors.New("unexpected request")
		}
		connectFixtureDirect(t, controller, peer)
		expected[peer.store.id] = target.state
		if target.state == "offline" {
			disconnected = peer.store.id
		}
	}
	neverOnline := fixtureDevice(t, "", relayConfig{})
	pairStores(t, controller.store, neverOnline.store, false)
	peers := a.batchTargets(false)
	if len(peers) != len(targets) || slices.ContainsFunc(peers, func(row peerUpdateRow) bool { return row.ID == neverOnline.store.id }) {
		t.Fatalf("unexpected update target snapshot: %+v", peers)
	}
	controller.links.drop(disconnected)
	a.batch = &peerUpdateBatch{Running: true, Peers: peers}
	a.peerUpdates.Lock()
	requests := 0
	a.runPeerUpdateBatch(func(context.Context, string) (githubRelease, error) {
		requests++
		return githubRelease{Tag: version}, nil
	})
	batch := a.batchView()
	if requests != 1 || batch.Running {
		t.Fatalf("batch checked GitHub %d times, running=%v", requests, batch.Running)
	}
	for _, target := range batch.Peers {
		if target.State != expected[target.ID] {
			t.Fatalf("unexpected update result: %+v, wanted %s", target, expected[target.ID])
		}
	}
	retry := a.batchTargets(true)
	if len(retry) != 3 || slices.ContainsFunc(retry, func(row peerUpdateRow) bool {
		return expected[row.ID] == "current" || expected[row.ID] == "updated"
	}) {
		t.Fatalf("retry included the wrong devices: %+v", retry)
	}
}
