package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const invitePrefix = "crocgui1:"

type relayConfig struct {
	Address  string `json:"address"`
	Password string `json:"password"`
}

type peer struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Exchange      []byte `json:"exchange"`
	Read          bool   `json:"read"`
	Update        bool   `json:"update,omitempty"`
	SaveTo        bool   `json:"saveTo,omitempty"`
	DirectAddress string `json:"directAddress,omitempty"`
}

type settings struct {
	Name           string                  `json:"name"`
	ReceiveDir     string                  `json:"receiveDir"`
	AutoStart      bool                    `json:"autoStart"`
	AskPairing     bool                    `json:"askPairing,omitempty"`
	Introductions  map[string]introduction `json:"introductions,omitempty"`
	Enrollment     map[string]enrollment   `json:"enrollment,omitempty"`
	Relay          relayConfig             `json:"relay"`
	GitHubToken    string                  `json:"githubToken,omitempty"`
	Peers          map[string]peer         `json:"peers"`
	Browser        browserPreferences      `json:"browser,omitempty"`
	PreviewLimitMB *int                    `json:"previewLimitMB,omitempty"`
	SigningKey     []byte                  `json:"signingKey"`
	SecretKey      []byte                  `json:"secretKey"`
}

type store struct {
	mu       sync.RWMutex
	dir      string
	settings settings
	id       string
	signing  ed25519.PrivateKey
	exchange *ecdh.PrivateKey
	cert     tls.Certificate
}

func openStore(dir string) (*store, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := makePrivateDir(dir); err != nil {
		return nil, err
	}
	s := &store{dir: dir}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &s.settings); err != nil {
			return nil, fmt.Errorf("read settings: %w", err)
		}
	case errors.Is(err, os.ErrNotExist):
		public, private, keyErr := ed25519.GenerateKey(rand.Reader)
		if keyErr != nil {
			return nil, keyErr
		}
		x, keyErr := ecdh.X25519().GenerateKey(rand.Reader)
		if keyErr != nil {
			return nil, keyErr
		}
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			return nil, homeErr
		}
		name, _ := os.Hostname()
		if !validName(name) {
			name = "This device"
		}
		s.settings = settings{
			Name: name, ReceiveDir: filepath.Join(home, "Downloads", "Croc GUI"),
			SigningKey: private.Seed(), SecretKey: x.Bytes(), Peers: make(map[string]peer),
		}
		s.id = keyID(public)
		if err := s.save(s.settings); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	if len(s.settings.SigningKey) != ed25519.SeedSize {
		return nil, errors.New("invalid saved device signing key")
	}
	s.signing = ed25519.NewKeyFromSeed(s.settings.SigningKey)
	s.exchange, err = ecdh.X25519().NewPrivateKey(s.settings.SecretKey)
	if err != nil {
		return nil, errors.New("invalid saved device exchange key")
	}
	public := s.signing.Public().(ed25519.PublicKey)
	s.id = keyID(public)
	if s.settings.Peers == nil {
		s.settings.Peers = make(map[string]peer)
	}
	// The public key is pinned. The certificate is regenerated without changing the pin.
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: new(big.Int).SetBytes(randomBytes(16)), Subject: pkix.Name{CommonName: "Croc GUI"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(1, 0, 0),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, s.signing)
	if err != nil {
		return nil, err
	}
	s.cert = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: s.signing}
	return s, nil
}

func keyID(key ed25519.PublicKey) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}

func randomBytes(size int) []byte {
	data := make([]byte, size)
	_, _ = rand.Read(data)
	return data
}

func randomID() string { return hex.EncodeToString(randomBytes(16)) }

func (s *store) snapshot() settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.settings // The peer map is replaced, never mutated after publication.
}

func (s *store) update(edit func(*settings) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.settings
	next.Peers = make(map[string]peer, len(s.settings.Peers))
	for id, p := range s.settings.Peers {
		next.Peers[id] = p
	}
	next.Introductions = cloneRecords(s.settings.Introductions)
	next.Enrollment = cloneRecords(s.settings.Enrollment)
	next.Browser.Volumes = cloneRecords(s.settings.Browser.Volumes)
	next.Browser.HiddenPaths = cloneRecords(s.settings.Browser.HiddenPaths)
	if err := edit(&next); err != nil {
		return err
	}
	if err := s.save(next); err != nil {
		return err
	}
	s.settings = next
	return nil
}

func cloneRecords[T any](records map[string]T) map[string]T {
	copy := make(map[string]T, len(records))
	for id, record := range records {
		copy[id] = record
	}
	return copy
}

func (s *store) save(value settings) error {
	file, err := os.CreateTemp(s.dir, ".settings-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(value)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), filepath.Join(s.dir, "settings.json"))
}

func validName(name string) bool {
	return name != "" && len(name) <= 100 && strings.TrimSpace(name) == name &&
		strings.IndexFunc(name, unicode.IsControl) == -1
}

type invite struct {
	Name      string `json:"name"`
	Signing   []byte `json:"signing"`
	Exchange  []byte `json:"exchange"`
	Signature []byte `json:"signature"`
}

func (i invite) message() []byte {
	var buf bytes.Buffer
	buf.WriteString("crocgui pairing v1\x00")
	buf.Write(i.Signing)
	buf.Write(i.Exchange)
	buf.WriteString(i.Name)
	return buf.Bytes()
}

func (s *store) invite() string {
	i := invite{
		Name: s.snapshot().Name, Signing: s.signing.Public().(ed25519.PublicKey),
		Exchange: s.exchange.PublicKey().Bytes(),
	}
	i.Signature = ed25519.Sign(s.signing, i.message())
	data, _ := json.Marshal(i)
	return invitePrefix + base64.RawURLEncoding.EncodeToString(data)
}

func (s *store) parseInvite(code string) (peer, error) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(code), invitePrefix)
	if !ok || len(raw) > 2048 {
		return peer{}, errors.New("paste a Croc GUI invite")
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	var i invite
	if err != nil || json.Unmarshal(data, &i) != nil || !validName(i.Name) ||
		len(i.Signing) != ed25519.PublicKeySize || len(i.Exchange) != 32 ||
		!ed25519.Verify(i.Signing, i.message(), i.Signature) {
		return peer{}, errors.New("invalid Croc GUI invite")
	}
	id := keyID(i.Signing)
	if id == s.id {
		return peer{}, errors.New("this invite belongs to this device")
	}
	public, err := ecdh.X25519().NewPublicKey(i.Exchange)
	if err == nil {
		_, err = s.exchange.ECDH(public)
	}
	if err != nil {
		return peer{}, errors.New("invalid peer exchange key")
	}
	return peer{ID: id, Name: i.Name, Exchange: i.Exchange}, nil
}

func (s *store) room(p peer) (string, error) {
	public, err := ecdh.X25519().NewPublicKey(p.Exchange)
	if err != nil {
		return "", err
	}
	secret, err := s.exchange.ECDH(public)
	if err != nil {
		return "", err
	}
	ids := min(s.id, p.ID) + max(s.id, p.ID)
	h := sha256.New()
	h.Write([]byte("crocgui relay room v1\x00"))
	h.Write(secret)
	h.Write([]byte(ids))
	return "crocgui-v1-" + hex.EncodeToString(h.Sum(nil)), nil
}

func validRelayAddress(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" || strings.ContainsAny(host, "/\\?# @\t\r\n") {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}
