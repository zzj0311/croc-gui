package main

import (
	"encoding/json"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"
)

func requireTransferAdapters(t *testing.T, j jobView, adapter string) {
	t.Helper()
	if adapter == "" || !slices.Equal(j.SourceAdapters, []string{adapter}) ||
		!slices.Equal(j.DestinationAdapters, []string{adapter}) {
		t.Fatalf("expected both endpoints to use %q, got %+v", adapter, j.transferPath)
	}
}

func TestPackagedTransferWithAdapterAddress(t *testing.T) {
	address := os.Getenv("CROCGUI_TEST_ADAPTER_IP")
	if address == "" {
		t.Skip("set CROCGUI_TEST_ADAPTER_IP to exercise a non-loopback adapter address")
	}
	ip, err := netip.ParseAddr(address)
	if err != nil || ip.IsLoopback() {
		t.Fatal("expected a non-loopback adapter IP")
	}
	adapter := adapterForIP(ip)
	if adapter == "" {
		t.Fatal("test address did not match a local adapter")
	}
	binary := integrationCroc(t)
	a, b := fixtureDevice(t, binary, relayConfig{}), fixtureDeviceAt(t, binary, relayConfig{}, address)
	pairStores(t, a.store, b.store, false)
	pairStores(t, b.store, a.store, false)
	connectFixtureDirect(t, a, b)
	for _, pair := range [][2]testDevice{{a, b}, {b, a}} {
		if s := pair[0].links.current(pair[1].store.id, directRoute); s == nil || s.adapter != adapter {
			t.Fatalf("control socket did not report %q", adapter)
		}
	}
	sendFixture(t, a, b, randomBytes(4<<20), directRoute)
	for _, device := range []testDevice{a, b} {
		requireTransferAdapters(t, device.jobs.views()[0], adapter)
	}
	t.Logf("control and payload sockets both matched %s", adapter)
}

func TestPayloadRateExcludesResumedBytes(t *testing.T) {
	start := time.Unix(100, 0)
	j := &job{jobView: jobView{State: "transferring"}}
	j.meter.observe(start, 0)
	j.meter.observe(start.Add(time.Second), 0) // A resume scan credited existing bytes.
	if rate := j.liveRate(start.Add(time.Second)); rate != 0 {
		t.Fatalf("reuse showed %v B/s", rate)
	}
	j.meter.observe(start.Add(1500*time.Millisecond), 5_250_000)
	j.meter.observe(start.Add(2*time.Second), 10_500_000)
	if rate := j.liveRate(start.Add(2 * time.Second)); rate != 10_500_000 {
		t.Fatalf("rate = %v B/s, want 10.5 MB/s (84 Mbps)", rate)
	}
	if rate := j.liveRate(start.Add(6 * time.Second)); rate != 0 {
		t.Fatalf("stalled transfer still reports %v B/s", rate)
	}
	j.State = "complete"
	if rate := j.liveRate(start.Add(2 * time.Second)); rate != 0 {
		t.Fatalf("history still reports %v B/s", rate)
	}
}

func TestPayloadPathCompatibility(t *testing.T) {
	m, j := &jobs{}, &job{}
	loopback := netip.MustParseAddr("127.0.0.1")
	m.senderPath(j, directRoute, crocPath{loopback, loopback})
	var old receiveResult
	if err := json.Unmarshal([]byte(`{"state":"complete"}`), &old); err != nil {
		t.Fatal(err)
	}
	m.recordReceiverPath(j, directRoute, old, make(map[netip.Addr]string))
	if len(j.SourceAdapters) != 0 || len(j.DestinationAdapters) != 0 {
		t.Fatalf("missing telemetry should leave both adapters unknown: %+v", j.transferPath)
	}

	m.recordReceiverPath(j, relayRoute, receiveResult{DestinationAdapters: []string{"WLAN", "ZeroTier", "WLAN"}}, nil)
	if !slices.Equal(j.DestinationAdapters, []string{"WLAN", "ZeroTier"}) {
		t.Fatalf("did not preserve distinct adapters: %+v", j.transferPath)
	}
	for name, want := range map[string]string{
		"WLAN": "WLAN", "ZeroTier One [office]": "ZeroTier One [office]",
		"ztabc123": "ZeroTier (ztabc123)", "Meta": "Clash TUN (Meta)",
	} {
		if label := adapterLabel(name); label != want {
			t.Errorf("adapter %q labeled %q, want %q", name, label, want)
		}
	}
}
