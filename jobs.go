package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	jobLimit    = 8
	jobLifetime = 24 * time.Hour
)

type jobView struct {
	transferPath
	BytesPerSecond float64   `json:"bytesPerSecond,omitempty"`
	ID             string    `json:"id"`
	Peer           string    `json:"peer"`
	Target         string    `json:"target,omitempty"`
	Kind           string    `json:"kind"`
	Name           string    `json:"name"`
	State          string    `json:"state"`
	Route          route     `json:"route,omitempty"`
	Percent        int       `json:"percent"`
	Bytes          int64     `json:"bytes"`
	Transferred    *int64    `json:"transferred,omitempty"`
	Resumed        int64     `json:"resumed,omitempty"`
	Created        time.Time `json:"created"`
	Message        string    `json:"message,omitempty"`
	Destination    string    `json:"destination,omitempty"`
	CanSaveTo      bool      `json:"canSaveTo,omitempty"`
	Retry          bool      `json:"retry"`
}

type job struct {
	jobView
	meter         payloadMeter
	ctx           context.Context
	cancel        context.CancelFunc
	dir           string
	plan          *sourcePlan
	finished      time.Time
	updated       time.Time
	running       bool
	refs          []fileRef
	remoteID      string
	attempt       *receiveAttempt
	requestedBy   string
	copyRetryFrom string
	copyAccepted  bool
	copyConfirmed time.Time
	copyCancel    bool
	updatePackage *peerUpdatePackage
	sendDone      chan struct{}
	resumeID      string
	copyID        string
	receiveKey    string
	persisted     time.Time
	saveKey       string
}

type remoteKey struct{ peer, id string }

type jobs struct {
	ctx           context.Context
	store         *store
	tree          fileTree
	links         *links
	binary        string
	worker        string
	work          string
	restartArgs   []string
	supervised    bool
	serviceUpdate string
	previews      *previewCache

	mu             sync.Mutex
	tasks          sync.WaitGroup
	items          map[string]*job
	remote         map[remoteKey]*job
	copies         map[remoteKey]copyRecord
	directReceives map[remoteKey]*directReceive
	savedStages    map[string]*retainedReceive
	placements     map[string]*filePlacement
	closing        bool
	sleepChanged   chan struct{}
	sleepDone      chan struct{}
	sleepStatus    string
}

func newJobs(ctx context.Context, s *store, binary, work string) *jobs {
	m := &jobs{
		ctx: ctx, store: s, tree: fileTree{stateDir: s.dir}, binary: binary, work: work,
		items: make(map[string]*job), remote: make(map[remoteKey]*job), copies: make(map[remoteKey]copyRecord),
		savedStages:    make(map[string]*retainedReceive),
		placements:     make(map[string]*filePlacement),
		directReceives: make(map[remoteKey]*directReceive),
		sleepChanged:   make(chan struct{}, 1), sleepDone: make(chan struct{}),
		previews: newPreviewCache(s.dir),
	}
	m.restoreReceives()
	_, _ = m.cleanRetained(time.Now(), false)
	pruneUpdateCache(s.dir, time.Now())
	m.previews.prune(time.Now(), s.snapshot().Peers)
	m.restoreJobs(time.Now())
	m.restorePlacements()
	go m.reap()
	go m.keepAwake(acquireSleepInhibitor)
	return m
}

func terminal(state string) bool {
	return state == "complete" || state == "failed" || state == "cancelled"
}

func (m *jobs) newLocked(peerID, kind, name, state string) (*job, error) {
	if m.closing || m.ctx.Err() != nil {
		return nil, errors.New("the app is closing")
	}
	if _, paired := m.store.snapshot().Peers[peerID]; !paired {
		return nil, errors.New("pair with this device first")
	}
	if m.binary == "" && kind != "copy" {
		return nil, errors.New("bundled croc " + crocVersion + " is unavailable")
	}
	running := 0
	for _, j := range m.items {
		if !terminal(j.State) {
			running++
		}
	}
	if running >= jobLimit {
		return nil, errors.New("transfer queue is full")
	}
	id := randomID()
	ctx, cancel := context.WithCancel(m.ctx)
	now := time.Now()
	j := &job{
		jobView: jobView{ID: id, Peer: peerID, Kind: kind, Name: name, State: state, Percent: -1, Created: now},
		ctx:     ctx, cancel: cancel, dir: filepath.Join(m.work, id),
		updated: now,
	}
	m.items[id] = j
	m.wakeChangedLocked()
	return j, nil
}

func (m *jobs) views() []jobView {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]jobView, 0, len(m.items))
	now := time.Now()
	for _, j := range m.items {
		view := j.jobView
		view.BytesPerSecond = j.liveRate(now)
		if j.updatePackage != nil {
			view.Destination = ""
		}
		if j.Kind != "copy" {
			view.Retry = (j.State == "failed" || j.State == "cancelled") && j.Message != errSourceChanged.Error() &&
				((j.Kind == "send" && j.requestedBy == "" && j.plan != nil && !j.running) || j.Kind == "fetch")
		}
		result = append(result, view)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Created.After(result[j].Created) })
	return result
}

func (m *jobs) connectTransfer(j *job, via route, fellBack bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !terminal(j.State) && j.ctx.Err() == nil {
		j.State, j.Route, j.Percent = "connecting", via, -1
		j.Transferred, j.Resumed = nil, 0
		j.transferPath, j.meter = transferPath{FellBack: fellBack, FallbackReason: j.FallbackReason, RouteNote: j.RouteNote}, payloadMeter{}
		j.updated = time.Now()
	}
}

func (m *jobs) transferProgress(j *job, via route, progress crocProgress) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if terminal(j.State) || j.ctx.Err() != nil || progress.transferred > j.Bytes {
		return
	}
	j.State, j.Route = "transferring", via
	j.Transferred, j.Resumed = &progress.transferred, progress.resumed
	if j.Bytes > 0 {
		j.Percent = min(int(100*float64(progress.transferred)/float64(j.Bytes)), 99)
	}
	j.updated = time.Now()
	j.meter.observe(j.updated, progress.payload)
	if j.updated.Sub(j.persisted) > 30*time.Minute {
		_ = m.persistJobLocked(j)
	}
}

func (m *jobs) finishLocked(j *job, err error, destination string) {
	if terminal(j.State) {
		return
	}
	if j.ctx.Err() != nil {
		j.State, j.Message = "cancelled", ""
	} else if err != nil {
		j.State, j.Message = "failed", err.Error()
	} else {
		j.State, j.Percent, j.Destination = "complete", 100, destination
		j.Transferred = new(j.Bytes)
	}
	j.finished = time.Now()
	j.cancel()
	m.wakeChangedLocked()
	_ = m.persistJobLocked(j)
}

func (m *jobs) finish(j *job, err error, destination string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finishLocked(j, err, destination)
}

func (m *jobs) workerLocked(run func()) {
	m.tasks.Go(run)
}

func (m *jobs) close() {
	m.mu.Lock()
	m.closing = true
	m.wakeChangedLocked()
	for key, prepared := range m.directReceives {
		m.discardDirectReceiveLocked(key, prepared)
	}
	for _, j := range m.items {
		j.cancel()
	}
	m.mu.Unlock()
	m.tasks.Wait()
	<-m.sleepDone
}

func (m *jobs) reap() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case now := <-ticker.C:
			_, _ = m.cleanRetained(now, false)
			pruneUpdateCache(m.store.dir, now)
			m.previews.prune(now, m.store.snapshot().Peers)
			var dirs []string
			m.mu.Lock()
			m.reapPlacementsLocked(now)
			for key, saved := range m.savedStages {
				if saved.active && now.Sub(saved.Updated) > 30*time.Minute {
					saved.Updated = now
					_ = writePrivateJSON(m.stageRecordPath(key), saved)
				}
			}
			for id, j := range m.items {
				retention := jobLifetime
				if j.updatePackage == nil && (j.State == "failed" || j.State == "cancelled" || j.Kind == "serve" || j.requestedBy != "") {
					retention = savedPartialLifetime
				}
				if terminal(j.State) && now.Sub(j.finished) > retention &&
					!j.running && (j.attempt == nil || j.attempt.finished()) {
					delete(m.items, id)
					_ = os.Remove(filepath.Join(m.jobRecordDir(), id+".json"))
					for key, item := range m.remote {
						if item == j {
							delete(m.remote, key)
						}
					}
					dirs = append(dirs, j.dir)
					continue
				}
				if j.Kind != "copy" && j.State == "waiting" && (j.attempt == nil || j.attempt.finished()) &&
					now.Sub(j.updated) > jobLifetime {
					m.finishLocked(j, errors.New("the other device did not start the transfer"), "")
				}
			}
			for key, record := range m.copies {
				if (record.job == nil && now.Sub(record.cancelled) > jobLifetime) ||
					(record.job != nil && m.items[record.job.ID] == nil) {
					delete(m.copies, key)
				}
			}
			m.mu.Unlock()
			for _, dir := range dirs {
				_ = os.RemoveAll(dir)
			}
		}
	}
}

func (m *jobs) cancelPeer(id string, fetchOnly bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !fetchOnly {
		for key, prepared := range m.directReceives {
			if key.peer == id {
				m.discardDirectReceiveLocked(key, prepared)
			}
		}
	}
	for _, j := range m.items {
		if !terminal(j.State) && (j.requestedBy == id || j.Peer == id && (!fetchOnly || j.Kind == "serve")) {
			m.cancelLocked(j)
		}
	}
}

func (m *jobs) cancelIncomingUpdates(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.items {
		if j.Peer == id && j.Kind == "receive" && j.updatePackage != nil && !terminal(j.State) {
			m.cancelLocked(j)
		}
	}
}

func (m *jobs) cancelLocal(id string) error {
	m.mu.Lock()
	j := m.items[id]
	if j == nil {
		m.mu.Unlock()
		return errors.New("transfer was not found")
	}
	if terminal(j.State) {
		m.mu.Unlock()
		return nil
	}
	if j.Kind == "copy" {
		j.copyCancel = true
		j.State = "cancelling"
		j.Message = "Waiting for the source to confirm cancellation"
		_ = m.persistJobLocked(j)
		m.mu.Unlock()
		return nil
	}
	m.cancelLocked(j)
	wireID := j.ID
	if j.Kind == "receive" || j.Kind == "serve" {
		wireID = j.remoteID
	}
	peerID := j.Peer
	m.mu.Unlock()
	go m.notify(peerID, "cancel", wireID)
	return nil
}

func (m *jobs) cancelLocked(j *job) {
	j.cancel()
	m.finishLocked(j, context.Canceled, "")
}

func (m *jobs) retry(id string) (jobView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.items[id]
	if old == nil || (old.State != "failed" && old.State != "cancelled") {
		return jobView{}, errors.New("this transfer is unavailable for retry")
	}
	if old.Message == errSourceChanged.Error() {
		return jobView{}, errSourceChanged
	}
	for _, j := range m.items {
		if j != old && j.Kind == old.Kind && j.Peer == old.Peer && j.continuation() == old.continuation() &&
			(!terminal(j.State) || j.running || j.attempt != nil && !j.attempt.finished()) {
			return j.jobView, nil
		}
	}
	switch {
	case old.Kind == "copy" && old.Retry:
		return m.retryCopyLocked(old)
	case old.Kind == "fetch":
		return m.startFetchLocked(old.Peer, old.refs, old.continuation())
	case old.Kind == "send" && old.requestedBy == "" && old.plan != nil && !old.running:
		j, err := m.newLocked(old.Peer, "send", old.Name, "connecting")
		if err != nil {
			return jobView{}, err
		}
		j.Bytes, j.plan, j.refs, j.resumeID = old.Bytes, old.plan, old.refs, old.continuation()
		j.CanSaveTo = true
		m.startSenderLocked(j)
		return j.jobView, nil
	default:
		return jobView{}, errors.New("select the files again to retry this transfer")
	}
}

func selectionName(first string, count int) string {
	if count > 1 {
		return fmt.Sprintf("%s and %d more", first, count-1)
	}
	return first
}

func (m *jobs) sendPaths(id string, paths []string) (jobView, error) {
	refs, err := m.tree.localRefs(paths)
	if err != nil {
		return jobView{}, err
	}
	first := refs[0].Path
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.links.current(id, "") == nil {
		return jobView{}, errors.New("device is offline")
	}
	j, err := m.newLocked(id, "send", selectionName(first[len(first)-1], len(refs)), "preparing")
	if err != nil {
		return jobView{}, err
	}
	j.refs = refs
	j.CanSaveTo = true
	m.startSenderLocked(j)
	return j.jobView, nil
}

func validateRefs(refs []fileRef) error {
	if len(refs) == 0 || len(refs) > 256 {
		return errors.New("select between 1 and 256 files or folders")
	}
	for _, r := range refs {
		if !validHex(r.Volume, 32) || len(r.Path) == 0 || len(r.Path) > 128 {
			return errors.New("invalid file selection")
		}
		for _, component := range r.Path {
			if component == "" || component == "." || component == ".." || len(component) > 1024 ||
				strings.ContainsAny(component, "/\x00") || protectedName(component) {
				return errors.New("invalid file selection")
			}
		}
	}
	return nil
}

func (m *jobs) fetch(id string, refs []fileRef) (jobView, error) {
	if err := validateRefs(refs); err != nil {
		return jobView{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startFetchLocked(id, refs, "")
}

func (m *jobs) startFetchLocked(id string, refs []fileRef, resumeID string) (jobView, error) {
	j, err := m.newLocked(id, "fetch", selectionName(refs[0].Path[len(refs[0].Path)-1], len(refs)), "waiting")
	if err != nil {
		return jobView{}, err
	}
	j.refs = slices.Clone(refs)
	j.CanSaveTo = true
	j.resumeID = resumeID
	m.attachPlacementLocked(j, m.store.id, id, j.continuation(), m.store.snapshot().ReceiveDir)
	if err := m.persistJobLocked(j); err != nil {
		delete(m.items, j.ID)
		j.cancel()
		return jobView{}, err
	}
	m.workerLocked(func() {
		ctx, cancel := context.WithTimeout(j.ctx, 10*time.Second)
		defer cancel()
		if err := m.callReadPeer(ctx, j.Peer, "fetch", fetchRequest{ID: j.ID, Refs: j.refs, Resume: j.continuation()}, nil); err != nil {
			m.finish(j, err, "")
		}
	})
	return j.jobView, nil
}

func (m *jobs) notify(peerID, method string, body any) {
	ctx, cancel := context.WithTimeout(m.ctx, 7*time.Second)
	defer cancel()
	_ = m.links.call(ctx, peerID, method, body, nil)
}
