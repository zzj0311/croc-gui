package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/schollz/croc/v11/src/tcp"
)

func testStore(t *testing.T) *store {
	t.Helper()
	s, err := openStore(filepath.Join(t.TempDir(), "settings"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func pairStores(t *testing.T, a, b *store, share bool) {
	t.Helper()
	p, err := a.parseInvite(b.invite())
	if err != nil {
		t.Fatal(err)
	}
	p.Read = share
	if err := a.update(func(cfg *settings) error { cfg.Peers[p.ID] = p; return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestInvitesPersistAndDeriveSameRoom(t *testing.T) {
	a, b := testStore(t), testStore(t)
	pairStores(t, a, b, true)
	pairStores(t, b, a, false)
	aRoom, err := a.room(a.snapshot().Peers[b.id])
	if err != nil {
		t.Fatal(err)
	}
	bRoom, err := b.room(b.snapshot().Peers[a.id])
	if err != nil || aRoom != bRoom {
		t.Fatal("paired devices derived different relay rooms")
	}
	if _, err := a.parseInvite(a.invite()); err == nil {
		t.Fatal("accepted the local device's invite")
	}
	inv := b.invite()
	corrupt := []byte(inv)
	corrupt[len(inv)-8] = '*'
	if _, err := a.parseInvite(string(corrupt)); err == nil {
		t.Fatal("accepted a malformed invite")
	}
	reopened, err := openStore(a.dir)
	if err != nil || reopened.id != a.id || !reopened.snapshot().Peers[b.id].Read {
		t.Fatal("reopening changed identity or read grant", err)
	}
}

func TestDashboardChecksHostAndToken(t *testing.T) {
	a := &api{host: "127.0.0.1:34567", token: randomID()}
	handler := a.handler()
	for _, tc := range []struct {
		host, origin, auth string
		want               int
	}{
		{"127.0.0.1:34567", "", "", http.StatusUnauthorized},
		{"127.0.0.1:34567", "https://example.net", "Bearer " + a.token, http.StatusUnauthorized},
		{"example.net", "", "Bearer " + a.token, http.StatusMisdirectedRequest},
	} {
		req := httptest.NewRequest("GET", "http://"+tc.host+"/api/state", nil)
		req.Header.Set("Origin", tc.origin)
		req.Header.Set("Authorization", tc.auth)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != tc.want {
			t.Fatalf("host %s: got %d, want %d", tc.host, res.Code, tc.want)
		}
	}
}

func TestFileTreeListsReadsAndExcludesPrivateData(t *testing.T) {
	root := t.TempDir()
	s, err := openStore(filepath.Join(root, "credentials"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".ssh", "folder", ".crocgui-incoming-test"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	body := []byte("file tree fixture")
	path := filepath.Join(root, "folder", "file.txt")
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(path, filepath.Join(root, "symlink"))
	tree := fileTree{stateDir: s.dir}
	ref := fileReference(t, root)
	result, err := tree.list(t.Context(), listRequest{fileRef: ref}, browserPreferences{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Entries) != 1 || result.Entries[0].Name != "folder" {
		t.Fatalf("unexpected listing: %+v", result.Entries)
	}
	for _, name := range []string{"..", ".ssh", "credentials", "symlink"} {
		blocked := fileRef{ref.Volume, append(append([]string{}, ref.Path...), name)}
		if f, _, _, err := tree.open(blocked); err == nil {
			_ = f.Close()
			t.Fatalf("opened excluded entry %q", name)
		}
	}
	source := fileReference(t, filepath.Join(root, "folder"))
	plan, err := tree.plan(t.Context(), []fileRef{source})
	if err != nil || plan.Bytes != int64(len(body)) || len(plan.Files) != 1 {
		t.Fatal("invalid in-place plan", err)
	}
	sourceFile := plan.Files[0]
	if sourceFile.Folder != "payload/folder/" || sourceFile.Name != "file.txt" {
		t.Fatal("nested destination was not preserved")
	}
	src, err := tree.reopenSource(t.Context(), sourceFile)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	received, err := io.ReadAll(src)
	_ = src.Close()
	if err != nil || !bytes.Equal(received, body) {
		t.Fatal("could not read original file", err)
	}
	if err := os.WriteFile(path, append(body, '!'), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.reopenSource(t.Context(), sourceFile); err == nil {
		t.Fatal("accepted changed file")
	}
}

func fileReference(t *testing.T, path string) fileRef {
	t.Helper()
	tree := fileTree{}
	refs, err := tree.localRefs([]string{path})
	if err != nil {
		t.Fatalf("no local volume contains %s: %v", path, err)
	}
	return refs[0]
}

type testDevice struct {
	store *store
	jobs  *jobs
	links *links
}

func fixtureDevice(t *testing.T, binary string, relay relayConfig) testDevice {
	t.Helper()
	return fixtureDeviceAt(t, binary, relay, "127.0.0.1")
}

func fixtureDeviceAt(t *testing.T, binary string, relay relayConfig, host string) testDevice {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	s := testStore(t)
	work := filepath.Join(s.dir, "work")
	if err := makePrivateDir(work); err != nil {
		t.Fatal(err)
	}
	if err := s.update(func(cfg *settings) error {
		cfg.Relay, cfg.ReceiveDir = relay, filepath.Join(t.TempDir(), "received")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	m := newJobs(ctx, s, binary, work)
	m.worker = os.Getenv("CROCGUI_TEST_APP")
	l, err := startLinks(ctx, s, net.JoinHostPort(host, "0"), m.handleRPC)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	m.links = l
	t.Cleanup(func() { cancel(); m.close() })
	return testDevice{s, m, l}
}

func connectFixtureDirect(t *testing.T, a, b testDevice) {
	t.Helper()
	go b.links.accept()
	l, err := net.Dial("tcp", b.links.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.links.secure(t.Context(), l, b.store.id, directRoute, true); err != nil {
		t.Fatal(err)
	}
	waitForRoute(t, b, a.store.id, directRoute)
}

type brokenDataConn struct{ net.Conn }

func (brokenDataConn) RemoteAddr() net.Addr { return unreachableEndpoint{} }

type unreachableEndpoint struct{}

func (unreachableEndpoint) Network() string { return "tcp" }
func (unreachableEndpoint) String() string  { return "unreachable" }

func connectFixtureOneWay(t *testing.T, a, b testDevice, blockBoth bool) {
	t.Helper()
	go func() {
		c, err := b.links.listener.Accept()
		if err == nil {
			_ = b.links.secure(t.Context(), brokenDataConn{c}, "", directRoute, false)
		}
	}()
	c, err := net.Dial("tcp", b.links.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if blockBoth {
		c = brokenDataConn{c}
	}
	// The control connection authenticates normally, but the receiving
	// companion cannot reach the endpoint needed for a direct file transfer.
	if err := a.links.secure(t.Context(), c, b.store.id, directRoute, true); err != nil {
		t.Fatal(err)
	}
	waitForRoute(t, b, a.store.id, directRoute)
}

func TestDirectDataFailureFallsBackToRelay(t *testing.T) {
	binary := integrationCroc(t)
	for _, older := range []bool{true, false} {
		name := "both directions blocked"
		if older {
			name = "older destination"
		}
		t.Run(name, func(t *testing.T) {
			cfg := testStockRelay(t)
			a, b := fixtureDevice(t, binary, cfg), fixtureDevice(t, binary, cfg)
			pairStores(t, a.store, b.store, false)
			pairStores(t, b.store, a.store, false)
			if older {
				b.links.rpc = func(s *session, method string, body json.RawMessage) (any, error) {
					if method == "prepare-direct-receive" {
						return nil, errors.New("unsupported peer operation")
					}
					return b.jobs.handleRPC(s, method, body)
				}
			}
			connectFixtureOneWay(t, a, b, !older)
			a.links.updateRelayWorkers(a.store.snapshot())
			b.links.updateRelayWorkers(b.store.snapshot())
			sendFixture(t, a, b, bytes.Repeat([]byte("fallback"), 2500), relayRoute)
			for _, device := range []testDevice{a, b} {
				views := device.jobs.views()
				if len(views) != 1 || !views[0].FellBack ||
					!strings.Contains(views[0].FallbackReason, "Source file-data TCP ports unreachable") ||
					strings.Contains(views[0].FallbackReason, destinationDataIssue) == older {
					t.Fatalf("fallback was not recorded in history: %+v", views)
				}
			}
			b.jobs.mu.Lock()
			defer b.jobs.mu.Unlock()
			if len(b.jobs.directReceives) != 0 {
				t.Fatal("unused destination listener was retained")
			}
		})
	}
}

func waitForRoute(t *testing.T, d testDevice, id string, via route) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 24*time.Second)
	defer cancel()
	if _, err := d.links.waitRoute(ctx, id, via); err != nil {
		t.Fatal(err)
	}
}

func TestUnpairedDeviceCannotUseDirectTLS(t *testing.T) {
	a := fixtureDevice(t, "", relayConfig{})
	b := fixtureDevice(t, "", relayConfig{})
	pairStores(t, a.store, b.store, false)
	go b.links.accept()
	conn, err := net.Dial("tcp", b.links.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	// TLS 1.3 clients may finish locally before the server verifies client auth.
	if err := a.links.secure(t.Context(), conn, b.store.id, directRoute, true); err == nil {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		if err := a.links.call(ctx, b.store.id, "ping", nil, nil); err == nil {
			t.Fatal("unpaired device could call the control endpoint")
		}
	}
	if b.links.current(a.store.id, "") != nil {
		t.Fatal("server registered an unpaired device")
	}
}

func integrationCroc(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("CROCGUI_TEST_CROC")
	if binary == "" || os.Getenv("CROCGUI_TEST_APP") == "" {
		t.Skip("set CROCGUI_TEST_CROC and CROCGUI_TEST_APP to the packaged executables")
	}
	binary, err := filepath.Abs(binary)
	if err != nil || !checkCrocVersion(t.Context(), binary) {
		t.Fatal("invalid pinned croc binary", err)
	}
	return binary
}

func testStockRelay(t *testing.T) relayConfig {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	var addresses []string
	var listeners []net.Listener
	for range 2 {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, l)
		addresses = append(addresses, l.Addr().String())
	}
	for _, l := range listeners {
		_ = l.Close()
	}
	host, control, _ := net.SplitHostPort(addresses[0])
	_, data, _ := net.SplitHostPort(addresses[1])
	password := randomID()
	stopped := make(chan error, 2)
	go func() { stopped <- tcp.RunCtx(ctx, "error", host, control, password, data) }()
	go func() { stopped <- tcp.RunCtx(ctx, "error", host, data, password, data) }()
	cfg := relayConfig{addresses[0], password}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		select {
		case err := <-stopped:
			if err != nil {
				t.Fatal("stock relay did not start", err)
			}
		default:
		}
		c, _, err := joinRelay(ctx, cfg, "crocgui-test-ready-"+randomID())
		if err == nil {
			_ = c.Close()
			return cfg
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("stock relay did not become ready")
	return cfg
}

func TestDirectSendFetchAndRevoke(t *testing.T) {
	binary := integrationCroc(t)
	a := fixtureDevice(t, binary, relayConfig{Address: "127.0.0.1:1"})
	b := fixtureDevice(t, binary, relayConfig{})
	pairStores(t, a.store, b.store, true)
	pairStores(t, b.store, a.store, false)
	connectFixtureDirect(t, a, b)
	var result listing
	if err := a.links.call(t.Context(), b.store.id, "list", listRequest{}, &result); err == nil {
		t.Fatal("paired peer browsed without a read grant")
	}
	if err := b.links.call(t.Context(), a.store.id, "list", listRequest{}, &result); err != nil || len(result.Volumes) == 0 {
		t.Fatal("paired peer could not list volumes", err)
	}
	body := bytes.Repeat([]byte("Croc GUI file payload\n"), 2000)
	first := sendFixture(t, a, b, body, directRoute)
	second := sendFixture(t, a, b, body, directRoute)
	if first == second {
		t.Fatal("duplicate selection reused the original destination")
	}
	verifyFile(t, filepath.Join(first, "Field notes", "Nested folder", "payload.txt"), body)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "fetched.txt"), body, 0600); err != nil {
		t.Fatal(err)
	}
	job, err := b.jobs.fetch(a.store.id, []fileRef{fileReference(t, source)})
	if err != nil {
		t.Fatal(err)
	}
	completed := waitForJob(t, b.jobs, job.ID, "complete")
	verifyFile(t, filepath.Join(completed.Destination, filepath.Base(source), "fetched.txt"), body)

	if err := a.store.update(func(cfg *settings) error {
		p := cfg.Peers[b.store.id]
		p.Read = false
		cfg.Peers[p.ID] = p
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.jobs.cancelPeer(b.store.id, true)
	if err := b.links.call(t.Context(), a.store.id, "list", listRequest{}, &result); err == nil {
		t.Fatal("peer retained browse access after revocation")
	}
	job, err = b.jobs.fetch(a.store.id, []fileRef{fileReference(t, source)})
	if err != nil {
		t.Fatal(err)
	}
	waitForJob(t, b.jobs, job.ID, "failed")
}

func TestStockRelayControlAndFileTransport(t *testing.T) {
	binary := integrationCroc(t)
	cfg := testStockRelay(t)
	if got := checkRelay(t.Context(), cfg, binary, t.TempDir()); got.Status != "ok" {
		_, _, err := probeRelayRoom(t.Context(), cfg)
		t.Fatal(got, err)
	}
	invalid := cfg
	invalid.Password = randomID()
	if got := checkRelay(t.Context(), invalid, binary, t.TempDir()); got.Status != "authentication" {
		_, _, err := probeRelayRoom(t.Context(), invalid)
		t.Fatal(got, err)
	}
	a, b := fixtureDevice(t, binary, cfg), fixtureDevice(t, binary, cfg)
	pairStores(t, a.store, b.store, false)
	pairStores(t, b.store, a.store, true)
	a.links.updateRelayWorkers(a.store.snapshot())
	b.links.updateRelayWorkers(b.store.snapshot())
	waitForRoute(t, a, b.store.id, relayRoute)
	waitForRoute(t, b, a.store.id, relayRoute)
	var result listing
	if err := a.links.call(t.Context(), b.store.id, "list", listRequest{}, &result); err != nil || len(result.Volumes) == 0 {
		t.Fatal("could not browse over relay", err)
	}
	sendFixture(t, a, b, bytes.Repeat([]byte("via relay"), 3000), relayRoute)
	connectFixtureDirect(t, a, b)
	if got := a.links.current(b.store.id, ""); got == nil || got.route != directRoute {
		t.Fatal("did not switch to direct transport")
	}
}

func sendFixture(t *testing.T, a, b testDevice, body []byte, via route) string {
	t.Helper()
	original := filepath.Join(t.TempDir(), "Field notes")
	for _, folder := range []string{"Empty folder", "Nested folder"} {
		if err := os.MkdirAll(filepath.Join(original, folder), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(original, "Nested folder", "payload.txt"), body, 0600); err != nil {
		t.Fatal(err)
	}
	job, err := a.jobs.sendPaths(b.store.id, []string{original})
	if err != nil {
		t.Fatal(err)
	}
	source := waitForJob(t, a.jobs, job.ID, "complete")
	if source.Route != via {
		t.Fatalf("got %s route, expected %s", source.Route, via)
	}
	for _, j := range b.jobs.views() {
		if j.Kind == "receive" && j.State == "complete" {
			verifyFile(t, filepath.Join(j.Destination, "Field notes", "Nested folder", "payload.txt"), body)
			if info, err := os.Stat(filepath.Join(j.Destination, "Field notes", "Empty folder")); err != nil || !info.IsDir() {
				t.Fatal("empty directory was not preserved", err)
			}
			return j.Destination
		}
	}
	t.Fatal("no completed receive job")
	return ""
}

func TestCancelActiveFetch(t *testing.T) {
	binary := "test-croc"
	a, b := fixtureDevice(t, binary, relayConfig{}), fixtureDevice(t, binary, relayConfig{})
	pairStores(t, a.store, b.store, true)
	a.jobs.mu.Lock()
	serve, err := a.jobs.newLocked(b.store.id, "serve", "active fetch", "transferring")
	a.jobs.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	a.jobs.cancelPeer(b.store.id, true)
	if serve.ctx.Err() == nil {
		t.Fatal("revocation did not cancel the active fetch")
	}
	waitForJob(t, a.jobs, serve.ID, "cancelled")
}

func TestIncomingRecovery(t *testing.T) {
	incoming, err := os.MkdirTemp(t.TempDir(), incomingPrefix)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	record, err := recordIncoming(work, incoming, randomID())
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(filepath.Join(incoming, "abandoned"), []byte("unfinished"), 0600)
	if err != nil {
		t.Fatal(err)
	}
	recoverIncoming(work)
	for _, path := range []string{incoming, record} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("abandoned staging still exists: %s", path)
		}
	}
}

func waitForJob(t *testing.T, manager *jobs, id, want string) jobView {
	t.Helper()
	deadline := time.Now().Add(35 * time.Second)
	for time.Now().Before(deadline) {
		for _, job := range manager.views() {
			if job.ID != id {
				continue
			}
			if job.State == want {
				return job
			}
			if terminal(job.State) {
				t.Fatalf("job %s wanted %s, got %+v", id, want, job)
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	debug, _ := json.Marshal(manager.views())
	t.Fatalf("job %s did not reach %s: %s", id, want, debug)
	return jobView{}
}

func verifyFile(t *testing.T, path string, expected []byte) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(expected)
	if !bytes.Equal(h.Sum(nil), hash[:]) {
		t.Fatal("received file hash differs")
	}
}
