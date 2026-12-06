package main

import (
	"net"
	"slices"
	"testing"
)

func TestTunnelInterfaceNames(t *testing.T) {
	for _, tc := range []struct {
		name   string
		flags  net.Flags
		tunnel bool
	}{
		{"ZeroTier One [example]", net.FlagMulticast, true},
		{"ztabc123", net.FlagMulticast, true},
		{"Meta", 0, true},
		{"Clash TUN", net.FlagMulticast, true},
		{"utun4", 0, true},
		{"Tailscale", 0, true},
		{"wg0", 0, true},
		{"VPN with a custom name", net.FlagPointToPoint, true},
		{"WLAN", net.FlagMulticast, false},
		{"vEthernet (WSL (Hyper-V firewall))", net.FlagMulticast, false},
		{"eth0", net.FlagMulticast, false},
	} {
		if got := tunnelInterface(net.Interface{Name: tc.name, Flags: tc.flags}); got != tc.tunnel {
			t.Errorf("%q classified as tunnel = %t, want %t", tc.name, got, tc.tunnel)
		}
	}
}

func TestMulticastAndDirectPreferLAN(t *testing.T) {
	adapter := func(index int, name string, address string) lanInterface {
		t.Helper()
		ip, subnet, err := net.ParseCIDR(address)
		if err != nil {
			t.Fatal(err)
		}
		subnet.IP = ip
		info := net.Interface{Index: index, Name: name, Flags: net.FlagMulticast}
		return lanInterface{Interface: info, subnets: []*net.IPNet{subnet}, tunnel: tunnelInterface(info)}
	}
	zt := adapter(1, "ZeroTier", "10.144.7.2/16")
	wifi := adapter(2, "Wi-Fi", "192.168.1.3/24")
	wsl := adapter(3, "vEthernet (WSL)", "172.18.0.1/20")
	adapters := []lanInterface{zt, wifi, wsl}
	selected, addresses := multicastInterfaces(adapters)
	if len(selected) != 2 || selected[0].Index != wifi.Index || selected[1].Index != wsl.Index ||
		!slices.Equal(addresses, []string{"2 192.168.1.3", "3 172.18.0.1"}) {
		t.Fatalf("selected adapters for discovery: %v, %v", selected, addresses)
	}
	if fallback, _ := multicastInterfaces([]lanInterface{zt}); len(fallback) != 1 || fallback[0].Index != zt.Index {
		t.Fatalf("tunnel-only multicast fallback unavailable: %v", fallback)
	}
	for ip, want := range map[string]int{
		"192.168.1.4": onLinkAddress, "172.18.0.2": onLinkAddress,
		"10.144.7.9": tunnelAddress, "192.168.7.1": routedAddress,
	} {
		if got := lanAddressPriority(adapters, net.ParseIP(ip)); got != want {
			t.Errorf("address priority for %s = %d, want %d", ip, got, want)
		}
	}
	if !isTunnelEndpoint(adapters, &net.TCPAddr{IP: net.ParseIP("10.144.7.2")}) ||
		isTunnelEndpoint(adapters, &net.TCPAddr{IP: net.ParseIP("192.168.1.3")}) {
		t.Fatal("incorrect direct session classification")
	}
}

func TestDirectSessionPromotesLANOverTunnel(t *testing.T) {
	device := fixtureDevice(t, "", relayConfig{})
	peer := testStore(t)
	pairStores(t, device.store, peer, false)
	newSession := func(tunnel, preferred bool) *session {
		a, b := net.Pipe()
		s := &session{peer: peer.id, route: directRoute, tunnel: tunnel, preferred: preferred, conn: a, done: make(chan struct{})}
		t.Cleanup(func() { s.close(); _ = b.Close() })
		return s
	}
	vpn, lan := newSession(true, true), newSession(false, false)
	if !device.links.register(vpn, t.Context()) || !device.links.register(lan, t.Context()) || vpn.alive() {
		t.Fatal("LAN did not replace the VPN connection")
	}
	if device.links.register(newSession(true, true), t.Context()) || device.links.current(peer.id, "") != lan {
		t.Fatal("VPN connection replaced the LAN connection")
	}
}
