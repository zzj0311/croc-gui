package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"crocgui/internal/releaseinfo"
)

const (
	directUnavailable  = "direct croc ports are unreachable"
	directPayloadIssue = "Direct file-data TCP ports unreachable"
)

var errDirectSenderSetup = errors.New("the source could not open its file-data TCP ports")

type fetchRequest struct {
	ID     string    `json:"id"`
	Refs   []fileRef `json:"refs"`
	Resume string    `json:"resume,omitempty"`
}

type offer struct {
	ID                string          `json:"id"`
	Attempt           string          `json:"attempt"`
	Fetch             string          `json:"fetch,omitempty"`
	Name              string          `json:"name"`
	Code              string          `json:"code"`
	Password          string          `json:"password,omitempty"`
	Port              int             `json:"port,omitempty"`
	Bytes             int64           `json:"bytes"`
	Update            *signedUpdate   `json:"update,omitempty"`
	FellBack          bool            `json:"fellBack,omitempty"`
	FallbackReason    string          `json:"fallbackReason,omitempty"`
	Resume            *transferResume `json:"resume,omitempty"`
	DestinationHosted bool            `json:"destinationHosted,omitempty"`
	PreparedSender    bool            `json:"preparedSender,omitempty"`
	RouteNote         string          `json:"routeNote,omitempty"`
	SaveID            string          `json:"saveId,omitempty"`
}

type jobRequest struct {
	ID             string   `json:"id"`
	Attempt        string   `json:"attempt,omitempty"`
	SourceAdapters []string `json:"sourceAdapters,omitempty"`
	FellBack       bool     `json:"fellBack,omitempty"`
	FallbackReason string   `json:"fallbackReason,omitempty"`
	NativeP2PIssue string   `json:"nativeP2PIssue,omitempty"`
	PrepareHandoff bool     `json:"prepareHandoff,omitempty"`
}

type receiveResult struct {
	State               string       `json:"state"`
	Resumed             *int64       `json:"resumed,omitempty"`
	Message             string       `json:"message,omitempty"`
	DestinationAdapters []string     `json:"destinationAdapters,omitempty"`
	ObservedSource      []netip.Addr `json:"observedSource,omitempty"`
	NativeP2PIssue      string       `json:"nativeP2PIssue,omitempty"`
	CanHandoff          bool         `json:"canHandoff,omitempty"`
	Retryable           *bool        `json:"retryable,omitempty"`
	PayloadStarted      bool         `json:"payloadStarted,omitempty"`
}

type receiveAttempt struct {
	id                string
	ctx               context.Context
	cancel            context.CancelFunc
	done              chan struct{}
	destinationHosted bool
	result            receiveResult // Protected by jobs.mu.
}

func (a *receiveAttempt) finished() bool {
	select {
	case <-a.done:
		return true
	default:
		return false
	}
}

func (m *jobs) handleRPC(s *session, method string, body json.RawMessage) (any, error) {
	p, paired := m.store.snapshot().Peers[s.peer]
	if !paired {
		return nil, errors.New("device is no longer paired")
	}
	switch method {
	case "save-to":
		var req placementRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errors.New("invalid Save to request")
		}
		ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
		defer cancel()
		return m.placementAction(ctx, s.peer, req)
	case "ping":
		return nil, nil
	case "permissions":
		return struct {
			Read bool `json:"read"`
		}{p.Read}, nil
	case "copy-targets", "copy-start", "copy-status", "copy-cancel":
		return m.handleCopyRPC(s.peer, method, body)
	case "relay-wake":
		m.links.forceRelay(s.peer)
		return nil, nil
	case "list":
		if !p.Read {
			return nil, errors.New("this device has not granted you full read access")
		}
		var req listRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errors.New("invalid folder request")
		}
		ctx, cancel := context.WithTimeout(m.ctx, 12*time.Second)
		defer cancel()
		cfg := m.store.snapshot()
		list, err := m.tree.list(ctx, req, cfg.Browser)
		current := m.store.snapshot().Peers[s.peer]
		if !current.Read {
			return nil, errors.New("full read access was revoked")
		}
		if err == nil {
			list.Browser = &browserProfile{Home: cfg.Browser.Home, CanManage: true, CanPreview: true}
		}
		return list, err
	case "preview-info", "preview-chunk":
		var req previewRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errors.New("invalid preview request")
		}
		return m.previewRead(s.peer, method, req)
	case "browse-edit":
		var req browserEdit
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errors.New("invalid browser preference")
		}
		ctx, cancel := context.WithTimeout(m.ctx, 12*time.Second)
		defer cancel()
		return nil, m.store.editBrowser(ctx, s.peer, m.tree, req)
	case "resolve-folder":
		if !p.Read {
			return nil, errors.New("this device has not granted you full read access")
		}
		var path string
		if err := json.Unmarshal(body, &path); err != nil {
			return nil, errors.New("invalid folder request")
		}
		ctx, cancel := context.WithTimeout(m.ctx, 12*time.Second)
		defer cancel()
		location, err := m.tree.resolveFolder(ctx, path)
		if !m.store.snapshot().Peers[s.peer].Read {
			return nil, errors.New("full read access was revoked")
		}
		return location, err
	case "fetch":
		if !p.Read {
			return nil, errors.New("this device has not granted you full read access")
		}
		var req fetchRequest
		if err := json.Unmarshal(body, &req); err != nil || !validHex(req.ID, 32) ||
			(req.Resume != "" && !validHex(req.Resume, 32)) {
			return nil, errors.New("invalid fetch request")
		}
		if err := validateRefs(req.Refs); err != nil {
			return nil, err
		}
		return nil, m.serveFetch(s.peer, req)
	case "offer":
		var req offer
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errors.New("invalid file offer")
		}
		return nil, m.receiveOffer(s, req)
	case "probe-direct-sender":
		var req directProbeRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, errors.New("invalid direct file probe")
		}
		return m.probeDirectSender(s, req)
	case "status", "abort", "end", "prepare-direct-receive":
		var req jobRequest
		if err := json.Unmarshal(body, &req); err != nil || !validHex(req.ID, 32) {
			return nil, errors.New("invalid transfer request")
		}
		if method == "prepare-direct-receive" {
			return m.prepareDirectReceive(s, req)
		}
		return m.remoteAttempt(s.peer, method, req)
	case "cancel", "fetch-error", "fetch-source-changed":
		var id string
		if err := json.Unmarshal(body, &id); err != nil || !validHex(id, 32) {
			return nil, errors.New("invalid transfer request")
		}
		m.remoteCancel(s.peer, id, method)
		return nil, nil
	default:
		return nil, errors.New("unsupported peer operation")
	}
}

func (m *jobs) serveFetch(id string, req fetchRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.store.snapshot().Peers[id].Read {
		return errors.New("full read access was revoked")
	}
	key := remoteKey{id, req.ID}
	if j := m.remote[key]; j != nil {
		if j.Kind != "serve" {
			return errors.New("transfer ID is already in use")
		}
		return nil
	}
	prior, err := m.previousFetchLocked(id, req.Resume, req.Refs)
	if err != nil {
		return err
	}
	first := req.Refs[0].Path
	j, err := m.newLocked(id, "serve", selectionName(first[len(first)-1], len(req.Refs)), "preparing")
	if err != nil {
		return err
	}
	j.refs, j.remoteID, j.resumeID, j.plan = req.Refs, req.ID, req.Resume, prior
	if prior != nil {
		j.Bytes = prior.Bytes
	}
	m.remote[key] = j
	m.startSenderLocked(j)
	return nil
}

func (m *jobs) startSenderLocked(j *job) {
	if err := m.persistJobLocked(j); err != nil {
		m.finishLocked(j, err, "")
		if j.sendDone != nil {
			close(j.sendDone)
		}
		if j.Kind == "serve" {
			go m.reportFetchFailure(j, err)
		}
		return
	}
	j.running = true
	m.workerLocked(func() {
		defer func() {
			m.mu.Lock()
			j.running = false
			m.wakeChangedLocked()
			if j.sendDone != nil {
				close(j.sendDone)
			}
			m.mu.Unlock()
		}()
		m.sendJob(j)
	})
}

func (m *jobs) sendJob(j *job) {
	defer os.RemoveAll(j.dir)
	if j.updatePackage == nil {
		plan, err := m.tree.plan(j.ctx, j.refs)
		if j.plan != nil && (err != nil || !j.plan.sameSnapshot(plan)) && j.ctx.Err() == nil {
			err = errSourceChanged
		}
		if err != nil {
			m.finish(j, err, "")
			m.reportFetchFailure(j, err)
			return
		}
		m.mu.Lock()
		if j.plan == nil {
			j.plan, j.Bytes = plan, plan.Bytes
		}
		err = m.persistJobLocked(j)
		m.mu.Unlock()
		if err != nil {
			m.finish(j, err, "")
			m.reportFetchFailure(j, err)
			return
		}
	}
	attempt, err := m.sendRoutes(j)
	if err != nil {
		m.reportFetchFailure(j, err)
		m.notify(j.Peer, "end", jobRequest{ID: j.ID, Attempt: attempt})
	}
	m.finish(j, err, "")
}

func (m *jobs) reportFetchFailure(j *job, err error) {
	if j.Kind == "serve" {
		if errors.Is(err, errSourceChanged) && j.resumeID != "" {
			m.notify(j.Peer, "fetch-source-changed", j.remoteID)
			return
		}
		m.notify(j.Peer, "fetch-error", j.remoteID)
	}
}

var (
	errDestinationData    = errors.New(destinationDataIssue)
	errDirectHostingSetup = errors.New(directSetupIssue)
)

func (m *jobs) sendAttempt(j *job, setup context.Context, s *session, fellBack, destinationHosted bool, prepared *directCandidate, allowSwitch bool, stats *attemptStats) (string, error) {
	if err := j.ctx.Err(); err != nil {
		return "", err
	}
	if j.Kind == "serve" && !m.store.snapshot().Peers[j.Peer].Read {
		return "", errors.New("full read access was revoked")
	}
	if j.requestedBy != "" && !m.store.snapshot().Peers[j.requestedBy].Read {
		return "", errors.New("full read access was revoked")
	}
	ctx, cancel := context.WithCancel(j.ctx)
	defer cancel()
	req := offer{ID: j.ID, Attempt: randomID(), Name: j.Name, Code: freshCode(), Bytes: j.Bytes, FellBack: fellBack, Resume: j.resumeOffer()}
	req.DestinationHosted = destinationHosted
	m.mu.Lock()
	req.RouteNote = j.RouteNote
	if fellBack {
		req.FallbackReason = j.FallbackReason
	}
	m.mu.Unlock()
	if j.updatePackage != nil {
		req.Update = &j.updatePackage.proof
	}
	if j.Kind == "serve" {
		req.Fetch = j.remoteID
	} else if j.updatePackage == nil {
		req.SaveID = j.continuation()
		if j.requestedBy != "" {
			req.SaveID = j.saveKey
		}
	}
	cfg := m.store.snapshot().Relay
	base := 0
	wireRoute := s.route
	offered := false
	if prepared != nil {
		req.Attempt, req.Password = prepared.request.Attempt, prepared.endpoint.Password
		req.DestinationHosted, req.PreparedSender = prepared.destinationHosted, !prepared.destinationHosted
		if req.PreparedSender {
			if !m.claimDirectSender(prepared) {
				return "", errDirectSenderSetup
			}
			req.Port = prepared.endpoint.Port
		}
		cfg, wireRoute = prepared.relay, relayRoute
	} else if destinationHosted {
		request := jobRequest{ID: req.ID, Attempt: req.Attempt}
		defer func() {
			if !offered {
				cleanup, stop := context.WithTimeout(m.ctx, 2*time.Second)
				defer stop()
				_ = s.call(cleanup, "abort", request, nil)
			}
		}()
		prep, stop := context.WithTimeout(setup, 6*time.Second)
		var endpoint directReceiveEndpoint
		err := s.call(prep, "prepare-direct-receive", request, &endpoint)
		stop()
		if err != nil {
			if err == peerError("unsupported peer operation") {
				return "", err
			}
			return "", errDirectHostingSetup
		}
		host, _, err := net.SplitHostPort(s.conn.RemoteAddr().String())
		if err != nil || endpoint.Port < 1 || endpoint.Port > 65535 || !validHex(endpoint.Password, 32) {
			return "", errDestinationData
		}
		cfg = relayConfig{Address: net.JoinHostPort(host, strconv.Itoa(endpoint.Port)), Password: endpoint.Password}
		if !directDataReachable(setup, cfg.Address, cfg.Password) {
			return "", errDestinationData
		}
		req.Password = cfg.Password
		wireRoute = relayRoute // Croc dials the private listener on the destination.
	} else if s.route == directRoute {
		var err error
		base, err = chooseCrocPort()
		if err != nil {
			return "", errDirectSenderSetup
		}
		req.Password = randomID()
		cfg = relayConfig{Password: req.Password}
	} else if cfg.Address != "" {
		cfg.Address = s.conn.RemoteAddr().String()
	}
	m.connectTransfer(j, s.route, fellBack)
	work := filepath.Join(j.dir, req.Attempt)
	var payload atomic.Bool
	spec := crocSpec{
		Binary: m.binary, Work: work, Code: req.Code, Route: wireRoute, Relay: cfg,
		Port: base, Progress: func(p crocProgress) {
			if p.payload > 0 || p.payload < 0 && p.transferred > p.resumed {
				payload.Store(true)
			}
			m.transferProgress(j, s.route, p)
		},
		Path: func(path crocPath) {
			// Croc reports this socket after moving a chunk. The process may
			// exit before its next periodic byte counter reaches the GUI.
			payload.Store(true)
			if !req.PreparedSender {
				m.senderPath(j, wireRoute, path)
			}
		},
		NativeP2P: s.route == relayRoute, ManagedDirect: s.route == directRoute,
		Transport: func(mode string) { m.recordTransport(j, s.route, mode) },
	}
	var p *crocProcess
	var err error
	if j.updatePackage != nil {
		spec.Source = j.updatePackage.source
		p, err = startCroc(ctx, spec)
	} else {
		p, err = m.startSourceWorker(ctx, j, spec)
	}
	if err != nil {
		return "", err
	}
	defer func() { cancel(); <-p.done; stats.payload = payload.Load(); _ = os.RemoveAll(work) }()
	if s.route == directRoute && !destinationHosted && prepared == nil {
		req.Port, err = localCrocReady(setup, p, base, req.Password)
		if err != nil {
			if errors.Is(err, errSourceChanged) {
				return "", err
			}
			return "", errDirectSenderSetup
		}
	}
	offerCtx, stop := context.WithTimeout(setup, 12*time.Second)
	err = s.call(offerCtx, "offer", req, nil)
	stop()
	if err != nil {
		if destinationHosted && err == peerError("destination file listener expired") {
			return "", errDirectHostingSetup
		}
		if errors.As(err, new(peerError)) {
			return "", err
		}
		return req.Attempt, fmt.Errorf("%w: %v", errCrocTransport, err) // The offer may have arrived.
	}
	offered = true
	if prepared != nil {
		prepared.used = true
	}
	m.mu.Lock()
	if j.State == "connecting" && j.ctx.Err() == nil {
		j.State = "transferring"
	}
	m.mu.Unlock()
	mapped := make(map[netip.Addr]string)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	processDone := p.done
	var senderErr error
	probeCtx, stopProbe := context.WithCancel(ctx)
	defer stopProbe()
	var switchReady <-chan *directCandidate
	var probeDone <-chan struct{}
	defer func() {
		stopProbe()
		if probeDone != nil {
			<-probeDone
		}
	}()
	var finalTimer <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return req.Attempt, ctx.Err()
		case candidate := <-switchReady:
			if !m.relayCarriesPayload(j) {
				m.releaseDirectCandidate(candidate)
				switchReady, probeDone = nil, nil
				continue
			}
			stats.next = candidate
			return req.Attempt, errDirectSwitch
		case <-processDone:
			senderErr = p.err
			if errors.Is(senderErr, errCrocTransport) {
				stats.failedAt = time.Now()
			}
			if senderErr != nil && !errors.Is(senderErr, errCrocTransport) {
				return req.Attempt, senderErr
			}
			processDone = nil
			stopProbe()
			switchReady = nil
			finalTimer = time.After(15 * time.Second)
		case <-finalTimer:
			if senderErr != nil {
				return req.Attempt, senderErr
			}
			return req.Attempt, fmt.Errorf("%w: did not receive the destination's completion confirmation", errCrocTransport)
		case <-ticker.C:
			var result receiveResult
			request := m.sourceStatus(j, req.Attempt)
			poll, stop := context.WithTimeout(ctx, 4*time.Second)
			err := m.links.call(poll, j.Peer, "status", request, &result)
			stop()
			if err != nil {
				continue
			}
			if processDone == nil && senderErr == nil && result.State == "transferring" {
				// The receiver may still be verifying a resumed file.
				finalTimer = time.After(15 * time.Second)
			}
			if result.PayloadStarted {
				payload.Store(true)
			}
			m.recordReceiverPath(j, s.route, result, mapped)
			if allowSwitch && s.route == relayRoute && processDone != nil && result.CanHandoff && result.State == "transferring" &&
				probeDone == nil && payload.Load() && m.relayCarriesPayload(j) {
				switchReady, probeDone = m.watchDirectCandidate(probeCtx, j, req.Attempt)
			}
			if result.State != "transferring" {
				current := m.sourceStatus(j, req.Attempt)
				if request.FallbackReason != current.FallbackReason || request.FellBack != current.FellBack ||
					request.NativeP2PIssue != current.NativeP2PIssue ||
					!slices.Equal(request.SourceAdapters, current.SourceAdapters) {
					m.reportSourcePath(j, req.Attempt)
				}
			}
			switch result.State {
			case "complete":
				return req.Attempt, nil
			case "failed", "cancelled":
				if result.Message == "" {
					result.Message = "the receiving device stopped the transfer"
				}
				if result.Retryable != nil && *result.Retryable ||
					result.Retryable == nil && result.State == "failed" && result.Message == errLegacyCrocExit {
					if stats.failedAt.IsZero() {
						stats.failedAt = time.Now()
					}
					return req.Attempt, fmt.Errorf("%w: %s", errCrocTransport, result.Message)
				}
				return req.Attempt, errors.New(result.Message)
			}
		}
	}
}

// Short transfers may complete before the receiver's first status response.
// Send any newly learned source adapters back for its history row.
func (m *jobs) reportSourcePath(j *job, attempt string) {
	request := m.sourceStatus(j, attempt)
	if len(request.SourceAdapters) == 0 && !request.FellBack && request.NativeP2PIssue == "" {
		return
	}
	ctx, cancel := context.WithTimeout(j.ctx, 2*time.Second)
	defer cancel()
	_ = m.links.call(ctx, j.Peer, "status", request, nil)
}

func (m *jobs) receiveOffer(s *session, req offer) error {
	if !validHex(req.ID, 32) || !validHex(req.Attempt, 32) || !validCode(req.Code) ||
		req.Name == "" || len(req.Name) > 1200 || req.Bytes < 0 ||
		(req.Fetch != "" && !validHex(req.Fetch, 32)) ||
		(req.Resume != nil && (!req.Resume.valid() || req.Update != nil)) {
		return errors.New("invalid file offer")
	}
	var pkg *peerUpdatePackage
	if req.Update != nil {
		if !m.store.snapshot().Peers[s.peer].Update {
			return errRemoteUpdateDenied
		}
		manifest, err := verifyUpdateManifest(*req.Update)
		if err != nil {
			return err
		}
		archive, err := manifest.archive(packageLabel())
		if err != nil || archive.Size != req.Bytes || req.Fetch != "" ||
			!newerRelease(releaseinfo.Version, manifest.Version) {
			return errors.New("the offer is not a newer verified update for this device")
		}
		pkg = &peerUpdatePackage{version: manifest.Version, archive: archive}
	}
	cfg := m.store.snapshot().Relay
	var endpoint string
	if req.DestinationHosted {
		if s.route != directRoute || req.PreparedSender || req.Port != 0 || !validHex(req.Password, 32) {
			return errors.New("invalid destination-hosted file offer")
		}
	} else if s.route == directRoute {
		if req.Port < 1 || req.Port > 65535 || !validHex(req.Password, 32) {
			return errors.New("invalid direct file endpoint")
		}
		host, _, err := net.SplitHostPort(s.conn.RemoteAddr().String())
		if err != nil {
			return errors.New(directUnavailable)
		}
		endpoint = net.JoinHostPort(host, strconv.Itoa(req.Port))
		cfg = relayConfig{Password: req.Password}
		if !directDataReachable(m.ctx, endpoint, req.Password) {
			if req.Fetch != "" {
				m.mu.Lock()
				if fetch := m.items[req.Fetch]; fetch != nil && fetch.Kind == "fetch" && fetch.Peer == s.peer && !terminal(fetch.State) {
					fetch.FallbackReason = directPayloadIssue
				}
				m.mu.Unlock()
			}
			return errors.New(directUnavailable)
		}
	} else if req.PreparedSender {
		return errors.New("sender hosting requires direct TCP")
	} else if cfg.Address != "" {
		cfg.Address = s.conn.RemoteAddr().String()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	peer, paired := m.store.snapshot().Peers[s.peer]
	if !paired || m.closing {
		return errors.New("device is no longer paired")
	}
	if pkg != nil && !peer.Update {
		return errRemoteUpdateDenied
	}
	key := remoteKey{s.peer, req.ID}
	j := m.remote[key]
	if j != nil && j.attempt != nil && j.attempt.id == req.Attempt {
		return nil
	}
	listenerKey := remoteKey{s.peer, req.Attempt}
	var prepared *directReceive
	if req.DestinationHosted {
		prepared = m.directReceives[listenerKey]
		if prepared == nil || prepared.job != req.ID || prepared.Password != req.Password || prepared.ctx.Err() != nil {
			return errors.New("destination file listener expired")
		}
		endpoint = prepared.address
		cfg = relayConfig{Password: prepared.Password}
	}
	if j == nil {
		if pkg != nil {
			if err := m.updateReadyLocked(); err != nil {
				return err
			}
		}
		if req.Fetch != "" {
			j = m.items[req.Fetch]
			if j == nil || j.Peer != s.peer || j.Kind != "fetch" || terminal(j.State) ||
				(j.remoteID != "" && j.remoteID != req.ID) {
				return errors.New("fetch is no longer pending")
			}
			if req.Resume != nil && (req.Resume.ID != j.continuation() || req.Resume.Controller != "") {
				return errors.New("the offered selection does not match this fetch")
			}
		} else {
			var err error
			j, err = m.newLocked(s.peer, "receive", req.Name, "connecting")
			if err != nil {
				return err
			}
		}
		j.remoteID = req.ID
		j.updatePackage = pkg
		m.remote[key] = j
	}
	if (j.updatePackage == nil) != (pkg == nil) || pkg != nil &&
		(j.updatePackage.version != pkg.version || j.updatePackage.archive != pkg.archive) {
		return errors.New("transfer ID is already in use by a different package")
	}
	if (j.Kind != "receive" && j.Kind != "fetch") || j.ctx.Err() != nil {
		return errors.New("transfer is no longer pending")
	}
	if j.Kind == "fetch" && req.Resume != nil && (req.Resume.ID != j.continuation() || req.Resume.Controller != "") {
		return errors.New("the offered selection does not match this fetch")
	}
	if j.attempt != nil {
		if !j.attempt.finished() {
			return errors.New("the previous transfer attempt is still active")
		}
	}
	destination := m.store.snapshot().ReceiveDir
	if pkg != nil {
		destination = j.dir
	} else if j.Kind == "fetch" {
		if err := m.bindPlacementLocked(j, m.store.id, s.peer, j.continuation(), destination, req.Resume); err != nil {
			return err
		}
	} else if validHex(req.SaveID, 32) {
		origin := s.peer
		if req.Resume != nil && req.Resume.Controller != "" {
			origin = req.Resume.Controller
		}
		if m.store.snapshot().Peers[origin].ID != "" {
			if err := m.bindPlacementLocked(j, origin, s.peer, req.SaveID, destination, req.Resume); err != nil {
				return err
			}
		}
	}
	if p := m.placements[j.saveKey]; p != nil {
		destination = p.Default
	}
	ctx, cancel := context.WithCancel(j.ctx)
	if prepared != nil {
		delete(m.directReceives, listenerKey)
		prepared.expiry.Stop()
		context.AfterFunc(ctx, prepared.cancel)
	}
	a := &receiveAttempt{id: req.Attempt, ctx: ctx, cancel: cancel, done: make(chan struct{}), destinationHosted: req.DestinationHosted}
	fellBack := s.route == relayRoute && (req.FellBack || j.Route == directRoute)
	j.State, j.Route, j.Percent, j.Bytes, j.attempt = "transferring", s.route, -1, req.Bytes, a
	m.wakeChangedLocked()
	if req.Resume != nil {
		j.resumeID = req.Resume.ID
		j.receiveKey = stageKey(j.Peer, req.Resume.ID)
	}
	j.Transferred, j.Resumed = nil, 0
	j.transferPath, j.meter = transferPath{FellBack: fellBack}, payloadMeter{}
	if len(req.RouteNote) <= 160 {
		j.RouteNote = req.RouteNote
	}
	if fellBack && len(req.FallbackReason) <= 160 {
		j.FallbackReason = req.FallbackReason
	}
	_ = m.persistJobLocked(j)
	m.workerLocked(func() { m.runReceive(j, a, s.route, cfg, endpoint, req, destination) })
	return nil
}

func directDataReachable(ctx context.Context, endpoint, password string) bool {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cfg := relayConfig{Address: endpoint, Password: password}
	c, ports, err := joinRelay(ctx, cfg, "crocgui-data-probe-"+randomID())
	if err != nil {
		return false
	}
	_ = c.Close()
	host, _, _ := net.SplitHostPort(endpoint)
	portList := strings.Split(ports, ",")
	if len(portList) == 0 || len(portList) > 16 {
		return false
	}
	dialer := net.Dialer{Timeout: time.Second}
	for _, port := range portList {
		address := net.JoinHostPort(host, port)
		if !validRelayAddress(address) {
			return false
		}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err != nil {
			return false
		}
		_ = conn.Close()
	}
	return true
}

func (m *jobs) runReceive(j *job, a *receiveAttempt, via route, cfg relayConfig, endpoint string, req offer, destination string) {
	path, err := m.receivePayload(j, a, via, cfg, endpoint, req, destination)
	m.mu.Lock()
	defer m.mu.Unlock()
	defer m.wakeChangedLocked()
	defer close(a.done)
	defer a.cancel()
	switch {
	case err == nil:
		a.result.State = "complete"
		a.result.Resumed = new(j.Resumed)
		m.finishLocked(j, nil, path)
	case a.ctx.Err() != nil:
		a.result.State = "cancelled"
		if !terminal(j.State) {
			j.State, j.Percent = "waiting", -1
		}
	default:
		a.result.State, a.result.Message = "failed", err.Error()
		a.result.Retryable = new(errors.Is(err, errCrocTransport))
		if !terminal(j.State) {
			j.State, j.Message = "waiting", err.Error()
		}
	}
	if a.result.State != "complete" && !terminal(j.State) {
		time.AfterFunc(90*time.Second, func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if j.attempt == a && j.State == "waiting" {
				m.finishLocked(j, errors.New("the sender disconnected before retrying"), "")
			}
		})
	}
}

func (m *jobs) receivePayload(j *job, a *receiveAttempt, via route, cfg relayConfig, endpoint string, req offer, destination string) (string, error) {
	m.mu.Lock()
	existing := m.placements[j.saveKey]
	if existing != nil && existing.Current != "" && existing.Commit == nil {
		path := existing.Path
		m.mu.Unlock()
		return path, nil
	}
	m.mu.Unlock()
	if err := os.MkdirAll(destination, 0700); err != nil {
		return "", errors.New("the receive folder is unavailable")
	}
	var dir string
	var saved *retainedReceive
	var reused, discard bool
	if req.Resume != nil {
		var err error
		saved, reused, err = m.claimReceive(j, req, destination)
		if err != nil {
			return "", err
		}
		if saved.Complete {
			return saved.Published, nil
		}
		defer func() { m.releaseReceive(saved, discard) }()
		dir = saved.Directory
	} else {
		var err error
		dir, err = os.MkdirTemp(destination, incomingPrefix)
		if err != nil {
			return "", errors.New("unable to create a temporary receive folder")
		}
		record := ""
		defer func() {
			if err := os.RemoveAll(dir); err == nil && record != "" {
				_ = os.Remove(record)
			}
		}()
		if err = makePrivateDir(dir); err != nil {
			return "", errors.New("unable to protect the temporary receive folder")
		}
		record, err = recordIncoming(m.work, dir, randomID())
		if err != nil {
			return "", errors.New("unable to track the temporary receive folder")
		}
		if err = os.Mkdir(filepath.Join(dir, "inbox"), 0700); err != nil {
			return "", errors.New("unable to create the temporary receive folder")
		}
	}
	inbox := filepath.Join(dir, "inbox")
	if info, err := os.Lstat(inbox); err != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return "", errors.New("the private receive folder is unavailable")
	}
	work := filepath.Join(j.dir, a.id)
	defer os.RemoveAll(work)
	wireRoute := via
	if req.PreparedSender {
		wireRoute, cfg.Address = relayRoute, endpoint
	}
	p, err := startCroc(a.ctx, crocSpec{
		Binary: m.binary, Work: work, Code: req.Code, VerifyResume: reused,
		Route: wireRoute, Relay: cfg, Endpoint: endpoint, Output: inbox, ManagedDirect: via == directRoute,
		Progress:  func(p crocProgress) { m.transferProgress(j, via, p) },
		Path:      func(path crocPath) { m.receiverPath(j, a, via, path) },
		Transport: func(mode string) { m.recordTransport(j, via, mode) },
	})
	if err != nil {
		return "", err
	}
	<-p.done
	if p.err != nil {
		discard = errors.Is(p.err, errInvalidRetainedPayload)
		return "", p.err
	}
	payload := filepath.Join(inbox, "payload")
	if err := validatePayload(payload, req.Bytes); err != nil {
		discard = true
		return "", err
	}
	if j.updatePackage != nil {
		if err := j.updatePackage.archive.verifyFile(filepath.Join(payload, packageLabel()+".zip")); err != nil {
			return "", err
		}
	}
	var stamp string
	if existing != nil {
		stamp, err = placementStamp(a.ctx, payload)
		if err != nil {
			return "", err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if a.ctx.Err() != nil || j.ctx.Err() != nil || m.store.snapshot().Peers[j.Peer].ID == "" {
		return "", context.Canceled
	}
	if j.updatePackage != nil && !m.store.snapshot().Peers[j.Peer].Update {
		return "", errRemoteUpdateDenied
	}
	if existing != nil {
		path, err := m.acceptPlacementLocked(j, payload, stamp)
		if err != nil {
			return "", err
		}
		if saved != nil {
			saved.Published, saved.Complete = path, true
			_ = writePrivateJSON(m.stageRecordPath(j.receiveKey), saved)
			_ = removeOwnedReceive(saved)
		}
		m.finishLocked(j, nil, path)
		return path, nil
	}
	name := time.Now().Format("2006-01-02 150405") + " - " + j.ID[:8]
	published := filepath.Join(destination, name)
	if saved != nil {
		if saved.Published == "" {
			saved.Published = published
			if err := writePrivateJSON(m.stageRecordPath(j.receiveKey), saved); err != nil {
				saved.Published = ""
				return "", errors.New("unable to record the destination before publishing")
			}
		}
		published = saved.Published
	}
	if err := publishPayload(payload, published); err != nil {
		return "", errors.New("unable to publish files in the receive folder")
	}
	// Publication and the successful state share the lock with cancellation.
	if saved != nil {
		saved.Complete = true
		_ = writePrivateJSON(m.stageRecordPath(j.receiveKey), saved)
		// Keep the completion receipt for retries after a lost acknowledgement.
		_ = removeOwnedReceive(saved)
	}
	m.finishLocked(j, nil, published)
	return published, nil
}

func validatePayload(path string, size int64) error {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("croc did not produce the expected transfer folder")
	}
	var n int64
	count := 0
	err = filepath.WalkDir(path, func(path string, item fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		count++
		if count > maxTreeEntries+1 || protectedName(item.Name()) ||
			item.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return errors.New("received folder contains an unsupported entry")
		}
		if !item.IsDir() {
			info, err := item.Info()
			if err != nil || !info.Mode().IsRegular() || info.Size() > size-n {
				return errors.New("received file sizes do not match the offer")
			}
			n += info.Size()
		}
		return nil
	})
	if err != nil || n != size {
		return errors.New("received files do not match the offer")
	}
	return nil
}

func (m *jobs) remoteAttempt(id, method string, req jobRequest) (receiveResult, error) {
	m.mu.Lock()
	if method == "abort" {
		key := remoteKey{id, req.Attempt}
		if prepared := m.directReceives[key]; prepared != nil && prepared.job == req.ID {
			m.discardDirectReceiveLocked(key, prepared)
		}
	}
	j := m.remote[remoteKey{id, req.ID}]
	if j == nil || (j.Kind != "fetch" && j.Kind != "receive") {
		m.mu.Unlock()
		return receiveResult{}, nil
	}
	a := j.attempt
	if a == nil || (req.Attempt != "" && a.id != req.Attempt) {
		m.mu.Unlock()
		return receiveResult{}, nil
	}
	if req.Attempt == a.id {
		j.SourceAdapters = addAdapters(j.SourceAdapters, req.SourceAdapters...)
		if j.Route == relayRoute && j.NativeP2PIssue == "" && len(req.NativeP2PIssue) <= 160 {
			j.NativeP2PIssue = req.NativeP2PIssue
		}
		if req.FellBack && j.Route == relayRoute {
			j.FellBack = true
			if req.FallbackReason != "" && len(req.FallbackReason) <= 160 {
				j.FallbackReason = req.FallbackReason
			}
		}
	}
	if method == "end" && !terminal(j.State) {
		m.finishLocked(j, errors.New("the sending device could not finish this transfer"), "")
	}
	if method == "abort" {
		a.cancel()
		m.mu.Unlock()
		select {
		case <-a.done:
		case <-time.After(6 * time.Second):
			return receiveResult{}, errors.New("the previous transfer did not stop")
		}
		m.mu.Lock()
	}
	result := a.result
	result.NativeP2PIssue = j.NativeP2PIssue
	result.CanHandoff = j.receiveKey != "" && j.updatePackage == nil
	if result.State == "" {
		result.State = "transferring"
	}
	m.mu.Unlock()
	return result, nil
}

func (m *jobs) remoteCancel(peerID, id, method string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.items[id]
	if j == nil || j.Peer != peerID {
		j = m.remote[remoteKey{peerID, id}]
	}
	if j == nil || j.Kind == "copy" || terminal(j.State) {
		return
	}
	if method != "cancel" {
		if j.Kind == "fetch" && j.ID == id {
			err := fmt.Errorf("the source could not prepare or transfer the selection")
			if method == "fetch-source-changed" {
				err = errSourceChanged
			} else if j.FallbackReason == directPayloadIssue {
				err = errors.New("the source's direct file-data TCP ports were unreachable")
			}
			m.finishLocked(j, err, "")
		}
	} else {
		m.cancelLocked(j)
	}
}
