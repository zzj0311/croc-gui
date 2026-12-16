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
	Busy      bool   `json:"busy,omitempty"`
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
		a.jobs.mu.Lock()
		busy := p.Update && a.jobs.updateReadyLocked() != nil
		a.jobs.mu.Unlock()
		return remoteUpdateInfo{Installed: releaseinfo.Version, Allowed: p.Update, Platform: packageLabel(), Busy: busy}, nil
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
	view, err := a.updatePeer(ctx, r.PathValue("id"), func(ctx context.Context, info remoteUpdateInfo) (updateView, peerUpdatePackage, error) {
		return a.cachedPeerUpdate(ctx, info, req.Version)
	}, nil)
	if errors.Is(err, errUpdateSelectionChanged) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error(), "latest": view.Latest})
		return
	}
	reply(w, view, err)
}

type peerUpdateResolver func(context.Context, remoteUpdateInfo) (updateView, peerUpdatePackage, error)

func (a *api) probePeerUpdate(ctx context.Context, peer string) (remoteUpdateInfo, error) {
	probe, stop := context.WithTimeout(ctx, 8*time.Second)
	defer stop()
	var info remoteUpdateInfo
	err := a.links.call(probe, peer, "update-info", nil, &info)
	return info, err
}

func (a *api) updatePeer(ctx context.Context, peer string, resolve peerUpdateResolver, report func(string, remoteUpdateInfo, string)) (updateView, error) {
	info, err := a.probePeerUpdate(ctx, peer)
	if err != nil {
		return updateView{}, err
	}
	switch {
	case !info.Allowed:
		return updateView{}, errRemoteUpdateDenied
	case info.Busy:
		return updateView{}, errUpdateTransfersActive
	}
	if info.Platform == "" {
		var result updateView
		if report != nil {
			report("installing", info, "")
		}
		legacy, stop := context.WithTimeout(ctx, remoteUpdateTimeout+10*time.Second)
		defer stop()
		err := a.links.call(legacy, peer, "update-install", nil, &result)
		return result, err
	}
	if report != nil {
		report("preparing", info, "")
	}
	view, pkg, err := resolve(ctx, info)
	if err != nil || !view.Available {
		return view, err
	}
	if pkg.release != nil {
		defer pkg.release()
	}
	// A busy target or a revoked grant can change while GitHub is downloading.
	platform := info.Platform
	info, err = a.probePeerUpdate(ctx, peer)
	if err != nil {
		return view, err
	}
	switch {
	case !info.Allowed:
		return view, errRemoteUpdateDenied
	case info.Busy:
		return view, errUpdateTransfersActive
	case info.Platform != platform:
		return view, errors.New("the device's update platform changed")
	}
	if _, ok := stableVersion(info.Installed); !ok {
		return view, errors.New("the device did not report a stable installed version")
	}
	if !newerRelease(info.Installed, view.Latest) {
		view.Installed, view.Available = info.Installed, false
		return view, nil
	}
	if report != nil {
		report("sending", info, view.Latest)
	}
	id, err := a.jobs.deliverUpdate(ctx, peer, pkg)
	if err != nil {
		return view, err
	}
	if report != nil {
		report("installing", info, view.Latest)
	}
	install, stop := context.WithTimeout(ctx, 45*time.Second)
	defer stop()
	err = a.links.call(install, peer, "update-install-cached", id, nil)
	if err != nil && report != nil && !errors.As(err, new(peerError)) {
		// The restart may have closed control after the installer committed.
		return view, errUpdateRestartUnknown
	}
	return view, err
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
