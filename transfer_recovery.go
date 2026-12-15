package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"
)

const directRecoveryTime = 30 * time.Second
const directStableTime = 10 * time.Second

var errDirectSwitch = errors.New("direct file-data ports are ready")

type attemptStats struct {
	payload  bool
	failedAt time.Time
	next     *directCandidate
}

func directRetryable(err error) bool {
	return errors.Is(err, errCrocTransport) || errors.Is(err, errDirectSenderSetup) ||
		errors.Is(err, errDirectHostingSetup) || errors.Is(err, errDestinationData) ||
		err == peerError(directUnavailable) || err == peerError("unsupported peer operation")
}

func (m *jobs) routeNote(j *job, note, fallback string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j.RouteNote, j.FallbackReason, j.Message = note, fallback, ""
}

func (m *jobs) sendRoutes(j *job) (string, error) {
	session := m.links.current(j.Peer, "")
	if session == nil {
		return "", errors.New("device is offline")
	}
	if session.route == relayRoute {
		return m.sendRelay(j, session, false)
	}
	var stats attemptStats
	destination := false
	id, err := m.sendAttempt(j, j.ctx, session, false, destination, nil, false, &stats)
	fallback := "Source file-data TCP ports unreachable"
	if errors.Is(err, errDirectSenderSetup) {
		fallback = errDirectSenderSetup.Error()
	}
	if directRetryable(err) && !stats.payload && j.ctx.Err() == nil && session.alive() {
		complete, stopErr := m.settleAttempt(j, j.ctx, session, id, directRoute)
		if complete || stopErr != nil && !directRetryable(stopErr) {
			return id, stopErr
		}
		if stopErr != nil {
			return m.afterDirect(j, id, stopErr, stats, destination, fallback, true)
		}
		m.routeNote(j, "Trying destination-hosted Direct TCP", "")
		destination = true
		stats = attemptStats{}
		id, err = m.sendAttempt(j, j.ctx, session, false, destination, nil, false, &stats)
		switch {
		case errors.Is(err, errDirectHostingSetup):
			fallback += " · " + directSetupIssue
		case errors.Is(err, errDestinationData):
			fallback += " · " + destinationDataIssue
		case err != peerError("unsupported peer operation"):
			fallback += " · Destination-hosted Direct TCP unavailable"
		}
	}
	return m.afterDirect(j, id, err, stats, destination, fallback, true)
}

func (m *jobs) afterDirect(j *job, id string, err error, stats attemptStats, destination bool, fallback string, allowSwitch bool) (string, error) {
	if err == nil || j.ctx.Err() != nil || !directRetryable(err) {
		return id, err
	}
	hasRelay := m.store.snapshot().Relay.Address != ""
	if hasRelay {
		m.links.forceRelay(j.Peer)
		go m.notify(j.Peer, "relay-wake", nil)
	}
	if stats.payload {
		failed := stats.failedAt
		if failed.IsZero() {
			failed = time.Now()
		}
		ctx, cancel := context.WithDeadline(j.ctx, failed.Add(directRecoveryTime))
		m.routeNote(j, "Direct TCP interrupted · Trying to reconnect", "")
		id, err = m.recoverDirect(j, ctx, id, err, destination)
		cancel()
		if err == nil || j.ctx.Err() != nil || !directRetryable(err) {
			return id, err
		}
		fallback = "Direct TCP did not recover"
	}
	if !hasRelay {
		return id, err
	}
	ctx, cancel := context.WithTimeout(j.ctx, 40*time.Second)
	via, waitErr := m.links.waitRoute(ctx, j.Peer, relayRoute)
	cancel()
	if waitErr != nil {
		return id, fmt.Errorf("%s. The relay could not reach the device: %w", fallback, waitErr)
	}
	complete, stopErr := m.settleAttempt(j, j.ctx, via, id, directRoute)
	if complete || stopErr != nil {
		return id, stopErr
	}
	m.routeNote(j, "Resuming through the relay", fallback)
	return m.sendRelayWithSwitch(j, via, true, allowSwitch)
}

func (m *jobs) recoverDirect(j *job, ctx context.Context, id string, lastErr error, destination bool) (string, error) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if session := m.links.current(j.Peer, directRoute); session != nil {
			complete, err := m.settleAttempt(j, ctx, session, id, directRoute)
			if complete || err != nil && !directRetryable(err) {
				return id, err
			}
			if err == nil {
				id = ""
				for _, reverse := range []bool{destination, !destination} {
					if ctx.Err() != nil || !session.alive() {
						break
					}
					var stats attemptStats
					m.routeNote(j, "Resuming over Direct TCP", "")
					id, lastErr = m.sendAttempt(j, ctx, session, false, reverse, nil, false, &stats)
					if lastErr == nil || !directRetryable(lastErr) || stats.payload {
						return id, lastErr
					}
					complete, err = m.settleAttempt(j, ctx, session, id, directRoute)
					if complete || err != nil && !directRetryable(err) {
						return id, err
					}
					if err != nil {
						break // The next session must settle this attempt first.
					}
					id = ""
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return id, lastErr
}

func (m *jobs) settleAttempt(j *job, ctx context.Context, s *session, id string, oldRoute route) (bool, error) {
	if id == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	var result receiveResult
	err := s.call(ctx, "abort", m.sourceStatus(j, id), &result)
	if err != nil {
		// A new offer still needs an acknowledged stop on some route.
		return false, fmt.Errorf("%w: could not confirm the previous attempt stopped: %v", errCrocTransport, err)
	}
	if result.State == "complete" {
		m.recordReceiverPath(j, oldRoute, result, make(map[netip.Addr]string))
		m.reportSourcePath(j, id)
		return true, nil
	}
	if result.State == "failed" && result.Retryable != nil && !*result.Retryable {
		return false, errors.New(result.Message)
	}
	return false, nil
}

func (m *jobs) sendRelay(j *job, s *session, fellBack bool) (string, error) {
	return m.sendRelayWithSwitch(j, s, fellBack, true)
}

func (m *jobs) sendRelayWithSwitch(j *job, s *session, fellBack, allowSwitch bool) (string, error) {
	var stats attemptStats
	id, err := m.sendAttempt(j, j.ctx, s, fellBack, false, nil, allowSwitch, &stats)
	if !errors.Is(err, errDirectSwitch) {
		return id, err
	}
	candidate := stats.next
	defer m.releaseDirectCandidate(candidate)
	complete, stopErr := m.settleAttempt(j, j.ctx, candidate.session, id, relayRoute)
	if !complete && directRetryable(stopErr) {
		m.links.forceRelay(j.Peer)
		go m.notify(j.Peer, "relay-wake", nil)
		ctx, cancel := context.WithTimeout(j.ctx, 40*time.Second)
		via, err := m.links.waitRoute(ctx, j.Peer, relayRoute)
		cancel()
		if err == nil {
			complete, stopErr = m.settleAttempt(j, j.ctx, via, id, relayRoute)
		}
	}
	if complete || stopErr != nil {
		return id, stopErr
	}
	m.routeNote(j, "Relay → Direct TCP", "")
	stats = attemptStats{}
	setup, cancel := context.WithTimeout(j.ctx, 12*time.Second)
	id, err = m.sendAttempt(j, setup, candidate.session, false, candidate.destinationHosted, candidate, false, &stats)
	cancel()
	if err != nil {
		// Release candidate ports before waiting for another route.
		m.releaseDirectCandidate(candidate)
	}
	return m.afterDirect(j, id, err, stats, candidate.destinationHosted, "Switch to Direct TCP failed", false)
}

type directProbeRequest struct {
	ID      string `json:"id"`
	Attempt string `json:"attempt"`
	directReceiveEndpoint
}

type directCandidate struct {
	session           *session
	request           jobRequest
	endpoint          directReceiveEndpoint
	relay             relayConfig
	destinationHosted bool
	used              bool
	released          bool
}

func (m *jobs) relayCarriesPayload(j *job) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return j.PayloadTransport == "croc-relay" || j.PayloadTransport == "derp"
}

func (m *jobs) probeDirectSender(s *session, req directProbeRequest) (bool, error) {
	if s.route != directRoute || !validHex(req.ID, 32) || !validHex(req.Attempt, 32) ||
		!validHex(req.Password, 32) || req.Port < 1 || req.Port > 65535 {
		return false, errors.New("invalid direct file probe")
	}
	m.mu.Lock()
	j := m.remote[remoteKey{s.peer, req.ID}]
	active := j != nil && j.Route == relayRoute && j.receiveKey != "" && j.attempt != nil &&
		j.attempt.id == req.Attempt && !j.attempt.finished() && !terminal(j.State)
	m.mu.Unlock()
	if !active {
		return false, nil
	}
	host, _, err := net.SplitHostPort(s.conn.RemoteAddr().String())
	if err != nil {
		return false, nil
	}
	return directDataReachable(m.ctx, net.JoinHostPort(host, strconv.Itoa(req.Port)), req.Password), nil
}

func (m *jobs) watchDirectCandidate(ctx context.Context, j *job, attempt string) (<-chan *directCandidate, <-chan struct{}) {
	ready, done := make(chan *directCandidate), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for ctx.Err() == nil {
			if s := m.links.current(j.Peer, directRoute); s != nil && m.relayCarriesPayload(j) {
				for _, reverse := range []bool{false, true} {
					candidate := m.stableDirectCandidate(ctx, s, j, attempt, reverse)
					if candidate == nil {
						continue
					}
					if m.relayCarriesPayload(j) {
						select {
						case ready <- candidate:
							return
						case <-ctx.Done():
						}
					}
					m.releaseDirectCandidate(candidate)
				}
			}
			select {
			case <-ctx.Done():
			case <-ticker.C:
			}
		}
	}()
	return ready, done
}

func (m *jobs) stableDirectCandidate(ctx context.Context, s *session, j *job, attempt string, reverse bool) *directCandidate {
	request := jobRequest{ID: j.ID, Attempt: randomID(), PrepareHandoff: true}
	candidate := &directCandidate{session: s, request: request, destinationHosted: reverse}
	hostAddr := s.conn.LocalAddr()
	if reverse {
		hostAddr = s.conn.RemoteAddr()
	}
	host, _, err := net.SplitHostPort(hostAddr.String())
	if err != nil || ctx.Err() != nil {
		return nil
	}
	if reverse {
		probe, stop := context.WithTimeout(ctx, 6*time.Second)
		err = s.call(probe, "prepare-direct-receive", request, &candidate.endpoint)
		stop()
	} else {
		candidate.endpoint, err = m.prepareDirectReceive(s, request)
	}
	if err != nil {
		return nil
	}
	if candidate.endpoint.Port < 1 || candidate.endpoint.Port > 65535 || !validHex(candidate.endpoint.Password, 32) {
		m.releaseDirectCandidate(candidate)
		return nil
	}
	candidate.relay = relayConfig{Address: net.JoinHostPort(host, strconv.Itoa(candidate.endpoint.Port)), Password: candidate.endpoint.Password}
	probe := func() bool {
		if !s.alive() || ctx.Err() != nil || m.links.current(j.Peer, directRoute) != s {
			return false
		}
		if reverse {
			return directDataReachable(ctx, candidate.relay.Address, candidate.relay.Password)
		}
		call, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		var ok bool
		err := s.call(call, "probe-direct-sender", directProbeRequest{
			ID: j.ID, Attempt: attempt, directReceiveEndpoint: candidate.endpoint,
		}, &ok)
		return err == nil && ok
	}
	if probe() {
		timer := time.NewTimer(directStableTime)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			if probe() {
				return candidate
			}
		}
	}
	m.releaseDirectCandidate(candidate)
	return nil
}

func (m *jobs) releaseDirectCandidate(candidate *directCandidate) {
	if candidate.released {
		return
	}
	candidate.released = true
	if candidate.destinationHosted {
		if !candidate.used {
			ctx, cancel := context.WithTimeout(m.ctx, 2*time.Second)
			defer cancel()
			_ = candidate.session.call(ctx, "abort", candidate.request, nil)
		}
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	key := remoteKey{candidate.session.peer, candidate.request.Attempt}
	if listener := m.directReceives[key]; listener != nil {
		m.discardDirectReceiveLocked(key, listener)
	}
}

func (m *jobs) claimDirectSender(candidate *directCandidate) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := remoteKey{candidate.session.peer, candidate.request.Attempt}
	listener := m.directReceives[key]
	if listener == nil || listener.ctx.Err() != nil {
		return false
	}
	return listener.expiry.Stop()
}
