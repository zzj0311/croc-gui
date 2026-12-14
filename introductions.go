package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

const introductionTTL = 24 * time.Hour

type enrollment struct {
	New     string    `json:"new"`
	Target  string    `json:"target"`
	Expires time.Time `json:"expires"`
	Status  string    `json:"status"`
}

type introduction struct {
	Sponsor   string    `json:"sponsor"`
	Peer      peer      `json:"peer"`
	Expires   time.Time `json:"expires"`
	Status    string    `json:"status"`
	Committed bool      `json:"committed,omitempty"`
}

type introductionRequest struct {
	ID      string    `json:"id"`
	Invite  string    `json:"invite"`
	Expires time.Time `json:"expires"`
	Commit  bool      `json:"commit,omitempty"`
}

func (m *pairingManager) introductionViews() []pairingView {
	cfg := m.store.snapshot()
	now := time.Now()
	var result []pairingView
	for id, e := range cfg.Enrollment {
		if now.After(e.Expires.Add(introductionTTL)) {
			continue
		}
		status := e.Status
		if status == "pending" && now.After(e.Expires) {
			status = "expired"
		}
		target, newcomer := cfg.Peers[e.Target].Name, cfg.Peers[e.New].Name
		result = append(result, pairingView{ID: id, Peer: e.Target, Name: newcomer + " → " + target, Status: status, Introduction: true})
	}
	for id, i := range cfg.Introductions {
		if now.After(i.Expires) || i.Committed || i.Status != "pending" {
			continue
		}
		result = append(result, pairingView{ID: id, Peer: i.Peer.ID, Name: i.Peer.Name, Incoming: true, Status: i.Status, Introduction: true})
	}
	return result
}

func (m *pairingManager) startIntroductions(newID string, targets []string) error {
	if len(targets) == 0 || len(targets) > maxPairings {
		return errors.New("choose up to 32 existing peers")
	}
	return m.store.update(func(cfg *settings) error {
		if _, ok := cfg.Peers[newID]; !ok {
			return errors.New("pair with the new device first")
		}
		now := time.Now()
		for id, item := range cfg.Enrollment {
			if now.After(item.Expires.Add(introductionTTL)) {
				delete(cfg.Enrollment, id)
			}
		}
		for _, target := range targets {
			if _, ok := cfg.Peers[target]; !ok || target == newID {
				return errors.New("choose different paired devices")
			}
			exists := false
			for _, item := range cfg.Enrollment {
				if item.New == newID && item.Target == target && item.Status == "pending" && now.Before(item.Expires) {
					exists = true
					break
				}
			}
			if !exists {
				if len(cfg.Enrollment) >= 128 {
					return errors.New("too many recent introductions")
				}
				cfg.Enrollment[randomID()] = enrollment{New: newID, Target: target, Expires: now.Add(introductionTTL), Status: "pending"}
			}
		}
		return nil
	})
}

func (m *pairingManager) maintainIntroductions() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for m.ctx.Err() == nil {
		for id, item := range m.store.snapshot().Enrollment {
			if item.Status != "pending" || time.Now().After(item.Expires) ||
				m.links.current(item.New, "") == nil || m.links.current(item.Target, "") == nil {
				continue
			}
			m.mu.Lock()
			if !m.introRunning[id] {
				select {
				case m.introSlots <- struct{}{}:
					m.introRunning[id] = true
					go m.processIntroduction(id, item)
				default:
				}
			}
			m.mu.Unlock()
		}
		select {
		case <-m.ctx.Done():
		case <-ticker.C:
		}
	}
}

func (m *pairingManager) processIntroduction(id string, item enrollment) {
	defer func() {
		m.mu.Lock()
		delete(m.introRunning, id)
		<-m.introSlots
		m.mu.Unlock()
	}()
	status, err := m.exchangeIntroduction(id, item)
	if err == peerError("unsupported peer operation") {
		status = "upgrade required"
	}
	if status != "approved" && status != "declined" && status != "upgrade required" {
		return
	}
	_ = m.store.update(func(cfg *settings) error {
		if entry, ok := cfg.Enrollment[id]; ok {
			entry.Status = status
			cfg.Enrollment[id] = entry
		}
		return nil
	})
}

func (m *pairingManager) exchangeIntroduction(id string, item enrollment) (string, error) {
	ctx, cancel := context.WithTimeout(m.ctx, 18*time.Second)
	defer cancel()
	ids := [2]string{item.New, item.Target}
	var cards [2]string
	for index, remote := range ids {
		if err := m.links.call(ctx, remote, "pair-card", nil, &cards[index]); err != nil {
			return "", err
		}
		p, err := m.store.parseInvite(cards[index])
		if err != nil || p.ID != remote {
			return "", errors.New("invalid pairing identity")
		}
	}
	pending := false
	for index, remote := range ids {
		req := introductionRequest{ID: id, Invite: cards[1-index], Expires: item.Expires}
		var status string
		if err := m.links.call(ctx, remote, "pair-introduce", req, &status); err != nil {
			return "", err
		}
		if status == "declined" {
			return status, nil
		}
		pending = pending || status != "approved"
	}
	if pending {
		return "pending", nil
	}
	for index, remote := range ids {
		req := introductionRequest{ID: id, Invite: cards[1-index], Expires: item.Expires, Commit: true}
		var status string
		if err := m.links.call(ctx, remote, "pair-introduce", req, &status); err != nil || status != "approved" {
			return "", err
		}
	}
	return "approved", nil
}

func (m *pairingManager) handleIntroduction(sponsor, method string, body json.RawMessage) (any, error) {
	if _, ok := m.store.snapshot().Peers[sponsor]; !ok {
		return nil, errors.New("device is no longer paired")
	}
	if method == "pair-card" {
		return m.store.invite(), nil
	}
	var req introductionRequest
	now := time.Now()
	if len(body) > 4096 || json.Unmarshal(body, &req) != nil || !validHex(req.ID, 32) ||
		!req.Expires.After(now) || req.Expires.After(now.Add(introductionTTL+time.Minute)) {
		return nil, errors.New("invalid or expired introduction")
	}
	p, err := m.store.parseInvite(req.Invite)
	if err != nil || p.ID == sponsor {
		return nil, errors.New("invalid introduced identity")
	}
	cfg := m.store.snapshot()
	record, known := cfg.Introductions[req.ID]
	if known && !sameIntroduction(record, sponsor, p, req.Expires) {
		return nil, errors.New("introduction identity changed")
	}
	if known && (!req.Commit || record.Status != "approved" || record.Committed) {
		return record.Status, nil
	}
	status := "pending"
	err = m.store.update(func(cfg *settings) error {
		grant, ok := cfg.Peers[sponsor]
		if !ok {
			return errors.New("device is no longer paired")
		}
		entry, exists := cfg.Introductions[req.ID]
		if exists && !sameIntroduction(entry, sponsor, p, req.Expires) {
			return errors.New("introduction identity changed")
		}
		if !exists {
			if req.Commit {
				return errors.New("approve the introduction first")
			}
			for id, old := range cfg.Introductions {
				if !old.Expires.After(now) {
					delete(cfg.Introductions, id)
				}
			}
			if len(cfg.Introductions) >= 128 {
				return errors.New("too many introductions")
			}
			p.Read, p.Update = grant.Read, grant.Update
			entry = introduction{Sponsor: sponsor, Peer: p, Expires: req.Expires, Status: "pending"}
			if old, ok := cfg.Peers[p.ID]; ok {
				if !slices.Equal(old.Exchange, p.Exchange) {
					return errors.New("the device exchange key has changed")
				}
				entry.Status, entry.Committed = "approved", true
			} else if !cfg.AskPairing {
				entry.Status = "approved"
			}
		}
		if req.Commit && entry.Status == "approved" && !entry.Committed {
			if old, ok := cfg.Peers[p.ID]; ok {
				if !slices.Equal(old.Exchange, p.Exchange) {
					return errors.New("the device exchange key has changed")
				}
			} else {
				p.Read, p.Update = entry.Peer.Read && grant.Read, entry.Peer.Update && grant.Update
				cfg.Peers[p.ID] = p
			}
			entry.Committed = true
		}
		status = entry.Status
		cfg.Introductions[req.ID] = entry
		return nil
	})
	return status, err
}

func sameIntroduction(record introduction, sponsor string, p peer, expiry time.Time) bool {
	return record.Sponsor == sponsor && record.Peer.ID == p.ID && slices.Equal(record.Peer.Exchange, p.Exchange) &&
		record.Expires.Equal(expiry)
}

func (m *pairingManager) decideIntroduction(id string, decision pairingDecision) error {
	return m.store.update(func(cfg *settings) error {
		entry, ok := cfg.Introductions[id]
		if !ok || entry.Status != "pending" || time.Now().After(entry.Expires) || cfg.Peers[entry.Sponsor].ID == "" {
			return errors.New("the pairing request is no longer pending")
		}
		entry.Status = "declined"
		if decision.allow {
			entry.Status = "approved"
			entry.Peer.Read = entry.Peer.Read && decision.read
			entry.Peer.Update = entry.Peer.Update && decision.update
		}
		cfg.Introductions[id] = entry
		return nil
	})
}
