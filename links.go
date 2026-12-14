package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/grandcat/zeroconf"
)

const (
	serviceType = "_crocgui._tcp"
	linkProto   = "crocgui-control/1"
	maxMessage  = 4 << 20
)

type route string

const (
	directRoute route = "direct"
	relayRoute  route = "relay"
)

type packet struct {
	ID     string          `json:"id"`
	Method string          `json:"method,omitempty"`
	Body   json.RawMessage `json:"body,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type afterRPCReply struct {
	body any
	done func()
}

type session struct {
	peer      string
	route     route
	adapter   string
	tunnel    bool
	preferred bool
	conn      net.Conn
	writeMu   sync.Mutex
	mu        sync.Mutex
	pending   map[string]chan packet
	done      chan struct{}
	closeOnce sync.Once
}

func (s *session) close() {
	s.closeOnce.Do(func() {
		close(s.done)
		_ = s.conn.Close()
	})
}

func (s *session) alive() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

func (s *session) send(p packet) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if len(data) > maxMessage {
		return errors.New("peer message is too large")
	}
	frame := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(frame, uint32(len(data)))
	copy(frame[4:], data)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := s.conn.Write(frame); err != nil {
		s.close()
		return err
	}
	return nil
}

func readPacket(reader io.Reader) (packet, error) {
	return readPacketLimit(reader, maxMessage)
}

func readPacketLimit(reader io.Reader, limit uint32) (packet, error) {
	var header [4]byte
	var p packet
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return p, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > limit {
		return p, errors.New("invalid peer message size")
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(reader, data); err != nil {
		return p, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, err
	}
	if len(p.ID) != 32 || len(p.Method) > 32 {
		return p, errors.New("invalid peer message")
	}
	return p, nil
}

func (s *session) call(ctx context.Context, method string, in, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	id := randomID()
	reply := make(chan packet, 1)
	s.mu.Lock()
	s.pending[id] = reply
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()
	if err := s.send(packet{ID: id, Method: method, Body: data}); err != nil {
		return err
	}
	var msg packet
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.done:
		// The peer may close right after acknowledging a restart.
		select {
		case msg = <-reply:
		default:
			return errors.New("peer disconnected")
		}
	case msg = <-reply:
	}
	if msg.Error != "" {
		return peerError(msg.Error)
	}
	if out != nil {
		return json.Unmarshal(msg.Body, out)
	}
	return nil
}

type peerError string

func (e peerError) Error() string { return string(e) }

type discovery struct {
	ID        string
	Name      string
	Addresses []string
	Seen      time.Time
}

type links struct {
	ctx   context.Context
	store *store
	rpc   func(*session, string, json.RawMessage) (any, error)

	mu          sync.Mutex
	nearby      map[string]discovery
	sessions    map[string]map[route]*session
	relayConfig relayConfig
	relayWork   map[string]context.CancelFunc
	forcedRelay map[string]time.Time
	listener    net.Listener
	probing     map[string]bool
	probeAfter  map[string]time.Time
	directIssue map[string]string
	pairing     *pairingManager
}

func startLinks(ctx context.Context, s *store, bind string, rpc func(*session, string, json.RawMessage) (any, error)) (*links, error) {
	listener, err := net.Listen("tcp", bind)
	if err != nil {
		return nil, err
	}
	l := &links{
		ctx: ctx, store: s, rpc: rpc, listener: listener,
		nearby: make(map[string]discovery), sessions: make(map[string]map[route]*session),
		relayWork: make(map[string]context.CancelFunc), forcedRelay: make(map[string]time.Time),
		probing: make(map[string]bool), probeAfter: make(map[string]time.Time), directIssue: make(map[string]string),
	}
	context.AfterFunc(ctx, func() {
		_ = listener.Close()
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, routes := range l.sessions {
			for _, s := range routes {
				s.close()
			}
		}
	})
	return l, nil
}

func (l *links) run() {
	go l.accept()
	go l.discover()
	go l.maintain()
}

func (l *links) discover() {
	port := l.listener.Addr().(*net.TCPAddr).Port
	id := l.store.id
	var server *zeroconf.Server
	var name string
	var registeredAddresses []string
	defer func() {
		if server != nil {
			server.Shutdown()
		}
	}()
	for l.ctx.Err() == nil {
		currentName := l.store.snapshot().Name
		lan := l.advertisedInterfaces()
		interfaces, addresses := multicastInterfaces(lan)
		if server == nil || name != currentName || !slices.Equal(registeredAddresses, addresses) {
			if server != nil {
				server.Shutdown()
				server = nil
			}
			name, registeredAddresses = currentName, addresses
			if len(interfaces) > 0 {
				var ips []string
				for _, address := range addresses {
					_, ip, _ := strings.Cut(address, " ")
					ips = append(ips, ip)
				}
				server, _ = zeroconf.RegisterProxy("Croc GUI "+id[:12], serviceType, "local.", port,
					"crocgui-"+id[:12], ips, []string{"id=" + id, "name=" + name}, interfaces)
			}
		}
		l.browse(interfaces)
	}
}

func (l *links) browse(interfaces []net.Interface) {
	ctx, cancel := context.WithTimeout(l.ctx, 20*time.Second)
	defer cancel()
	if len(interfaces) == 0 {
		<-ctx.Done()
		return
	}
	resolver, err := zeroconf.NewResolver(zeroconf.SelectIfaces(interfaces))
	if err != nil {
		<-ctx.Done()
		return
	}
	entries := make(chan *zeroconf.ServiceEntry, 32)
	if err := resolver.Browse(ctx, serviceType, "local.", entries); err != nil {
		<-ctx.Done()
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case entry, ok := <-entries:
			if !ok {
				return
			}
			l.noteDiscovery(entry)
		}
	}
}

func (l *links) noteDiscovery(entry *zeroconf.ServiceEntry) {
	d := discovery{Seen: time.Now()}
	for _, item := range entry.Text {
		key, value, _ := strings.Cut(item, "=")
		switch key {
		case "id":
			d.ID = value
		case "name":
			d.Name = value
		}
	}
	if !validHex(d.ID, 64) || d.ID == l.store.id || !validName(d.Name) ||
		entry.Port < 1 || entry.Port > 65535 || entry.TTL == 0 {
		return
	}
	for _, ip := range append(entry.AddrIPv4, entry.AddrIPv6...) {
		if ip.IsGlobalUnicast() {
			d.Addresses = append(d.Addresses, net.JoinHostPort(ip.String(), strconv.Itoa(entry.Port)))
		}
	}
	if len(d.Addresses) == 0 {
		return
	}
	l.mu.Lock()
	l.nearby[d.ID] = d
	l.mu.Unlock()
}

func (l *links) accept() {
	active := make(chan struct{}, 32)
	for {
		conn, err := l.listener.Accept()
		if err != nil {
			return
		}
		select {
		case active <- struct{}{}:
			go func() {
				defer func() { <-active }()
				_ = l.secure(l.ctx, conn, "", directRoute, false)
			}()
		default:
			_ = conn.Close()
		}
	}
}

func (l *links) tlsConfig(expected string, client bool) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{l.store.cert},
		ClientAuth: tls.RequireAnyClientCert, InsecureSkipVerify: client, // Peer keys are pinned below.
		NextProtos: []string{linkProto},
		VerifyConnection: func(state tls.ConnectionState) error {
			if state.NegotiatedProtocol != linkProto || len(state.PeerCertificates) != 1 {
				return errors.New("invalid Croc GUI peer certificate")
			}
			id, err := certID(state.PeerCertificates[0])
			if err != nil {
				return err
			}
			if expected != "" && id != expected {
				return errors.New("peer identity changed")
			}
			if _, ok := l.store.snapshot().Peers[id]; !ok {
				return errors.New("pair this device first")
			}
			return nil
		},
	}
}

func certID(cert *x509.Certificate) (string, error) {
	key, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok {
		return "", errors.New("invalid Croc GUI peer key")
	}
	return keyID(key), nil
}

func (l *links) secure(ctx context.Context, raw net.Conn, expected string, via route, client bool) error {
	deadline, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	stop := context.AfterFunc(deadline, func() { _ = raw.Close() })
	conn := tls.Server(raw, l.tlsConfig(expected, false))
	if client {
		conn = tls.Client(raw, l.tlsConfig(expected, true))
	} else if via == directRoute && l.pairing != nil {
		config := l.tlsConfig(expected, false)
		config.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			if slices.Contains(hello.SupportedProtos, pairingProtocol) {
				return l.pairing.tlsConfig("", false), nil
			}
			return nil, nil
		}
		conn = tls.Server(raw, config)
	}
	if err := conn.HandshakeContext(deadline); err != nil {
		stop()
		_ = raw.Close()
		return err
	}
	if !stop() {
		_ = raw.Close()
		return deadline.Err()
	}
	id, _ := certID(conn.ConnectionState().PeerCertificates[0])
	if conn.ConnectionState().NegotiatedProtocol == pairingProtocol && l.pairing != nil {
		l.pairing.accept(conn)
		return nil
	}
	s := &session{
		peer: id, route: via, conn: conn, preferred: client == (l.store.id < id),
		adapter: socketAdapter(raw.LocalAddr()),
		pending: make(map[string]chan packet), done: make(chan struct{}),
	}
	if via == directRoute {
		s.tunnel = isTunnelEndpoint(lanInterfaces(), raw.LocalAddr())
	}
	if !l.register(s, ctx) {
		s.close()
		return errors.New("another peer connection is active")
	}
	go s.readLoop(l.rpc)
	go s.heartbeat(ctx)
	return nil
}

func (l *links) register(s *session, ctx context.Context) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.store.snapshot().Peers[s.peer]; !ok || ctx.Err() != nil {
		return false
	}
	routes := l.sessions[s.peer]
	if routes == nil {
		routes = make(map[route]*session)
		l.sessions[s.peer] = routes
	}
	if current := routes[s.route]; current != nil && current.alive() {
		if current.tunnel != s.tunnel {
			if s.tunnel {
				return false
			}
		} else if current.preferred || !s.preferred {
			return false
		}
		current.close()
	}
	forced := time.Now().Before(l.forcedRelay[s.peer])
	if old := routes[directRoute]; s.route == relayRoute && old != nil && old.alive() && !forced {
		return false
	}
	routes[s.route] = s
	if old := routes[relayRoute]; s.route == directRoute && old != nil && !forced {
		old.close()
	}
	return true
}

func (s *session) readLoop(handler func(*session, string, json.RawMessage) (any, error)) {
	defer s.close()
	active := make(chan struct{}, 16)
	for {
		msg, err := readPacket(s.conn)
		if err != nil {
			return
		}
		if msg.Method == "" {
			s.mu.Lock()
			reply := s.pending[msg.ID]
			s.mu.Unlock()
			if reply != nil {
				select {
				case reply <- msg:
				default:
				}
			}
			continue
		}
		select {
		case active <- struct{}{}:
			go func() {
				defer func() { <-active }()
				result, err := handler(s, msg.Method, msg.Body)
				if after, ok := result.(afterRPCReply); ok {
					result = after.body
					defer after.done()
				}
				resp := packet{ID: msg.ID}
				if err != nil {
					resp.Error = err.Error()
				} else {
					resp.Body, err = json.Marshal(result)
					if err != nil || len(resp.Body) > maxMessage-1024 {
						resp.Body = nil
						resp.Error = "peer response is too large"
					}
				}
				_ = s.send(resp)
			}()
		default:
			_ = s.send(packet{ID: msg.ID, Error: "peer is busy"})
		}
	}
}

func (s *session) heartbeat(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.close()
			return
		case <-s.done:
			return
		case <-ticker.C:
			probe, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := s.call(probe, "ping", nil, nil)
			cancel()
			if err != nil {
				s.close()
				return
			}
		}
	}
}

func (l *links) current(id string, only route) *session {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, via := range []route{directRoute, relayRoute} {
		if only != "" && via != only {
			continue
		}
		if s := l.sessions[id][via]; s != nil && s.alive() {
			return s
		}
	}
	return nil
}

func (l *links) call(ctx context.Context, id, method string, in, out any) error {
	s := l.current(id, "")
	if s == nil {
		return errors.New("device is offline")
	}
	return s.call(ctx, method, in, out)
}

func (l *links) drop(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.sessions[id] {
		s.close()
	}
	delete(l.sessions, id)
	delete(l.forcedRelay, id)
	if cancel := l.relayWork[id]; cancel != nil {
		cancel()
		delete(l.relayWork, id)
	}
}

func (l *links) discoveries() []discovery {
	l.mu.Lock()
	defer l.mu.Unlock()
	result := make([]discovery, 0, len(l.nearby))
	for id, d := range l.nearby {
		if time.Since(d.Seen) > 60*time.Second {
			delete(l.nearby, id)
			continue
		}
		result = append(result, d)
	}
	return result
}

func (l *links) maintain() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for l.ctx.Err() == nil {
		cfg := l.store.snapshot()
		nearby := make(map[string][]string)
		for _, d := range l.discoveries() {
			nearby[d.ID] = d.Addresses
		}
		for id, p := range cfg.Peers {
			if s := l.current(id, directRoute); (s == nil || s.tunnel) && l.startProbe(id) {
				go l.probeDirect(p, nearby[id])
			}
		}
		l.updateRelayWorkers(cfg)
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (l *links) dialLAN(id string, addresses []string, manual string) string {
	interfaces := lanInterfaces()
	type candidate struct {
		address  string
		priority int
	}
	candidates := make([]candidate, 0, len(addresses)+1)
	for _, address := range addresses {
		if address == manual {
			continue
		}
		host, _, _ := net.SplitHostPort(address)
		candidates = append(candidates, candidate{address, lanAddressPriority(interfaces, net.ParseIP(host))})
	}
	slices.SortStableFunc(candidates, func(a, b candidate) int { return a.priority - b.priority })
	if manual != "" {
		candidates = append([]candidate{{manual, onLinkAddress}}, candidates...)
	}
	issue := "No direct address discovered"
	for _, candidate := range candidates {
		current := l.current(id, directRoute)
		if l.ctx.Err() != nil || current != nil && !current.tunnel {
			return ""
		}
		if current != nil && candidate.priority != onLinkAddress {
			continue
		}
		dialer := net.Dialer{Timeout: 750 * time.Millisecond}
		conn, err := dialer.DialContext(l.ctx, "tcp", candidate.address)
		if err != nil {
			if issue != "Direct peer authentication failed" {
				issue = "Direct peer TCP port unreachable"
			}
			continue
		}
		if l.secure(l.ctx, conn, id, directRoute, true) == nil || l.current(id, directRoute) != nil {
			return ""
		}
		issue = "Direct peer authentication failed"
	}
	return issue
}

func (l *links) updateRelayWorkers(cfg settings) {
	l.mu.Lock()
	defer l.mu.Unlock()
	changed := cfg.Relay != l.relayConfig
	l.relayConfig = cfg.Relay
	for id, cancel := range l.relayWork {
		if _, ok := cfg.Peers[id]; changed || !ok {
			cancel()
			if s := l.sessions[id][relayRoute]; s != nil {
				s.close()
			}
			delete(l.relayWork, id)
		}
	}
	if cfg.Relay.Address == "" {
		return
	}
	for id, p := range cfg.Peers {
		if l.relayWork[id] == nil {
			ctx, cancel := context.WithCancel(l.ctx)
			l.relayWork[id] = cancel
			go l.keepRelay(ctx, cfg.Relay, p)
		}
	}
}

func (l *links) keepRelay(ctx context.Context, cfg relayConfig, p peer) {
	room, err := l.store.room(p)
	if err != nil {
		return
	}
	delay := 3 * time.Second
	for ctx.Err() == nil {
		needed, active := l.shouldUseRelay(p.ID), l.current(p.ID, relayRoute)
		if !needed && active != nil {
			active.close()
		}
		if needed && active == nil {
			raw, _, err := joinRelay(ctx, cfg, room)
			if err == nil && l.secure(ctx, raw, p.ID, relayRoute, l.store.id < p.ID) == nil {
				delay = 3 * time.Second
			} else {
				delay = min(delay*2, 30*time.Second)
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

func (l *links) forceRelay(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.forcedRelay[id] = time.Now().Add(2 * time.Minute)
}

func (l *links) shouldUseRelay(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	direct := l.sessions[id][directRoute]
	return direct == nil || !direct.alive() || time.Now().Before(l.forcedRelay[id])
}

func (l *links) waitRoute(ctx context.Context, id string, via route) (*session, error) {
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if s := l.current(id, via); s != nil {
			return s, nil
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return nil, fmt.Errorf("no %s connection to this device", via)
}
