package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/schollz/croc/v11/src/tcp"
)

type slowRelayListener struct{ net.Listener }

func (l slowRelayListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return slowRelayConn{conn}, nil
}

type slowRelayConn struct{ net.Conn }

func (conn slowRelayConn) Write(data []byte) (int, error) {
	time.Sleep(time.Duration(len(data)) * time.Second / (512 << 10))
	return conn.Conn.Write(data)
}

func slowPayloadRelay(t *testing.T) relayConfig {
	t.Helper()
	cfg, err := startSlowPayloadRelay(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func startSlowPayloadRelay(ctx context.Context) (relayConfig, error) {
	control, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return relayConfig{}, err
	}
	payload, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		_ = control.Close()
		return relayConfig{}, err
	}
	port := strconv.Itoa(payload.Addr().(*net.TCPAddr).Port)
	password := randomID()
	for _, listener := range []net.Listener{control, slowRelayListener{payload}} {
		go func() {
			_ = tcp.RunWithListener(listener, password, tcp.WithCtx(ctx), tcp.WithBanner(port), tcp.WithLogLevel("error"))
		}()
	}
	return relayConfig{Address: control.Addr().String(), Password: password}, nil
}

func TestPackagedCopySwitchesRelayToDirectAndResumes(t *testing.T) {
	binary := integrationCroc(t)
	for _, oneWay := range []bool{true, false} {
		name := "sender hosts"
		if oneWay {
			name = "destination hosts across one-way reachability"
		}
		t.Run(name, func(t *testing.T) {
			cfg := slowPayloadRelay(t)
			controller := fixtureDevice(t, "", relayConfig{})
			source, destination := fixtureDevice(t, binary, cfg), fixtureDevice(t, binary, cfg)
			pairStores(t, controller.store, source.store, false)
			pairStores(t, controller.store, destination.store, false)
			pairStores(t, source.store, controller.store, true)
			pairStores(t, source.store, destination.store, false)
			pairStores(t, destination.store, source.store, false)
			connectFixtureDirect(t, controller, source)
			source.links.updateRelayWorkers(source.store.snapshot())
			destination.links.updateRelayWorkers(destination.store.snapshot())
			waitForRoute(t, source, destination.store.id, relayRoute)
			waitForRoute(t, destination, source.store.id, relayRoute)
			data := bytes.Repeat([]byte("0123456789abcdef"), 1<<20)
			filename := filepath.Join(t.TempDir(), "payload.bin")
			if err := os.WriteFile(filename, data, 0600); err != nil {
				t.Fatal(err)
			}
			view, err := controller.jobs.copy(source.store.id, copyRequest{
				ID: randomID(), Target: destination.store.id, Refs: []fileRef{fileReference(t, filename)},
			})
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				views := controller.jobs.views()
				if len(views) == 1 && views[0].PayloadTransport == "croc-relay" && views[0].Transferred != nil && *views[0].Transferred > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("copy did not send through the relay: %+v", views)
				}
				time.Sleep(100 * time.Millisecond)
			}
			if oneWay {
				connectFixtureOneWay(t, source, destination, false)
			} else {
				connectFixtureDirect(t, source, destination)
			}
			result := waitForJob(t, controller.jobs, view.ID, "complete")
			if result.PayloadTransport != "direct-tcp" || result.RouteNote != "Relay → Direct TCP" || result.Resumed <= 0 {
				t.Fatalf("controller missed the resumed direct switch: %+v", result)
			}
			root := destination.store.snapshot().ReceiveDir
			items, err := os.ReadDir(root)
			if err != nil || len(items) != 1 {
				t.Fatalf("expected one published folder: %v, %v", items, err)
			}
			verifyFile(t, filepath.Join(root, items[0].Name(), "payload.bin"), data)
		})
	}
}

func TestPackagedDirectRecoveryUsesLastWorkingDirection(t *testing.T) {
	binary := integrationCroc(t)
	source, dest := fixtureDevice(t, binary, relayConfig{}), fixtureDevice(t, binary, relayConfig{})
	pairStores(t, source.store, dest.store, false)
	pairStores(t, dest.store, source.store, false)
	var first atomic.Bool
	stopData := make(chan context.CancelFunc, 1)
	dest.links.rpc = func(s *session, method string, data json.RawMessage) (any, error) {
		if method != "prepare-direct-receive" || first.Swap(true) {
			return dest.jobs.handleRPC(s, method, data)
		}
		var req jobRequest
		if err := json.Unmarshal(data, &req); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithCancel(dest.jobs.ctx)
		relay, err := startSlowPayloadRelay(ctx)
		if err != nil {
			cancel()
			return nil, err
		}
		_, rawPort, _ := net.SplitHostPort(relay.Address)
		port, _ := strconv.Atoi(rawPort)
		listener := &directReceive{
			directReceiveEndpoint: directReceiveEndpoint{Port: port, Password: relay.Password},
			job:                   req.ID, address: relay.Address, ctx: ctx, cancel: cancel, expiry: time.AfterFunc(time.Minute, cancel),
		}
		dest.jobs.mu.Lock()
		dest.jobs.directReceives[remoteKey{s.peer, req.Attempt}] = listener
		dest.jobs.mu.Unlock()
		stopData <- cancel
		return listener.directReceiveEndpoint, nil
	}
	connectFixtureOneWay(t, source, dest, false)
	body := bytes.Repeat([]byte("0123456789abcdef"), 1<<20)
	filename := filepath.Join(t.TempDir(), "source.bin")
	if err := os.WriteFile(filename, body, 0600); err != nil {
		t.Fatal(err)
	}
	sent, err := source.jobs.sendPaths(dest.store.id, []string{filename})
	if err != nil {
		t.Fatal(err)
	}
	moved := func(atLeast int64) jobView {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			for _, job := range dest.jobs.views() {
				if job.State == "transferring" && job.Route == directRoute && job.Transferred != nil && *job.Transferred >= atLeast {
					return job
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("destination did not receive %d bytes: %+v", atLeast, dest.jobs.views())
		return jobView{}
	}
	received := moved(128 << 10)
	source.links.drop(dest.store.id)
	dest.links.drop(source.store.id)
	moved(*received.Transferred + (512 << 10))
	connectFixtureOneWay(t, source, dest, false)
	(<-stopData)()
	result := waitForJob(t, source.jobs, sent.ID, "complete")
	if result.Route != directRoute || result.RouteNote != "Resuming over Direct TCP" || result.Resumed <= 0 {
		t.Fatalf("copy did not recover Direct TCP: %+v", result)
	}
	complete := waitForJob(t, dest.jobs, received.ID, "complete")
	verifyFile(t, filepath.Join(complete.Destination, "source.bin"), body)
}
