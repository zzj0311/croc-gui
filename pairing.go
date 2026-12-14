package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	pairingProtocol = "crocgui-pairing/1"
	pairCodePrefix  = "crocgui-pair:"
	pairingLifetime = 5 * time.Minute
	maxPairings     = 32
)

type pairingView struct {
	ID           string `json:"id"`
	Peer         string `json:"peer,omitempty"`
	Name         string `json:"name"`
	Code         string `json:"code,omitempty"`
	Status       string `json:"status"`
	Incoming     bool   `json:"incoming,omitempty"`
	Introduction bool   `json:"introduction,omitempty"`
}

type pairingDecision struct {
	allow  bool
	read   bool
	update bool
}

type pairingExchange struct {
	pairingView
	expires  time.Time
	decision chan pairingDecision
}

type pairingManager struct {
	ctx          context.Context
	store        *store
	links        *links
	mu           sync.Mutex
	exchanges    map[string]*pairingExchange
	introSlots   chan struct{}
	introRunning map[string]bool
}

func newPairing(ctx context.Context, s *store, l *links) *pairingManager {
	return &pairingManager{ctx: ctx, store: s, links: l, exchanges: make(map[string]*pairingExchange), introSlots: make(chan struct{}, 4), introRunning: make(map[string]bool)}
}

func (m *pairingManager) views() []pairingView {
	m.mu.Lock()
	defer m.mu.Unlock()
	var views []pairingView
	m.pruneLocked()
	for _, x := range m.exchanges {
		views = append(views, x.pairingView)
	}
	views = append(views, m.introductionViews()...)
	slices.SortFunc(views, func(a, b pairingView) int { return strings.Compare(a.ID, b.ID) })
	return views
}

func (m *pairingManager) pruneLocked() {
	for id, x := range m.exchanges {
		if time.Now().After(x.expires) {
			delete(m.exchanges, id)
		}
	}
}

func (m *pairingManager) newExchange(incoming bool) (*pairingExchange, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked()
	if len(m.exchanges) >= maxPairings {
		return nil, errors.New("too many pairing requests")
	}
	x := &pairingExchange{
		pairingView: pairingView{ID: randomID(), Name: "Connecting", Status: "connecting", Incoming: incoming},
		expires:     time.Now().Add(pairingLifetime), decision: make(chan pairingDecision, 1),
	}
	m.exchanges[x.ID] = x
	return x, nil
}

func (m *pairingManager) setStatus(x *pairingExchange, status string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	x.Status = status
	if status != "pending" {
		x.Code = ""
	}
}

func (m *pairingManager) decide(id string, decision pairingDecision) error {
	m.mu.Lock()
	x := m.exchanges[id]
	if x != nil && x.Incoming && x.Status == "pending" && time.Now().Before(x.expires) {
		select {
		case x.decision <- decision:
			x.Status = "connecting"
			m.mu.Unlock()
			return nil
		default:
		}
	}
	m.mu.Unlock()
	return m.decideIntroduction(id, decision)
}

func (m *pairingManager) tlsConfig(expected string, client bool) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{m.store.cert},
		ClientAuth: tls.RequireAnyClientCert, InsecureSkipVerify: client, // Verify the discovery pin or compare the session code below.
		NextProtos: []string{pairingProtocol},
		VerifyConnection: func(s tls.ConnectionState) error {
			if s.NegotiatedProtocol != pairingProtocol || len(s.PeerCertificates) != 1 {
				return errors.New("peer does not support this pairing protocol")
			}
			id, err := certID(s.PeerCertificates[0])
			if err != nil || (expected != "" && id != expected) || id == m.store.id {
				return errors.New("unexpected pairing identity")
			}
			return nil
		},
	}
}

type pairHello struct {
	Invite string `json:"invite"`
	Proof  string `json:"proof,omitempty"`
}

func writePair(conn net.Conn, method string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return (&session{conn: conn, done: make(chan struct{})}).send(packet{ID: randomID(), Method: method, Body: body})
}

func (m *pairingManager) savePair(p peer, read, update bool) error {
	return m.store.update(func(cfg *settings) error {
		if old, ok := cfg.Peers[p.ID]; ok {
			if !slices.Equal(old.Exchange, p.Exchange) {
				return errors.New("the device exchange key has changed")
			}
			return nil
		}
		p.Read, p.Update = read, update
		cfg.Peers[p.ID] = p
		return nil
	})
}

func (m *pairingManager) accept(conn *tls.Conn) {
	x, err := m.newExchange(true)
	if err != nil {
		_ = conn.Close()
		return
	}
	go m.exchange(conn, x, false, "")
}

func (m *pairingManager) exchange(conn *tls.Conn, x *pairingExchange, client bool, secret string) {
	defer conn.Close()
	ctx, cancel := context.WithDeadline(m.ctx, x.expires)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	status := "failed"
	defer func() {
		if status == "failed" && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			status = "expired"
		}
		m.setStatus(x, status)
	}()
	_ = conn.SetReadDeadline(x.expires)
	state := conn.ConnectionState()
	remoteID, err := certID(state.PeerCertificates[0])
	if err != nil {
		return
	}
	caller, receiver := remoteID, m.store.id
	if client {
		caller, receiver = receiver, caller
	}
	key, err := state.ExportKeyingMaterial("crocgui pairing", []byte(caller+receiver), 32)
	if err != nil {
		return
	}
	proof := func(id string) string {
		if secret == "" {
			return ""
		}
		h := hmac.New(sha256.New, []byte(secret))
		h.Write(key)
		h.Write([]byte(id))
		return hex.EncodeToString(h.Sum(nil))
	}
	sendHello := func() error {
		return writePair(conn, "pair-hello", pairHello{Invite: m.store.invite(), Proof: proof(m.store.id)})
	}
	if client && sendHello() != nil {
		return
	}
	msg, err := readPacketLimit(conn, 4096)
	var hello pairHello
	if err != nil || msg.Method != "pair-hello" || len(msg.Body) > 4096 ||
		json.Unmarshal(msg.Body, &hello) != nil || !hmac.Equal([]byte(hello.Proof), []byte(proof(remoteID))) {
		return
	}
	peer, err := m.store.parseInvite(hello.Invite)
	if err != nil || peer.ID != remoteID {
		return
	}
	if !client && sendHello() != nil {
		return
	}
	m.mu.Lock()
	x.Name, x.Peer, x.Status = peer.Name, peer.ID, "pending"
	if secret == "" {
		x.Code = fmt.Sprintf("%06d", binary.BigEndian.Uint32(key[:4])%1_000_000)
	}
	m.mu.Unlock()
	if client {
		msg, err := readPacketLimit(conn, 4096)
		if err != nil {
			return
		}
		if msg.Method == "pair-declined" {
			status = "declined"
			return
		}
		if msg.Method == "pair-approved" && m.savePair(peer, true, true) == nil {
			status = "approved"
		}
		return
	}
	decision := pairingDecision{allow: true, read: true, update: true}
	if secret == "" || m.store.snapshot().AskPairing {
		select {
		case decision = <-x.decision:
		case <-ctx.Done():
			status = "expired"
			return
		}
	}
	if !decision.allow {
		_ = writePair(conn, "pair-declined", nil)
		status = "declined"
		return
	}
	if m.savePair(peer, decision.read, decision.update) == nil {
		status = "approved"
		_ = writePair(conn, "pair-approved", nil)
	}
}

func (m *pairingManager) startDirect(id, address string) error {
	var candidates []string
	if address != "" {
		if !validDirectAddress(address) {
			return errors.New("enter the peer's direct address as host:port")
		}
		candidates = []string{address}
	} else {
		for _, d := range m.links.discoveries() {
			if d.ID == id {
				candidates = d.Addresses
				break
			}
		}
	}
	if len(candidates) == 0 {
		return errors.New("select a nearby device or enter its direct address")
	}
	x, err := m.newExchange(false)
	if err != nil {
		return err
	}
	go func() {
		dialer := tls.Dialer{Config: m.tlsConfig(id, true), NetDialer: &net.Dialer{Timeout: 3 * time.Second}}
		for _, candidate := range candidates[:min(len(candidates), maxPeerEndpoints)] {
			raw, err := dialer.DialContext(m.ctx, "tcp", candidate)
			if err == nil {
				m.exchange(raw.(*tls.Conn), x, true, "")
				return
			}
		}
		m.setStatus(x, "unreachable or upgrade required")
	}()
	return nil
}

func (m *pairingManager) startRelayPair(secret string, client bool) error {
	cfg := m.store.snapshot().Relay
	if cfg.Address == "" {
		return errors.New("configure the same croc relay on both devices")
	}
	x, err := m.newExchange(!client)
	if err != nil {
		return err
	}
	go func() {
		ctx, cancel := context.WithDeadline(m.ctx, x.expires)
		defer cancel()
		sum := sha256.Sum256([]byte("crocgui pairing room v1 " + secret))
		for ctx.Err() == nil {
			raw, _, err := joinRelay(ctx, cfg, "pair-"+hex.EncodeToString(sum[:]))
			if err == nil {
				conn := tls.Server(raw, m.tlsConfig("", false))
				if client {
					conn = tls.Client(raw, m.tlsConfig("", true))
				}
				handshake, done := context.WithTimeout(ctx, 7*time.Second)
				err = conn.HandshakeContext(handshake)
				done()
				if err == nil {
					m.exchange(conn, x, client, secret)
					return
				}
				_ = raw.Close()
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
		m.setStatus(x, "expired")
	}()
	return nil
}

func (a *api) pairingAction(w http.ResponseWriter, r *http.Request) {
	if a.pairing == nil {
		http.NotFound(w, r)
		return
	}
	var req struct {
		ID      string   `json:"id"`
		Address string   `json:"address"`
		Code    string   `json:"code"`
		Read    bool     `json:"read"`
		Update  bool     `json:"update"`
		Peers   []string `json:"peers"`
	}
	if !decode(w, r, &req) {
		return
	}
	m := a.pairing
	var err error
	var value any
	switch r.PathValue("action") {
	case "request":
		err = m.startDirect(req.ID, strings.TrimSpace(req.Address))
	case "code":
		secret := randomID() + randomID()
		err = m.startRelayPair(secret, false)
		value = map[string]string{"code": pairCodePrefix + secret}
	case "join":
		secret, ok := strings.CutPrefix(strings.TrimSpace(req.Code), pairCodePrefix)
		if !ok || !validHex(secret, 64) {
			err = errors.New("enter a fresh one-time pairing code")
		} else {
			err = m.startRelayPair(secret, true)
		}
	case "accept", "decline":
		err = m.decide(req.ID, pairingDecision{r.PathValue("action") == "accept", req.Read, req.Update})
	case "introduce":
		err = m.startIntroductions(req.ID, req.Peers)
	default:
		http.NotFound(w, r)
		return
	}
	reply(w, value, err)
}
