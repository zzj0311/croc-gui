package main

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"

	"github.com/schollz/croc/v11/src/tcp"
)

const directReceiveSetupTimeout = 25 * time.Second
const directHandoffSetupTimeout = 45 * time.Second

const (
	destinationDataIssue = "Destination file-data TCP ports unreachable"
	directSetupIssue     = "Destination could not open its file-data TCP ports"
)

type directReceiveEndpoint struct {
	Port     int    `json:"port"`
	Password string `json:"password"`
}

type directReceive struct {
	directReceiveEndpoint
	job     string
	address string
	ctx     context.Context
	cancel  context.CancelFunc
	expiry  *time.Timer
}

func (m *jobs) prepareDirectReceive(s *session, req jobRequest) (directReceiveEndpoint, error) {
	var empty directReceiveEndpoint
	addr, ok := s.conn.LocalAddr().(*net.TCPAddr)
	if s.route != directRoute || !ok || addr.IP.IsUnspecified() || !validHex(req.Attempt, 32) {
		return empty, errors.New("destination hosting requires a direct TCP control connection")
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return empty, errors.New(directSetupIssue)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closing || m.ctx.Err() != nil || m.binary == "" || m.store.snapshot().Peers[s.peer].ID == "" {
		return empty, errors.New(directSetupIssue)
	}
	key := remoteKey{s.peer, req.Attempt}
	if existing := m.directReceives[key]; existing != nil {
		if existing.job == req.ID && existing.ctx.Err() == nil {
			return existing.directReceiveEndpoint, nil
		}
		return empty, errors.New("direct file listener is no longer available")
	}
	if len(m.directReceives) >= jobLimit {
		return empty, errors.New("direct file listener queue is full")
	}
	var listeners [2]net.Listener
	for i := range listeners {
		listeners[i], err = net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			for _, l := range listeners[:i] {
				_ = l.Close()
			}
			return empty, errors.New(directSetupIssue)
		}
	}
	controlPort := listeners[0].Addr().(*net.TCPAddr).Port
	dataPort := strconv.Itoa(listeners[1].Addr().(*net.TCPAddr).Port)
	ctx, cancel := context.WithCancel(m.ctx)
	prepared := &directReceive{
		directReceiveEndpoint: directReceiveEndpoint{Port: controlPort, Password: randomID()},
		job:                   req.ID, address: net.JoinHostPort(host, strconv.Itoa(controlPort)), ctx: ctx, cancel: cancel,
	}
	m.directReceives[key] = prepared
	timeout := directReceiveSetupTimeout
	if req.PrepareHandoff {
		timeout = directHandoffSetupTimeout
	}
	prepared.expiry = time.AfterFunc(timeout, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.directReceives[key] == prepared {
			delete(m.directReceives, key)
			prepared.cancel()
		}
	})
	for _, listener := range listeners {
		m.workerLocked(func() {
			defer cancel()
			_ = tcp.RunWithListener(listener, prepared.Password, tcp.WithCtx(ctx), tcp.WithBanner(dataPort),
				tcp.WithLogLevel("error"), tcp.WithMaxRoomsOpen(16))
		})
	}
	return prepared.directReceiveEndpoint, nil
}

func (m *jobs) discardDirectReceiveLocked(key remoteKey, prepared *directReceive) {
	delete(m.directReceives, key)
	prepared.expiry.Stop()
	prepared.cancel()
}
