package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"
)

type transferResume struct {
	ID         string `json:"id"`
	Snapshot   string `json:"snapshot"`
	Controller string `json:"controller,omitempty"`
}

func (r transferResume) valid() bool {
	return validHex(r.ID, 32) && validHex(r.Snapshot, 64) &&
		(r.Controller == "" || validHex(r.Controller, 64))
}

func (j *job) continuation() string {
	if j.resumeID != "" {
		return j.resumeID
	}
	return j.ID
}

func (j *job) resumeOffer() *transferResume {
	if j.plan == nil || j.updatePackage != nil {
		return nil
	}
	// Hash the saved source snapshot without disclosing local paths or file IDs.
	data, _ := json.Marshal(j.plan)
	digest := sha256.Sum256(data)
	return &transferResume{ID: j.continuation(), Snapshot: hex.EncodeToString(digest[:]), Controller: j.requestedBy}
}

type savedJob struct {
	View          jobView
	Local         string
	ResumeID      string
	RemoteID      string
	RequestedBy   string
	CopyID        string
	CopyRetryFrom string
	CopyAccepted  bool
	CopyCancel    bool
	Refs          []fileRef
	Plan          *sourcePlan
	Updated       time.Time
	SaveKey       string
}

func (m *jobs) jobRecordDir() string { return filepath.Join(m.store.dir, "transfer-retry") }

func (m *jobs) persistJobLocked(j *job) error {
	if j.updatePackage != nil || (j.Kind == "receive" && j.receiveKey == "") {
		return nil
	}
	if err := makePrivateDir(m.jobRecordDir()); err != nil {
		return err
	}
	record := savedJob{
		View: j.jobView, Local: m.store.id, ResumeID: j.continuation(), RemoteID: j.remoteID,
		RequestedBy: j.requestedBy, CopyID: j.copyID, CopyRetryFrom: j.copyRetryFrom,
		CopyAccepted: j.copyAccepted, CopyCancel: j.copyCancel, Refs: j.refs, Plan: j.plan, Updated: time.Now(), SaveKey: j.saveKey,
	}
	err := writePrivateJSON(filepath.Join(m.jobRecordDir(), j.ID+".json"), record)
	if err == nil {
		j.persisted = record.Updated
	}
	return err
}

func (m *jobs) restoreJobs(now time.Time) {
	entries, _ := os.ReadDir(m.jobRecordDir())
	peers := m.store.snapshot().Peers
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validHex(id, 32) || !entry.Type().IsRegular() {
			continue
		}
		filename := filepath.Join(m.jobRecordDir(), entry.Name())
		var r savedJob
		if readTransferRecord(filename, &r, 64<<20) != nil || r.Local != m.store.id || r.View.ID != id ||
			!validHex(r.ResumeID, 32) || peers[r.View.Peer].ID == "" ||
			(r.RequestedBy != "" && peers[r.RequestedBy].ID == "") || now.Sub(r.Updated) >= savedPartialLifetime {
			_ = os.Remove(filename)
			continue
		}
		if r.View.Kind == "receive" && r.View.State != "complete" {
			if m.savedStages[stageKey(r.View.Peer, r.ResumeID)] == nil {
				continue
			}
		}
		if !terminal(r.View.State) {
			if r.View.Kind == "copy" {
				r.View.State, r.View.Message = "waiting", "Checking the copy status"
			} else {
				r.View.State, r.View.Message = "failed", "The app stopped before the transfer finished"
			}
		}
		ctx, cancel := context.WithCancel(m.ctx)
		if terminal(r.View.State) {
			cancel()
		}
		j := &job{jobView: r.View, ctx: ctx, cancel: cancel, dir: filepath.Join(m.work, id),
			resumeID: r.ResumeID, remoteID: r.RemoteID, requestedBy: r.RequestedBy, copyID: r.CopyID,
			copyRetryFrom: r.CopyRetryFrom, copyAccepted: r.CopyAccepted, copyCancel: r.CopyCancel,
			refs: r.Refs, plan: r.Plan, finished: r.Updated, updated: r.Updated, persisted: r.Updated,
			saveKey: r.SaveKey,
		}
		if j.Kind == "receive" || j.Kind == "fetch" {
			j.receiveKey = stageKey(j.Peer, j.resumeID)
		}
		m.items[id] = j
		if j.requestedBy != "" && validHex(j.copyID, 32) {
			m.copies[remoteKey{j.requestedBy, j.copyID}] = copyRecord{job: j}
		}
		if j.Kind == "serve" && validHex(j.remoteID, 32) {
			m.remote[remoteKey{j.Peer, j.remoteID}] = j
		}
	}
}

func readTransferRecord(filename string, value any, limit int64) error {
	f, err := os.Open(filename)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewDecoder(io.LimitReader(f, limit)).Decode(value)
}

func (m *jobs) previousFetchLocked(peerID, resumeID string, refs []fileRef) (*sourcePlan, error) {
	if resumeID == "" {
		return nil, nil
	}
	var plan *sourcePlan
	for _, j := range m.items {
		if j.Kind != "serve" || j.Peer != peerID || j.continuation() != resumeID {
			continue
		}
		if !reflect.DeepEqual(j.refs, refs) {
			return nil, errSourceChanged
		}
		if j.running || !terminal(j.State) {
			return nil, errors.New("the previous fetch attempt is still active")
		}
		if j.plan != nil {
			plan = j.plan
		}
	}
	return plan, nil
}

type retainedReceive struct {
	Resume      transferResume
	Peer        string
	Local       string
	Destination string
	Directory   string
	Token       string
	Published   string
	Complete    bool
	Updated     time.Time
	active      bool
}

func stageKey(peer, id string) string {
	fingerprint := sha256.Sum256([]byte(peer + ":" + id))
	return hex.EncodeToString(fingerprint[:])
}

func (m *jobs) stageDirectory() string { return filepath.Join(m.store.dir, "saved-receives") }
func (m *jobs) stageRecordPath(key string) string {
	return filepath.Join(m.stageDirectory(), key+".json")
}

func (s *retainedReceive) openDirectory() (*os.Root, error) {
	if !filepath.IsAbs(s.Destination) || filepath.Dir(s.Directory) != s.Destination ||
		!strings.HasPrefix(filepath.Base(s.Directory), incomingPrefix) || !validHex(s.Token, 32) {
		return nil, errors.New("invalid saved receive directory")
	}
	root, err := os.OpenRoot(s.Destination)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	base := filepath.Base(s.Directory)
	stat, err := root.Lstat(base)
	if os.IsNotExist(err) {
		return nil, errSavedReceiveMissing
	}
	if err != nil {
		return nil, err
	}
	if !stat.IsDir() || stat.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, errors.New("saved receive directory was replaced")
	}
	dir, err := root.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	mark, err := dir.Lstat(stageMarker)
	if err != nil || !mark.Mode().IsRegular() || mark.Size() != 32 {
		dir.Close()
		return nil, errors.New("saved receive marker is unavailable")
	}
	token, err := dir.ReadFile(stageMarker)
	if err != nil || string(token) != s.Token {
		dir.Close()
		return nil, errors.New("saved receive marker does not match")
	}
	return dir, nil
}

func (m *jobs) restoreReceives() {
	entries, _ := os.ReadDir(m.stageDirectory())
	for _, entry := range entries {
		key, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validHex(key, 64) || !entry.Type().IsRegular() {
			continue
		}
		var s retainedReceive
		if readTransferRecord(m.stageRecordPath(key), &s, 8192) != nil ||
			s.Local != m.store.id || !validHex(s.Peer, 64) || !s.Resume.valid() || key != stageKey(s.Peer, s.Resume.ID) {
			continue
		}
		if s.Published != "" && filepath.Dir(s.Published) == s.Destination && !s.Complete {
			if info, err := os.Lstat(s.Published); err == nil && info.IsDir() && info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 {
				// The app may have exited between atomically publishing and recording completion.
				if _, err := os.Lstat(filepath.Join(s.Directory, "inbox", "payload")); os.IsNotExist(err) {
					s.Complete = true
				}
			}
		}
		m.savedStages[key] = &s
	}
}

func (m *jobs) claimReceive(j *job, req offer, destination string) (*retainedReceive, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.resumeAllowed(j.Peer, req.Resume.Controller) {
		return nil, false, errCopyRead
	}
	key := stageKey(j.Peer, req.Resume.ID)
	if s := m.savedStages[key]; s != nil {
		if s.active {
			return nil, false, errors.New("the previous receive attempt is still active")
		}
		if s.Resume != *req.Resume {
			return nil, false, errSourceChanged
		}
		if s.Complete {
			return s, false, nil
		}
		if s.Destination == destination && time.Since(s.Updated) < savedPartialLifetime {
			root, err := s.openDirectory()
			if err == nil {
				root.Close()
				s.active = true
				return s, true, nil
			}
			if !errors.Is(err, errSavedReceiveMissing) {
				return nil, false, err
			}
		}
		if err := m.removeReceiveLocked(key, s); err != nil {
			return nil, false, err
		}
	}
	if err := makePrivateDir(m.stageDirectory()); err != nil {
		return nil, false, err
	}
	s := &retainedReceive{Resume: *req.Resume, Peer: j.Peer, Local: m.store.id, Destination: destination,
		Token: randomID(), Updated: time.Now(), active: true}
	dir, err := os.MkdirTemp(destination, incomingPrefix)
	if err != nil {
		return nil, false, err
	}
	s.Directory = dir
	if err = makePrivateDir(dir); err == nil {
		err = os.WriteFile(filepath.Join(dir, stageMarker), []byte(s.Token), 0600)
	}
	if err == nil {
		err = os.Mkdir(filepath.Join(dir, "inbox"), 0700)
	}
	if err == nil {
		err = writePrivateJSON(m.stageRecordPath(key), s)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, false, err
	}
	m.savedStages[key] = s
	return s, false, nil
}

func (m *jobs) resumeAllowed(peer, controller string) bool {
	// Copy controllers are authenticated and checked by the source. The
	// destination may never have paired with that controller.
	_, ok := m.store.snapshot().Peers[peer]
	return ok && (controller == "" || validHex(controller, 64))
}

func (m *jobs) releaseReceive(s *retainedReceive, discard bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s.active = false
	s.Updated = time.Now()
	key := stageKey(s.Peer, s.Resume.ID)
	if discard {
		_ = m.removeReceiveLocked(key, s)
		return
	}
	_ = writePrivateJSON(m.stageRecordPath(key), s)
}

func (m *jobs) removeReceiveLocked(key string, s *retainedReceive) error {
	if s.active {
		return errors.New("receive folder is in use")
	}
	if err := removeOwnedReceive(s); err != nil {
		return err
	}
	if err := os.Remove(m.stageRecordPath(key)); err != nil && !os.IsNotExist(err) {
		return err
	}
	delete(m.savedStages, key)
	return nil
}

func removeOwnedReceive(s *retainedReceive) error {
	dir, err := s.openDirectory()
	if errors.Is(err, errSavedReceiveMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	dir.Close()
	parent, err := os.OpenRoot(s.Destination)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.RemoveAll(filepath.Base(s.Directory))
}

var errSavedReceiveMissing = errors.New("saved receive folder is missing")

func (m *jobs) savedPartialCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for key, r := range m.savedStages {
		if !r.active && !r.Complete && !m.receivePendingLocked(key) {
			n++
		}
	}
	return n
}

func (m *jobs) cleanRetained(now time.Time, all bool) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	var failed error
	for key, s := range m.savedStages {
		if s.active || m.receivePendingLocked(key) || (s.Complete || !all) && now.Sub(s.Updated) < savedPartialLifetime {
			continue
		}
		if err := m.removeReceiveLocked(key, s); err != nil {
			failed = errors.New("some saved receive folders could not be safely removed")
		} else if !s.Complete {
			n++
		}
	}
	return n, failed
}

func (m *jobs) receivePendingLocked(key string) bool {
	for _, j := range m.items {
		if j.receiveKey == key && (!terminal(j.State) || j.attempt != nil && !j.attempt.finished()) {
			return true
		}
	}
	return false
}
