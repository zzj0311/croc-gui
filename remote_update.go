package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"crocgui/internal/releaseinfo"
)

const remoteUpdateTimeout = 3*time.Minute + 25*time.Second
const peerPackageTimeout = 15 * time.Minute

var errRemoteUpdateDenied = errors.New("the receiving device has not granted remote update access")

type remoteUpdateInfo struct {
	Installed string `json:"installed"`
	Allowed   bool   `json:"allowed"`
	Platform  string `json:"platform,omitempty"`
}

func (a *api) handlePeerRPC(s *session, method string, body json.RawMessage) (any, error) {
	if method == "lan-endpoints" {
		return a.links.peerEndpoints(s)
	}
	if a.pairing != nil && (method == "pair-card" || method == "pair-introduce") {
		return a.pairing.handleIntroduction(s.peer, method, body)
	}
	if method != "update-info" && method != "update-install" && method != "update-install-cached" {
		return a.jobs.handleRPC(s, method, body)
	}
	p, paired := a.store.snapshot().Peers[s.peer]
	if !paired {
		return nil, errors.New("device is no longer paired")
	}
	if method == "update-install-cached" {
		if !p.Update {
			return nil, errRemoteUpdateDenied
		}
		var id string
		if err := json.Unmarshal(body, &id); err != nil || !validHex(id, 32) {
			return nil, errors.New("invalid delivered update ID")
		}
		return a.installDeliveredUpdate(s.peer, id)
	}
	if string(body) != "null" {
		return nil, errors.New("invalid remote update request")
	}
	if method == "update-info" {
		return remoteUpdateInfo{Installed: releaseinfo.Version, Allowed: p.Update, Platform: packageLabel()}, nil
	}
	if !p.Update {
		return nil, errRemoteUpdateDenied
	}
	ctx, cancel := context.WithTimeout(a.jobs.ctx, remoteUpdateTimeout)
	defer cancel()
	view, err := a.prepareRelease(ctx, "", s.peer)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			return nil, errors.New("the receiving device could not write its update files")
		}
		return nil, err
	}
	if view.Available {
		return afterRPCReply{body: view, done: a.quit}, nil
	}
	return view, nil
}

func (a *api) peerUpdateInfo(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	var result remoteUpdateInfo
	err := a.links.call(ctx, r.PathValue("id"), "update-info", nil, &result)
	if err == peerError("unsupported peer operation") {
		err = errors.New("update Croc GUI on that device locally before using remote updates")
	}
	reply(w, result, err)
}

func (a *api) requestPeerUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
	}
	if r.ContentLength != 0 && !decode(w, r, &req) {
		return
	}
	if req.Version != "" {
		if _, ok := stableVersion(req.Version); !ok {
			reply(w, nil, errors.New("invalid update version"))
			return
		}
	}
	if !a.peerUpdates.TryLock() {
		reply(w, nil, errors.New("another peer update is already in progress"))
		return
	}
	defer a.peerUpdates.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), peerPackageTimeout)
	defer cancel()
	peer := r.PathValue("id")
	var info remoteUpdateInfo
	probe, stop := context.WithTimeout(ctx, 8*time.Second)
	err := a.links.call(probe, peer, "update-info", nil, &info)
	stop()
	if err != nil {
		reply(w, nil, err)
		return
	}
	if !info.Allowed {
		reply(w, nil, errRemoteUpdateDenied)
		return
	}
	if info.Platform == "" {
		var result updateView
		legacy, stop := context.WithTimeout(ctx, remoteUpdateTimeout+10*time.Second)
		err := a.links.call(legacy, peer, "update-install", nil, &result)
		stop()
		reply(w, result, err)
		return
	}
	view, pkg, err := a.cachedPeerUpdate(ctx, info, req.Version)
	if errors.Is(err, errUpdateSelectionChanged) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error(), "latest": view.Latest})
		return
	}
	if err == nil && view.Available {
		var id string
		id, err = a.jobs.deliverUpdate(ctx, peer, pkg)
		if err == nil {
			install, stop := context.WithTimeout(ctx, 45*time.Second)
			err = a.links.call(install, peer, "update-install-cached", id, nil)
			stop()
		}
	}
	reply(w, view, err)
}

func (m *jobs) deliverUpdate(ctx context.Context, peer string, pkg peerUpdatePackage) (string, error) {
	m.mu.Lock()
	j, err := m.newLocked(peer, "send", "Croc GUI "+pkg.version+" update", "connecting")
	if err != nil {
		m.mu.Unlock()
		return "", err
	}
	j.updatePackage, j.Bytes, j.sendDone = &pkg, pkg.archive.Size, make(chan struct{})
	stop := context.AfterFunc(ctx, j.cancel)
	defer stop()
	m.startSenderLocked(j)
	m.mu.Unlock()
	<-j.sendDone
	m.mu.Lock()
	defer m.mu.Unlock()
	switch j.State {
	case "complete":
		return j.ID, nil
	case "cancelled":
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", errors.New("update delivery was cancelled")
	default:
		return "", errors.New(j.Message)
	}
}

func (a *api) installDeliveredUpdate(peer, id string) (any, error) {
	select {
	case a.update <- struct{}{}:
		defer func() { <-a.update }()
	default:
		return nil, errors.New("an update is already being prepared")
	}
	a.jobs.mu.Lock()
	j := a.jobs.remote[remoteKey{peer, id}]
	err := a.jobs.updateReadyLocked()
	if err == nil && (j == nil || j.updatePackage == nil || j.Kind != "receive" || j.State != "complete") {
		err = errors.New("the verified update transfer is not complete")
	}
	a.jobs.mu.Unlock()
	if err != nil {
		return nil, err
	}
	version := j.updatePackage.version
	if !newerRelease(releaseinfo.Version, version) {
		return nil, errors.New("the delivered release is not newer than the installed version")
	}
	source := filepath.Join(j.Destination, packageLabel()+".zip")
	err = a.startReleaseInstaller(peer, func(dest string) error {
		archive := j.updatePackage.archive
		if err := archive.verifyFile(source); err != nil {
			return err
		}
		input, err := os.Open(source)
		if err != nil {
			return err
		}
		defer input.Close()
		if err := writeNewUpdateFile(dest, input, 0600, archive.Size); err != nil {
			return err
		}
		return archive.verifyFile(dest)
	})
	if err != nil {
		return nil, err
	}
	_ = os.RemoveAll(j.dir)
	return afterRPCReply{body: updateView{Installed: releaseinfo.Version, Latest: version, Available: true}, done: a.quit}, nil
}

func (a *api) prepareRelease(ctx context.Context, expected, requestedBy string) (updateView, error) {
	select {
	case a.update <- struct{}{}:
		defer func() { <-a.update }()
	default:
		return updateView{}, errors.New("an update is already being prepared")
	}
	a.jobs.mu.Lock()
	err := a.jobs.updateReadyLocked()
	a.jobs.mu.Unlock()
	if err != nil {
		return updateView{}, err
	}
	token := a.store.snapshot().GitHubToken
	view, asset, err := latestUpdate(ctx, token)
	if err != nil {
		return view, err
	}
	if expected != "" && (!view.Available || view.Latest != expected) {
		return view, errors.New("check for the latest update again")
	}
	if !view.Available {
		return view, nil
	}
	err = a.startReleaseInstaller(requestedBy, func(archive string) error {
		return downloadReleaseArchive(ctx, a.store.dir, view.Latest, asset, token, archive)
	})
	return view, err
}

func (a *api) startReleaseInstaller(requestedBy string, prepareArchive func(string) error) error {
	spec, worker, err := stageUpdate(a.jobs, prepareArchive)
	if err != nil {
		return err
	}
	if err := a.jobs.startUpdateWorker(worker, requestedBy); err != nil {
		_ = os.RemoveAll(spec.Staging)
		_ = os.RemoveAll(filepath.Dir(worker))
		return err
	}
	return nil
}
