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

var errRemoteUpdateDenied = errors.New("the receiving device has not granted remote update access")

type remoteUpdateInfo struct {
	Installed string `json:"installed"`
	Allowed   bool   `json:"allowed"`
}

func (a *api) handlePeerRPC(s *session, method string, body json.RawMessage) (any, error) {
	if method != "update-info" && method != "update-install" {
		return a.jobs.handleRPC(s, method, body)
	}
	p, paired := a.store.snapshot().Peers[s.peer]
	if !paired {
		return nil, errors.New("device is no longer paired")
	}
	if string(body) != "null" {
		return nil, errors.New("invalid remote update request")
	}
	if method == "update-info" {
		return remoteUpdateInfo{Installed: releaseinfo.Version, Allowed: p.Update}, nil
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
	ctx, cancel := context.WithTimeout(r.Context(), remoteUpdateTimeout+10*time.Second)
	defer cancel()
	var result updateView
	err := a.links.call(ctx, r.PathValue("id"), "update-install", nil, &result)
	reply(w, result, err)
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
	spec, worker, err := stageUpdate(ctx, a.jobs, asset, token)
	if err != nil {
		return view, err
	}
	if err := a.jobs.startUpdateWorker(worker, requestedBy); err != nil {
		_ = os.RemoveAll(spec.Staging)
		_ = os.RemoveAll(filepath.Dir(worker))
		return view, err
	}
	return view, nil
}
