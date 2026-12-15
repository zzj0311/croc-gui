package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
)

func testPairing(t *testing.T, d testDevice) *pairingManager {
	t.Helper()
	m := newPairing(t.Context(), d.store, d.links)
	d.links.pairing = m
	d.links.rpc = func(s *session, method string, body json.RawMessage) (any, error) {
		if method == "pair-card" || method == "pair-introduce" {
			return m.handleIntroduction(s.peer, method, body)
		}
		return d.jobs.handleRPC(s, method, body)
	}
	return m
}

func waitPairing(t *testing.T, m *pairingManager, status string) pairingView {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		for _, x := range m.views() {
			if x.Status == status {
				return x
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pairing did not reach %s: %+v", status, m.views())
	return pairingView{}
}

func TestDirectPairingRequest(t *testing.T) {
	a, b := fixtureDevice(t, "", relayConfig{}), fixtureDevice(t, "", relayConfig{})
	am, bm := testPairing(t, a), testPairing(t, b)
	a.links.nearby[b.store.id] = discovery{ID: b.store.id, Addresses: []string{b.links.listener.Addr().String()}, Seen: time.Now()}
	go b.links.accept()
	if err := am.startDirect(b.store.id, ""); err != nil {
		t.Fatal(err)
	}
	first, second := waitPairing(t, am, "pending"), waitPairing(t, bm, "pending")
	if len(first.Code) != 6 || first.Code != second.Code || first.Incoming || !second.Incoming {
		t.Fatal("the two devices did not display the same pairing code")
	}
	if len(a.store.snapshot().Peers)+len(b.store.snapshot().Peers) != 0 {
		t.Fatal("paired before approval")
	}
	if err := bm.decide(second.ID, pairingDecision{allow: true, read: true}); err != nil {
		t.Fatal(err)
	}
	waitPairing(t, am, "approved")
	p := b.store.snapshot().Peers[a.store.id]
	if p.ID == "" || !p.Read || p.Update || a.store.snapshot().Peers[b.store.id].ID == "" {
		t.Fatal("expected reciprocal pairing and the receiver's selected grants")
	}
	if err := bm.decide(second.ID, pairingDecision{allow: true, update: true}); err == nil {
		t.Fatal("the pairing was approved a second time")
	}
}

func TestOneTimePairingThroughRelay(t *testing.T) {
	binary := integrationCroc(t)
	relay := testStockRelay(t)
	a, b := fixtureDevice(t, binary, relay), fixtureDevice(t, binary, relay)
	am, bm := testPairing(t, a), testPairing(t, b)
	code := randomID() + randomID()
	if err := am.startRelayPair(code, false); err != nil {
		t.Fatal(err)
	}
	if err := bm.startRelayPair(code, true); err != nil {
		t.Fatal(err)
	}
	waitPairing(t, bm, "approved")
	if a.store.snapshot().Peers[b.store.id].ID != b.store.id || b.store.snapshot().Peers[a.store.id].ID != a.store.id {
		t.Fatal("the one-time code did not introduce both current identities")
	}
}

func TestBulkPairingCapsGrantsAndHonorsManualDecision(t *testing.T) {
	controller := fixtureDevice(t, "", relayConfig{})
	newcomer := fixtureDevice(t, "", relayConfig{})
	target := fixtureDevice(t, "", relayConfig{})
	cm, nm, tm := testPairing(t, controller), testPairing(t, newcomer), testPairing(t, target)
	for _, device := range []testDevice{newcomer, target} {
		pairStores(t, controller.store, device.store, true)
		pairStores(t, device.store, controller.store, false)
		connectFixtureDirect(t, controller, device)
	}
	if err := target.store.update(func(cfg *settings) error { cfg.AskPairing = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := cm.startIntroductions(newcomer.store.id, []string{target.store.id}); err != nil {
		t.Fatal(err)
	}
	for id, item := range controller.store.snapshot().Enrollment {
		if result, err := cm.exchangeIntroduction(id, item); result != "pending" || err != nil {
			t.Fatalf("manual enrollment should be pending: %q %v", result, err)
		}
		if len(nm.store.snapshot().Peers) != 1 || len(tm.store.snapshot().Peers) != 1 {
			t.Fatal("paired before both devices approved")
		}
		if err := tm.decide(id, pairingDecision{allow: true, read: true, update: true}); err != nil {
			t.Fatal(err)
		}
		if result, err := cm.exchangeIntroduction(id, item); result != "approved" || err != nil {
			t.Fatalf("approved enrollment failed: %q %v", result, err)
		}
		for _, item := range []struct {
			device testDevice
			id     string
		}{{target, newcomer.store.id}, {newcomer, target.store.id}} {
			if p := item.device.store.snapshot().Peers[item.id]; p.ID != item.id || p.Read || p.Update {
				t.Fatalf("introduction did not apply the introducer's permission ceiling: %+v", p)
			}
		}
		if result, err := cm.exchangeIntroduction(id, item); result != "approved" || err != nil {
			t.Fatalf("repeated introduction was not idempotent: %q %v", result, err)
		}
	}
}

func TestDirectAddressAndDiscoveryInterfaces(t *testing.T) {
	for value, expected := range map[string]bool{
		"10.10.0.188:41773": true, "poweredge.example:41773": true, "[fd00::1]:41773": true,
		"127.0.0.1:41773": false, "224.0.0.251:41773": false, "http://example:24": false, "host:0": false,
	} {
		if validDirectAddress(value) != expected {
			t.Errorf("%q did not validate as expected", value)
		}
	}
	names := []string{"docker0", "veth123", "br-a824", "incusbr0", "eth0", "eno1np0", "Wi-Fi"}
	actual := slices.DeleteFunc(names, containerInterface)
	if !slices.Equal(actual, []string{"eth0", "eno1np0", "Wi-Fi"}) {
		t.Fatalf("filtered adapters = %v", actual)
	}
}

func TestHeadlessUnitKeepsStateAndRestartsAfterUpdate(t *testing.T) {
	unit := serviceUnit("/opt/Croc GUI/crocgui", "/home/user/Croc 100%", "/opt/Croc GUI/croc", ":41773")
	for _, text := range []string{`ExecStart=:"/opt/Croc GUI/crocgui" "--no-tray" "--systemd"`,
		`"--state-dir=/home/user/Croc 100%%"`, `"--peer-listen=:41773"`, `"--croc=/opt/Croc GUI/croc"`,
		"RestartForceExitStatus=75", "WantedBy=default.target"} {
		if !strings.Contains(unit, text) {
			t.Errorf("service missing %q", text)
		}
	}
}

func TestPayloadTransportUpdatesAndRelayFallback(t *testing.T) {
	m := &jobs{}
	j := &job{jobView: jobView{transferPath: transferPath{FallbackReason: "Source file-data TCP ports unreachable"}}}
	out := &progressOutput{transport: func(mode string) { m.recordTransport(j, relayRoute, mode) }}
	for _, mode := range []string{"negotiating", "derp", "p2p"} {
		_, _ = out.Write([]byte("CROCGUI_TRANSPORT " + mode + "\n"))
		if j.PayloadTransport != mode || j.FellBack {
			t.Fatalf("unexpected payload state after %s: %+v", mode, j.transferPath)
		}
	}
	_, _ = out.Write([]byte("CROCGUI_TRANSPORT tcp\n"))
	if j.PayloadTransport != "croc-relay" || !j.FellBack || j.NativeP2PIssue == "" ||
		j.FallbackReason != "Source file-data TCP ports unreachable" {
		t.Fatalf("missing fallback state: %+v", j.transferPath)
	}
}
