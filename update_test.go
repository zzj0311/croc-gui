package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRemoteUpdateGrantIsSeparateAndRevocable(t *testing.T) {
	receiver, sender := testStore(t), testStore(t)
	manager := newJobs(t.Context(), receiver, "", t.TempDir())
	defer manager.close()
	a := &api{store: receiver, jobs: manager, update: make(chan struct{}, 1)}
	remote := &session{peer: sender.id}
	if _, err := a.handlePeerRPC(remote, "update-install", []byte("null")); err == nil {
		t.Fatal("unpaired device could request an update")
	}
	pairStores(t, receiver, sender, true)
	if _, err := a.handlePeerRPC(remote, "update-install", []byte("null")); !errors.Is(err, errRemoteUpdateDenied) {
		t.Fatalf("full read access must not allow updates: %v", err)
	}
	grant := func(allowed bool) {
		t.Helper()
		if err := receiver.update(func(cfg *settings) error {
			p := cfg.Peers[sender.id]
			p.Update = allowed
			cfg.Peers[sender.id] = p
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	grant(true)
	value, err := a.handlePeerRPC(remote, "update-info", []byte("null"))
	if err != nil || !value.(remoteUpdateInfo).Allowed {
		t.Fatal("remote update grant was not advertised", err)
	}
	if _, err := a.handlePeerRPC(remote, "update-install", []byte(`{"url":"https://example.invalid/payload.zip"}`)); err == nil {
		t.Fatal("peer provided installer input was accepted")
	}
	manager.mu.Lock()
	manager.items["active"] = &job{jobView: jobView{State: "transferring"}, cancel: func() {}}
	manager.mu.Unlock()
	if _, err := a.handlePeerRPC(remote, "update-install", []byte("null")); err == nil || !strings.Contains(err.Error(), "active transfers") {
		t.Fatal("a remote update could interrupt an active transfer", err)
	}
	manager.mu.Lock()
	delete(manager.items, "active")
	manager.mu.Unlock()
	grant(false)
	if err := manager.startUpdateWorker("missing-worker", sender.id); !errors.Is(err, errRemoteUpdateDenied) {
		t.Fatal("revocation must stop the final install step", err)
	}
}

func TestRemoteUpdateReplySurvivesRestart(t *testing.T) {
	left, right := net.Pipe()
	client := &session{conn: left, pending: make(map[string]chan packet), done: make(chan struct{})}
	server := &session{conn: right, done: make(chan struct{})}
	defer client.close()
	defer server.close()
	go client.readLoop(nil)
	go server.readLoop(func(_ *session, _ string, _ json.RawMessage) (any, error) {
		return afterRPCReply{body: updateView{Available: true, Latest: "v1.0.0"}, done: server.close}, nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var result updateView
	if err := client.call(ctx, "update-install", nil, &result); err != nil || result.Latest != "v1.0.0" || !result.Available {
		t.Fatalf("lost update acknowledgement when the peer closed: %+v, %v", result, err)
	}
}

func TestRemoteUpdateControlRoutes(t *testing.T) {
	for _, via := range []route{directRoute, relayRoute} {
		t.Run(string(via), func(t *testing.T) {
			var relay relayConfig
			if via == relayRoute {
				relay = testStockRelay(t)
			}
			sender, receiver := fixtureDevice(t, "", relay), fixtureDevice(t, "", relay)
			pairStores(t, sender.store, receiver.store, false)
			pairStores(t, receiver.store, sender.store, true)
			a := &api{store: receiver.store, jobs: receiver.jobs, update: make(chan struct{}, 1)}
			receiver.links.rpc = a.handlePeerRPC
			if via == directRoute {
				connectFixtureDirect(t, sender, receiver)
			} else {
				sender.links.updateRelayWorkers(sender.store.snapshot())
				receiver.links.updateRelayWorkers(receiver.store.snapshot())
				waitForRoute(t, sender, receiver.store.id, relayRoute)
			}
			var info remoteUpdateInfo
			err := sender.links.call(t.Context(), receiver.store.id, "update-info", nil, &info)
			if err != nil || info.Installed == "" || info.Allowed {
				t.Fatalf("unexpected remote update permissions over %s: %+v, %v", via, info, err)
			}
			if err := sender.links.call(t.Context(), receiver.store.id, "update-install", nil, nil); err != peerError(errRemoteUpdateDenied.Error()) {
				t.Fatalf("read access allowed a remote update over %s: %v", via, err)
			}
		})
	}
}

func TestUpdateOnlyAcceptsNewerStableVersions(t *testing.T) {
	for _, tc := range []struct {
		old, next string
		want      bool
	}{
		{"v0.2.0", "v0.10.0", true},
		{"v2.0.0", "v1.10.99", false},
		{"v0.2.0", "v0.2.0", false},
		{"v0.2.0", "v0.3.0-rc.1", false},
	} {
		if newerRelease(tc.old, tc.next) != tc.want {
			t.Fatalf("unexpected update decision for %s to %s", tc.old, tc.next)
		}
	}
}

func TestReleaseCheckError(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, tc := range []struct {
		name   string
		status int
		header map[string]string
		body   string
		token  string
		want   string
	}{
		{
			name:   "exhausted anonymous quota",
			status: http.StatusForbidden,
			header: map[string]string{
				"X-RateLimit-Remaining": "0",
				"X-RateLimit-Reset":     strconv.FormatInt(now.Add(35*time.Minute).Unix(), 10),
			},
			want: "GitHub API rate limit reached. Try again in about 35 minutes.",
		},
		{
			name:   "retry after seconds",
			status: http.StatusTooManyRequests,
			header: map[string]string{"Retry-After": "20"},
			want:   "GitHub API rate limit reached. Try again in 20s.",
		},
		{
			name:   "secondary limit without retry headers",
			status: http.StatusForbidden,
			body:   `{"message":"You have exceeded a secondary rate limit."}`,
			want:   "GitHub API rate limit reached. Try again in a few minutes.",
		},
		{
			name:   "permission denied",
			status: http.StatusForbidden,
			body:   `{"message":"Forbidden"}`,
			want:   "GitHub denied access to the release check (HTTP 403).",
		},
		{
			name:   "saved token rejected",
			status: http.StatusUnauthorized,
			token:  "test-token",
			want:   "GitHub rejected the saved release token. Clear it in Settings and try again.",
		},
		{
			name:   "missing release",
			status: http.StatusNotFound,
			want:   "GitHub could not find the latest Croc GUI release (HTTP 404).",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := make(http.Header)
			for name, value := range tc.header {
				header.Set(name, value)
			}
			response := &http.Response{
				StatusCode: tc.status,
				Header:     header,
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			if got := releaseCheckError(response, tc.token, now).Error(); got != tc.want {
				t.Fatalf("release error = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUpdateRejectsEscapingArchivePath(t *testing.T) {
	dir := t.TempDir()
	filename := filepath.Join(dir, "release.zip")
	out, err := os.Create(filename)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(out)
	entry, err := z.Create(packageLabel() + "/../../escape")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = entry.Write([]byte("not an application file"))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	_ = out.Close()
	if err := unpackUpdate(filename, dir); err == nil {
		t.Fatal("accepted an escaping archive path")
	}
}

func TestInstallRollsBackWhenReplacementIsMissing(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, ".crocgui-update-fixture")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"app": "original app", "croc": "original croc", "new": "updated app"}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	moves := []updateMove{
		{filepath.Join(dir, "new"), filepath.Join(dir, "app")},
		{filepath.Join(dir, "missing"), filepath.Join(dir, "croc")},
	}
	if err := replaceInstall(stage, moves); err == nil {
		t.Fatal("expected replacement to fail")
	}
	for name, want := range files {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s was not restored: %q, %v", name, data, err)
		}
	}
}

func TestServiceUpdateInstallsWithoutStartingAChild(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd service mode is for Linux")
	}
	dir := t.TempDir()
	spec := installUpdate{
		StateDir: filepath.Join(dir, "state"),
		Staging:  filepath.Join(dir, ".crocgui-update-test"),
		App:      filepath.Join(dir, "crocgui"),
	}
	requestDir := filepath.Join(spec.StateDir, "updates", "request-test")
	for _, folder := range []string{requestDir, spec.Staging} {
		if err := os.MkdirAll(folder, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"crocgui", "croc"} {
		for filename, content := range map[string]string{
			filepath.Join(dir, name):          "old",
			filepath.Join(spec.Staging, name): "new",
		} {
			if err := os.WriteFile(filename, []byte(content), 0700); err != nil {
				t.Fatal(err)
			}
		}
	}
	request := filepath.Join(requestDir, "update.json")
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(request, data, 0600); err != nil {
		t.Fatal(err)
	}
	// The fixture binaries cannot execute. A successful return also checks
	// that the installer left starting the replacement to systemd.
	if err := applyUpdateMode(request, false); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"crocgui", "croc"} {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(body) != "new" {
			t.Fatalf("%s was not replaced: %q %v", name, body, err)
		}
	}
	if _, err := os.Stat(requestDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the managed install left its private request directory: %v", err)
	}
}
