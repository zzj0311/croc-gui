package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

const maxPeerEndpoints = 12

func validDirectAddress(value string) bool {
	host, port, err := net.SplitHostPort(value)
	n, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || n == 0 || len(host) > 253 {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsGlobalUnicast() && ip.Zone() == ""
	}
	for label := range strings.SplitSeq(strings.TrimSuffix(host, "."), ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, ch := range strings.ToLower(label) {
			if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
				return false
			}
		}
	}
	return true
}

func (l *links) lanEndpoints() []string {
	port := strconv.Itoa(l.listener.Addr().(*net.TCPAddr).Port)
	var result []string
	for _, adapter := range l.advertisedInterfaces() {
		if adapter.tunnel {
			continue
		}
		for _, subnet := range adapter.subnets {
			if subnet.IP.IsPrivate() && len(result) < maxPeerEndpoints {
				result = append(result, net.JoinHostPort(subnet.IP.String(), port))
			}
		}
	}
	return result
}

func (l *links) advertisedInterfaces() []lanInterface {
	all := lanInterfaces()
	bound := l.listener.Addr().(*net.TCPAddr).IP
	if bound.IsUnspecified() {
		return all
	}
	var selected []lanInterface
	for _, adapter := range all {
		for _, subnet := range adapter.subnets {
			if bound.Equal(subnet.IP) {
				adapter.subnets = []*net.IPNet{subnet}
				selected = append(selected, adapter)
				break
			}
		}
	}
	return selected
}

func (l *links) startProbe(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.probing[id] || time.Now().Before(l.probeAfter[id]) {
		return false
	}
	l.probing[id] = true
	return true
}

func (l *links) probeDirect(p peer, nearby []string) {
	addresses := slices.Clone(nearby)
	if relay := l.current(p.ID, relayRoute); relay != nil {
		ctx, cancel := context.WithTimeout(l.ctx, 3*time.Second)
		var endpoints []string
		err := relay.call(ctx, "lan-endpoints", nil, &endpoints)
		cancel()
		if err == nil && len(endpoints) <= maxPeerEndpoints {
			for _, value := range endpoints {
				host, _, _ := net.SplitHostPort(value)
				if ip := net.ParseIP(host); ip.IsPrivate() && validDirectAddress(value) && !slices.Contains(addresses, value) {
					addresses = append(addresses, value)
				}
			}
		}
	}
	issue := l.dialLAN(p.ID, addresses, p.DirectAddress)
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.probing, p.ID)
	if saved, ok := l.store.snapshot().Peers[p.ID]; ok && saved.DirectAddress == p.DirectAddress {
		l.probeAfter[p.ID] = time.Now().Add(10 * time.Second)
		l.directIssue[p.ID] = issue
	}
}

func (l *links) directStatus(id string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.directIssue[id]
}

func (l *links) peerEndpoints(s *session) ([]string, error) {
	if _, ok := l.store.snapshot().Peers[s.peer]; !ok {
		return nil, errors.New("device is no longer paired")
	}
	return l.lanEndpoints(), nil
}
