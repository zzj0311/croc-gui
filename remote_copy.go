package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"time"
)

type copyRequest struct {
	ID      string    `json:"id"`
	Target  string    `json:"target"`
	Refs    []fileRef `json:"refs,omitempty"`
	RetryOf string    `json:"retryOf,omitempty"`
	SaveID  string    `json:"saveId,omitempty"`
}

type copyProgress struct {
	transferPath
	BytesPerSecond float64 `json:"bytesPerSecond,omitempty"`
	State          string  `json:"state"`
	Route          route   `json:"route,omitempty"`
	Percent        int     `json:"percent"`
	Bytes          int64   `json:"bytes"`
	Transferred    *int64  `json:"transferred,omitempty"`
	Resumed        int64   `json:"resumed,omitempty"`
	Message        string  `json:"message,omitempty"`
	Accepted       bool    `json:"accepted"`
	Settled        bool    `json:"settled"`
	Retry          bool    `json:"retry"`
}

type copyRecord struct {
	job       *job
	cancelled time.Time
}

var errCopyRead = errors.New("the source has not granted this device full read access")

func (m *jobs) handleCopyRPC(controller, method string, body json.RawMessage) (any, error) {
	switch method {
	case "copy-targets":
		var candidates []string
		if err := json.Unmarshal(body, &candidates); err != nil {
			return nil, errors.New("invalid copy destinations")
		}
		peers := m.store.snapshot().Peers
		if !peers[controller].Read {
			return nil, errCopyRead
		}
		targets := make(map[string]string, len(candidates))
		for _, id := range candidates {
			switch {
			case !validHex(id, 64) || id == controller || id == m.store.id || peers[id].ID == "":
				targets[id] = "unpaired"
			case m.links.current(id, "") == nil:
				targets[id] = "offline"
			default:
				targets[id] = "ready"
			}
		}
		return targets, nil
	case "copy-start":
		var req copyRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errors.New("invalid copy request")
		}
		return m.serveCopy(controller, req)
	default:
		var id string
		if err := json.Unmarshal(body, &id); err != nil || !validHex(id, 32) {
			return nil, errors.New("invalid copy ID")
		}
		return m.copyStatus(controller, id, method == "copy-cancel")
	}
}

func (m *jobs) serveCopy(controller string, req copyRequest) (copyProgress, error) {
	if !validHex(req.ID, 32) || !validHex(req.Target, 64) || req.Target == controller || req.Target == m.store.id ||
		req.SaveID != "" && !validHex(req.SaveID, 32) {
		return copyProgress{}, errors.New("choose a different paired destination")
	}
	if req.RetryOf != "" {
		if !validHex(req.RetryOf, 32) || req.RetryOf == req.ID || len(req.Refs) != 0 {
			return copyProgress{}, errors.New("invalid copy retry")
		}
	} else if err := validateRefs(req.Refs); err != nil {
		return copyProgress{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	peers := m.store.snapshot().Peers
	if _, ok := peers[controller]; !ok {
		return copyProgress{}, errors.New("device is no longer paired")
	}
	key := remoteKey{controller, req.ID}
	if record, ok := m.copies[key]; ok {
		if j := record.job; j != nil && (j.Peer != req.Target || j.copyRetryFrom != req.RetryOf ||
			j.saveKey != "" && req.SaveID != "" && j.saveKey != req.SaveID ||
			(req.RetryOf == "" && !reflect.DeepEqual(j.refs, req.Refs))) {
			return copyProgress{}, errors.New("copy ID is already in use")
		}
		return progressForCopy(record.job), nil
	}
	if !peers[controller].Read {
		return copyProgress{}, errCopyRead
	}
	if _, paired := peers[req.Target]; !paired {
		return copyProgress{}, errors.New("the destination is not paired with the source")
	}
	if m.links.current(req.Target, "") == nil {
		return copyProgress{}, errors.New("the source cannot reach the destination")
	}

	var prior *job
	refs := req.Refs
	if req.RetryOf != "" {
		prior = m.copies[remoteKey{controller, req.RetryOf}].job
		if prior == nil || prior.Peer != req.Target || !progressForCopy(prior).Retry {
			return copyProgress{}, errors.New("this copy is unavailable for retry")
		}
		refs = prior.refs
	}
	first := refs[0].Path
	j, err := m.newLocked(req.Target, "send", selectionName(first[len(first)-1], len(refs)), "preparing")
	if err != nil {
		return copyProgress{}, err
	}
	j.refs, j.requestedBy, j.copyRetryFrom = refs, controller, req.RetryOf
	j.copyID = req.ID
	j.saveKey = req.SaveID
	if prior != nil {
		j.plan, j.Bytes, j.resumeID = prior.plan, prior.Bytes, prior.continuation()
	}
	m.copies[key] = copyRecord{job: j}
	m.startSenderLocked(j)
	return progressForCopy(j), nil
}

func (m *jobs) copyStatus(controller, id string, cancel bool) (copyProgress, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	peer, paired := m.store.snapshot().Peers[controller]
	if !paired {
		return copyProgress{}, errors.New("device is no longer paired")
	}
	key := remoteKey{controller, id}
	record, exists := m.copies[key]
	if !exists {
		if !cancel {
			return copyProgress{}, errors.New("the source no longer has this copy's status")
		}
		if !peer.Read {
			return copyProgress{}, errCopyRead
		}
		// Prevent a start racing an unacknowledged cancellation from creating a job.
		m.copies[key] = copyRecord{cancelled: time.Now()}
	}
	if j := record.job; cancel && j != nil && !terminal(j.State) {
		m.cancelLocked(j)
		go m.notify(j.Peer, "cancel", j.ID)
	}
	return progressForCopy(record.job), nil
}

func progressForCopy(j *job) copyProgress {
	if j == nil {
		return copyProgress{State: "cancelled", Percent: -1, Retry: true, Settled: true}
	}
	retry := (j.State == "failed" || j.State == "cancelled") && !j.running && j.Message != errSourceChanged.Error()
	return copyProgress{
		transferPath: j.transferPath, BytesPerSecond: j.liveRate(time.Now()),
		State: j.State, Route: j.Route, Percent: j.Percent, Bytes: j.Bytes, Message: j.Message,
		Transferred: j.Transferred, Resumed: j.Resumed,
		Accepted: true, Settled: terminal(j.State) && !j.running, Retry: retry,
	}
}

func (m *jobs) copy(source string, req copyRequest) (jobView, error) {
	if !validHex(req.ID, 32) || !validHex(req.Target, 64) || req.Target == source || req.Target == m.store.id || req.RetryOf != "" {
		return jobView{}, errors.New("choose a paired destination")
	}
	if err := validateRefs(req.Refs); err != nil {
		return jobView{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.items {
		if j.Kind == "copy" && j.remoteID == req.ID {
			if j.Peer != source || j.Target != req.Target || !reflect.DeepEqual(j.refs, req.Refs) {
				return jobView{}, errors.New("copy ID is already in use")
			}
			return j.jobView, nil
		}
	}
	return m.startCopyLocked(source, req, "", "")
}

func (m *jobs) retryCopyLocked(old *job) (jobView, error) {
	req := copyRequest{ID: randomID(), Target: old.Target, Refs: old.refs, RetryOf: old.copyRetryFrom}
	if old.copyAccepted {
		req.RetryOf = old.remoteID
	}
	return m.startCopyLocked(old.Peer, req, old.Name, old.continuation())
}

func (m *jobs) startCopyLocked(source string, req copyRequest, name, resumeID string) (jobView, error) {
	if _, paired := m.store.snapshot().Peers[req.Target]; !paired {
		return jobView{}, errors.New("pair with the destination first")
	}
	if m.links.current(source, "") == nil {
		return jobView{}, errors.New("the source is offline")
	}
	if name == "" {
		first := req.Refs[0].Path
		name = selectionName(first[len(first)-1], len(req.Refs))
	}
	j, err := m.newLocked(source, "copy", name, "waiting")
	if err != nil {
		return jobView{}, err
	}
	j.Target, j.remoteID, j.refs, j.copyRetryFrom = req.Target, req.ID, slices.Clone(req.Refs), req.RetryOf
	j.resumeID = resumeID
	j.CanSaveTo = true
	req.SaveID = j.continuation()
	if err := m.persistJobLocked(j); err != nil {
		delete(m.items, j.ID)
		j.cancel()
		return jobView{}, err
	}
	if req.RetryOf != "" {
		req.Refs = nil
	}
	m.workerLocked(func() { m.monitorCopy(j, req) })
	return j.jobView, nil
}

func (m *jobs) resumeCopyMonitoring() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.items {
		if j.Kind != "copy" || terminal(j.State) || j.ctx.Err() != nil {
			continue
		}
		req := copyRequest{ID: j.remoteID, Target: j.Target, Refs: j.refs, RetryOf: j.copyRetryFrom, SaveID: j.continuation()}
		if req.RetryOf != "" {
			req.Refs = nil
		}
		m.workerLocked(func() { m.monitorCopy(j, req) })
	}
}

func (m *jobs) monitorCopy(j *job, req copyRequest) {
	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()
	for j.ctx.Err() == nil {
		m.mu.Lock()
		accepted, cancelRequested := j.copyAccepted, j.copyCancel
		m.mu.Unlock()
		if !accepted && time.Since(j.Created) > jobLifetime-time.Minute {
			m.finish(j, errors.New("the source did not confirm this copy; check the destination before starting it again"), "")
			return
		}

		method, body := "copy-start", any(req)
		if cancelRequested {
			method, body = "copy-cancel", req.ID
		} else if accepted {
			method, body = "copy-status", req.ID
		}
		ctx, cancel := context.WithTimeout(j.ctx, 8*time.Second)
		var progress copyProgress
		err := m.callReadPeer(ctx, j.Peer, method, body, &progress)
		cancel()
		if m.recordCopyProgress(j, progress, err) {
			return
		}
		select {
		case <-j.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *jobs) recordCopyProgress(j *job, progress copyProgress, err error) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j.ctx.Err() != nil {
		return true
	}
	if err != nil {
		var rejected peerError
		if errors.As(err, &rejected) && rejected != "peer is busy" {
			j.Retry = !j.copyAccepted && !j.copyCancel && rejected != "unsupported peer operation"
			m.finishLocked(j, copyCompatibilityError(rejected), "")
			return true
		}
		if !j.copyCancel {
			j.Message = "Waiting to reconnect to the source"
		}
		j.meter = payloadMeter{}
		return false
	}

	accepted := j.copyAccepted
	j.copyAccepted = progress.Accepted
	if progress.Accepted && !progress.Settled {
		j.copyConfirmed = time.Now()
	}
	m.wakeChangedLocked()
	j.Route, j.Percent, j.Bytes = progress.Route, progress.Percent, progress.Bytes
	j.Transferred, j.Resumed = progress.Transferred, progress.Resumed
	j.transferPath = transferPath{
		SourceAdapters:      addAdapters(nil, progress.SourceAdapters...),
		DestinationAdapters: addAdapters(nil, progress.DestinationAdapters...),
		FellBack:            progress.FellBack,
		PayloadTransport:    progress.PayloadTransport,
		FallbackReason:      progress.FallbackReason,
		NativeP2PIssue:      progress.NativeP2PIssue,
		RouteNote:           progress.RouteNote,
	}
	j.meter = payloadMeter{rate: max(0, progress.BytesPerSecond), lastData: time.Now()}
	if progress.State == "complete" && j.Transferred == nil {
		j.Transferred = new(j.Bytes)
	}
	if progress.Settled {
		j.State, j.Message, j.Retry = progress.State, progress.Message, progress.Retry
		j.finished = time.Now()
		j.cancel()
		_ = m.persistJobLocked(j)
		return true
	}
	switch {
	case j.copyCancel:
		j.State, j.Message = "cancelling", "Waiting for the source to confirm cancellation"
	case terminal(progress.State):
		j.State, j.Message = "finishing", ""
	default:
		j.State, j.Message = progress.State, progress.Message
	}
	if accepted != j.copyAccepted || time.Since(j.persisted) > 30*time.Minute {
		_ = m.persistJobLocked(j)
	}
	return false
}

func copyCompatibilityError(err error) error {
	if err == peerError("unsupported peer operation") {
		return errors.New("update Croc GUI on the source to copy between devices")
	}
	return err
}

func (a *api) copyTargets(w http.ResponseWriter, r *http.Request) {
	source := r.PathValue("id")
	var candidates []string
	for id := range a.store.snapshot().Peers {
		if id != source {
			candidates = append(candidates, id)
		}
	}
	if len(candidates) == 0 {
		reply(w, map[string]string{}, nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	var targets map[string]string
	err := a.links.call(ctx, source, "copy-targets", candidates, &targets)
	reply(w, targets, copyCompatibilityError(err))
}

func (a *api) copy(w http.ResponseWriter, r *http.Request) {
	var req copyRequest
	if !decode(w, r, &req) {
		return
	}
	result, err := a.jobs.copy(r.PathValue("id"), req)
	reply(w, result, err)
}
