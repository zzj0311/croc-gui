package main

import (
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode"
)

type transferPath struct {
	SourceAdapters      []string `json:"sourceAdapters,omitempty"`
	DestinationAdapters []string `json:"destinationAdapters,omitempty"`
	FellBack            bool     `json:"fellBack,omitempty"`
	PayloadTransport    string   `json:"payloadTransport,omitempty"`
	FallbackReason      string   `json:"fallbackReason,omitempty"`
	NativeP2PIssue      string   `json:"nativeP2PIssue,omitempty"`
	RouteNote           string   `json:"routeNote,omitempty"`
}

func (m *jobs) recordTransport(j *job, via route, mode string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch mode {
	case "p2p-setup-failed", "p2p-listener-failed", "p2p-peer-failed":
		switch mode {
		case "p2p-listener-failed":
			j.NativeP2PIssue = "Native P2P could not start its listener"
		case "p2p-peer-failed":
			j.NativeP2PIssue = "Native P2P could not connect to the peer"
		default:
			if j.NativeP2PIssue == "" {
				j.NativeP2PIssue = "Native P2P setup could not finish"
			}
		}
		return
	case "negotiating":
		if j.PayloadTransport != "" {
			return
		}
	case "tcp":
		mode = "croc-relay"
		if via == directRoute {
			mode = "direct-tcp"
		} else if j.PayloadTransport != "" && j.PayloadTransport != "croc-relay" {
			j.FellBack = true
			if j.NativeP2PIssue == "" {
				j.NativeP2PIssue = "Native P2P fell back to the croc relay"
			}
		}
	default:
		j.SourceAdapters, j.DestinationAdapters = nil, nil
	}
	j.PayloadTransport = mode
}

const (
	maxPathAdapters = 32
	rateLifetime    = 3 * time.Second
)

// Keep published snapshots immutable while jobs and peer status calls evolve.
func addAdapters(current []string, names ...string) []string {
	result := current
	for _, name := range names {
		if len(result) >= maxPathAdapters {
			break
		}
		name = strings.TrimSpace(name)
		if name == "" || len(name) > 512 || strings.ContainsFunc(name, unicode.IsControl) || slices.Contains(result, name) {
			continue
		}
		if len(result) == len(current) {
			result = slices.Clone(current)
		}
		result = append(result, name)
	}
	if len(result) != len(current) {
		slices.Sort(result)
	}
	return result
}

type payloadMeter struct {
	at, lastData time.Time
	bytes        int64
	rate         float64
}

func (m *payloadMeter) observe(now time.Time, bytes int64) {
	if bytes < 0 {
		return
	}
	if m.at.IsZero() || bytes < m.bytes {
		*m = payloadMeter{at: now, bytes: bytes}
		return
	}
	elapsed := now.Sub(m.at)
	if elapsed >= time.Second {
		m.rate = float64(bytes-m.bytes) / elapsed.Seconds()
		if bytes > m.bytes {
			m.lastData = now
		}
		m.at, m.bytes = now, bytes
	}
}

func (j *job) liveRate(now time.Time) float64 {
	if j.State == "transferring" && now.Sub(j.meter.lastData) <= rateLifetime {
		return j.meter.rate
	}
	return 0
}

func (m *jobs) senderPath(j *job, via route, path crocPath) {
	// A sender hosting croc connects over loopback. For a destination-hosted
	// transfer the croc client dials an external endpoint even on direct TCP.
	if via != relayRoute {
		return
	}
	adapter := adapterForIP(path.local)
	m.mu.Lock()
	defer m.mu.Unlock()
	j.SourceAdapters = addAdapters(j.SourceAdapters, adapter)
}

func (m *jobs) receiverPath(j *job, a *receiveAttempt, via route, path crocPath) {
	adapter := adapterForIP(path.local)
	m.mu.Lock()
	defer m.mu.Unlock()
	j.DestinationAdapters = addAdapters(j.DestinationAdapters, adapter)
	a.result.DestinationAdapters = j.DestinationAdapters
	a.result.PayloadStarted = true
	if via == directRoute && !a.destinationHosted {
		// IPv6 scopes belong to the observer. The sender matches its own IP.
		source := path.remote.WithZone("")
		if !slices.Contains(a.result.ObservedSource, source) && len(a.result.ObservedSource) < maxPathAdapters {
			a.result.ObservedSource = append(slices.Clone(a.result.ObservedSource), source)
		}
	}
}

func (m *jobs) sourceStatus(j *job, attempt string) jobRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return jobRequest{ID: j.ID, Attempt: attempt, SourceAdapters: j.SourceAdapters,
		FellBack: j.FellBack, FallbackReason: j.FallbackReason, NativeP2PIssue: j.NativeP2PIssue}
}

func (m *jobs) recordReceiverPath(j *job, via route, result receiveResult, mapped map[netip.Addr]string) {
	var source []string
	if via == directRoute {
		for _, ip := range result.ObservedSource[:min(len(result.ObservedSource), maxPathAdapters)] {
			name, seen := mapped[ip]
			if !seen && len(mapped) < maxPathAdapters {
				name = adapterForIP(ip.WithZone(""))
				mapped[ip] = name
			}
			source = addAdapters(source, name)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j.SourceAdapters = addAdapters(j.SourceAdapters, source...)
	j.DestinationAdapters = addAdapters(j.DestinationAdapters, result.DestinationAdapters...)
	if via == relayRoute && j.NativeP2PIssue == "" && len(result.NativeP2PIssue) <= 160 {
		j.NativeP2PIssue = result.NativeP2PIssue
	}
	if result.State == "complete" && result.Resumed != nil && *result.Resumed >= 0 && *result.Resumed <= j.Bytes {
		j.Resumed = *result.Resumed
	}
}
