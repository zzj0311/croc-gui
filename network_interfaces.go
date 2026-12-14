package main

import (
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

type lanInterface struct {
	net.Interface
	subnets []*net.IPNet
	tunnel  bool
}

const (
	onLinkAddress = iota
	routedAddress
	tunnelAddress
)

func lanInterfaces() []lanInterface {
	adapters, _ := net.Interfaces()
	var result []lanInterface
	for _, adapter := range adapters {
		if adapter.Flags&net.FlagUp == 0 || adapter.Flags&net.FlagLoopback != 0 {
			continue
		}
		if containerInterface(adapter.Name) {
			continue
		}
		addrs, _ := adapter.Addrs()
		link := lanInterface{Interface: adapter, tunnel: tunnelInterface(adapter)}
		for _, address := range addrs {
			if subnet, ok := address.(*net.IPNet); ok && subnet.IP.IsGlobalUnicast() {
				link.subnets = append(link.subnets, subnet)
			}
		}
		if len(link.subnets) > 0 {
			result = append(result, link)
		}
	}
	return result
}

func containerInterface(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range []string{"docker", "br-", "veth", "incusbr", "lxdbr", "cni", "virbr", "podman"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func tunnelInterface(adapter net.Interface) bool {
	if adapter.Flags&net.FlagPointToPoint != 0 {
		return true
	}
	name := strings.ToLower(strings.TrimSpace(adapter.Name))
	for _, product := range []string{"zerotier", "clash", "mihomo", "meta tunnel", "tailscale", "wireguard", "wintun", "openvpn", "tap-windows", "nordlynx"} {
		if strings.Contains(name, product) {
			return true
		}
	}
	// "Meta" is the Windows adapter alias used by Clash's Meta engine.
	if name == "meta" || strings.HasPrefix(name, "zt") {
		return true
	}
	for _, prefix := range []string{"utun", "tun", "tap", "wg"} {
		if suffix, found := strings.CutPrefix(name, prefix); found {
			if _, err := strconv.ParseUint(suffix, 10, 32); suffix == "" || err == nil {
				return true
			}
		}
	}
	return false
}

func multicastInterfaces(links []lanInterface) ([]net.Interface, []string) {
	var regular, tunnels []lanInterface
	for _, link := range links {
		if link.Flags&net.FlagMulticast == 0 {
			continue
		}
		if link.tunnel {
			tunnels = append(tunnels, link)
		} else {
			regular = append(regular, link)
		}
	}
	if len(regular) == 0 {
		regular = tunnels
	}
	interfaces := make([]net.Interface, 0, len(regular))
	var addresses []string
	for _, link := range regular {
		interfaces = append(interfaces, link.Interface)
		for _, subnet := range link.subnets {
			addresses = append(addresses, strconv.Itoa(link.Index)+" "+subnet.IP.String())
		}
	}
	slices.Sort(addresses)
	return interfaces, addresses
}

// Prefer an on-link LAN address over a routed address from an older peer's
// advertisement. Try addresses in known VPN subnets last.
func lanAddressPriority(interfaces []lanInterface, ip net.IP) int {
	priority, longest := routedAddress, -1
	for _, link := range interfaces {
		for _, subnet := range link.subnets {
			prefix, _ := subnet.Mask.Size()
			if prefix == 0 || prefix < longest || !subnet.Contains(ip) {
				continue
			}
			if !link.tunnel {
				priority = onLinkAddress
			} else if prefix > longest {
				priority = tunnelAddress
			}
			longest = prefix
		}
	}
	return priority
}

func isTunnelEndpoint(interfaces []lanInterface, addr net.Addr) bool {
	endpoint, ok := addr.(*net.TCPAddr)
	if !ok {
		return false
	}
	for _, link := range interfaces {
		for _, subnet := range link.subnets {
			if subnet.IP.Equal(endpoint.IP) {
				return link.tunnel
			}
		}
	}
	return false
}

func socketAdapter(addr net.Addr) string {
	if endpoint, ok := addr.(*net.TCPAddr); ok {
		return adapterForIP(endpoint.AddrPort().Addr())
	}
	return ""
}

func adapterForIP(ip netip.Addr) string {
	if !ip.IsValid() || ip.IsUnspecified() {
		return ""
	}
	address := ip.Unmap().WithZone("")
	adapters, _ := net.Interfaces()
	var name string
	for _, adapter := range adapters {
		if zone := ip.Zone(); zone != "" && zone != adapter.Name && zone != strconv.Itoa(adapter.Index) {
			continue
		}
		addrs, _ := adapter.Addrs()
		for _, addr := range addrs {
			subnet, ok := addr.(*net.IPNet)
			if !ok || !subnet.IP.Equal(net.IP(address.AsSlice())) {
				continue
			}
			if name != "" {
				return "" // More than one adapter owns this unscoped address.
			}
			name = adapterLabel(adapter.Name)
			break
		}
	}
	return name
}

func adapterLabel(name string) string {
	normalized := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.HasPrefix(normalized, "zt") && !strings.Contains(normalized, "zerotier"):
		return "ZeroTier (" + name + ")"
	case normalized == "meta", strings.Contains(normalized, "meta tunnel"),
		strings.Contains(normalized, "mihomo"), strings.Contains(normalized, "clash"):
		return "Clash TUN (" + name + ")"
	default:
		return name
	}
}
