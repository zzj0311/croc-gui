package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

var errUpdateRestartUnknown = errors.New("lost contact while the update installer was starting")

type peerUpdateRow struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	State     string `json:"state"`
	Installed string `json:"installed,omitempty"`
	Platform  string `json:"platform,omitempty"`
	Version   string `json:"version,omitempty"`
	Message   string `json:"message,omitempty"`
}

type peerUpdateBatch struct {
	Running bool            `json:"running"`
	Peers   []peerUpdateRow `json:"peers"`
}

func (a *api) batchView() *peerUpdateBatch {
	a.batchMu.Lock()
	defer a.batchMu.Unlock()
	if a.batch == nil {
		return nil
	}
	return &peerUpdateBatch{Running: a.batch.Running, Peers: slices.Clone(a.batch.Peers)}
}

func (a *api) startPeerUpdateBatch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Retry bool `json:"retry"`
	}
	if !decode(w, r, &req) {
		return
	}
	if !a.peerUpdates.TryLock() {
		reply(w, nil, errors.New("another peer update is already in progress"))
		return
	}
	peers := a.batchTargets(req.Retry)
	if len(peers) == 0 {
		a.peerUpdates.Unlock()
		reply(w, nil, errors.New("there are no peers to update"))
		return
	}
	a.jobs.mu.Lock()
	if a.jobs.closing || a.jobs.ctx.Err() != nil {
		a.jobs.mu.Unlock()
		a.peerUpdates.Unlock()
		reply(w, nil, errors.New("Croc GUI is already closing"))
		return
	}
	a.batchMu.Lock()
	a.batch = &peerUpdateBatch{Running: true, Peers: peers}
	a.batchMu.Unlock()
	a.jobs.workerLocked(func() { a.runPeerUpdateBatch(latestRelease) })
	a.jobs.mu.Unlock()
	reply(w, a.batchView(), nil)
}

func (a *api) batchTargets(retry bool) []peerUpdateRow {
	if retry {
		var peers []peerUpdateRow
		if last := a.batchView(); last != nil {
			for _, row := range last.Peers {
				if row.State != "updated" && row.State != "current" {
					peers = append(peers, peerUpdateRow{ID: row.ID, Name: row.Name, State: "queued"})
				}
			}
		}
		return peers
	}
	var peers []peerUpdateRow
	for id, peer := range a.store.snapshot().Peers {
		if a.links.current(id, "") != nil {
			peers = append(peers, peerUpdateRow{ID: id, Name: peer.Name, State: "queued"})
		}
	}
	slices.SortFunc(peers, func(a, b peerUpdateRow) int {
		if order := strings.Compare(a.Name, b.Name); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
	return peers
}

func (a *api) runPeerUpdateBatch(latest func(context.Context, string) (githubRelease, error)) {
	defer a.peerUpdates.Unlock()
	defer func() {
		a.batchMu.Lock()
		a.batch.Running = false
		a.batchMu.Unlock()
	}()
	ctx := a.jobs.ctx
	token := a.store.snapshot().GitHubToken
	lookup, cancel := context.WithTimeout(ctx, 20*time.Second)
	release, lookupErr := latest(lookup, token)
	cancel()
	packages := make(map[string]peerUpdatePackage)
	resolve := func(ctx context.Context, info remoteUpdateInfo) (updateView, peerUpdatePackage, error) {
		if saved, ok := packages[info.Platform]; ok && newerRelease(info.Installed, saved.version) {
			return updateView{Installed: info.Installed, Latest: saved.version, Available: true, Cached: true}, saved, nil
		}
		view, pkg, err := a.cachedPeerRelease(ctx, info, "", token, release, lookupErr)
		if err == nil && view.Available {
			packages[info.Platform] = pkg
		}
		return view, pkg, err
	}
	for index, row := range a.batchView().Peers {
		if ctx.Err() != nil {
			return
		}
		report := func(state string, info remoteUpdateInfo, version string) {
			row.State, row.Installed, row.Platform = state, info.Installed, info.Platform
			row.Version = version
			a.recordPeerUpdate(index, row)
		}
		update, stop := context.WithTimeout(ctx, peerPackageTimeout)
		view, err := a.updatePeer(update, row.ID, resolve, report)
		stop()
		if view.Latest != "" {
			row.Version = view.Latest
		}
		if view.Installed != "" {
			row.Installed = view.Installed
		}
		switch {
		case err != nil && !errors.Is(err, errUpdateRestartUnknown):
			row.State, row.Message = a.peerUpdateFailure(row.ID, err)
		case !view.Available:
			row.State = "current"
		default:
			row.State = "restarting"
			a.recordPeerUpdate(index, row)
			row.State = "restart-unconfirmed"
			if info, ok := a.waitPeerUpdate(ctx, row.ID, view.Latest); ok {
				row.State, row.Installed = "updated", info.Installed
			}
		}
		a.recordPeerUpdate(index, row)
	}
}

func (a *api) recordPeerUpdate(index int, row peerUpdateRow) {
	a.batchMu.Lock()
	a.batch.Peers[index] = row
	a.batchMu.Unlock()
}

func (a *api) peerUpdateFailure(peer string, err error) (string, string) {
	switch {
	case err.Error() == errRemoteUpdateDenied.Error(), err.Error() == "device is no longer paired":
		return "permission-denied", ""
	case err.Error() == errUpdateTransfersActive.Error(), err.Error() == "an update is already being prepared":
		return "busy", ""
	case a.links.current(peer, "") == nil:
		return "offline", ""
	default:
		return "failed", err.Error()
	}
}

func (a *api) waitPeerUpdate(ctx context.Context, peer, version string) (remoteUpdateInfo, bool) {
	if _, ok := stableVersion(version); !ok {
		return remoteUpdateInfo{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if info, err := a.probePeerUpdate(ctx, peer); err == nil &&
			(info.Installed == version || newerRelease(version, info.Installed)) {
			return info, true
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return remoteUpdateInfo{}, false
}
