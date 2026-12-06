package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCachedUpdateRequiresPermissionAndProvenance(t *testing.T) {
	receiver, sender := testStore(t), testStore(t)
	pairStores(t, receiver, sender, true)
	m := newJobs(t.Context(), receiver, "", t.TempDir())
	defer m.close()
	s := &session{peer: sender.id, route: directRoute}
	req := offer{
		ID: randomID(), Attempt: randomID(), Code: freshCode(), Name: "update", Bytes: 1,
		Update: &signedUpdate{Manifest: []byte(`{"version":"v99.0.0"}`), Bundle: []byte("{}")},
	}
	if err := m.receiveOffer(s, req); !errors.Is(err, errRemoteUpdateDenied) {
		t.Fatalf("the read grant accepted an update offer: %v", err)
	}
	if err := receiver.update(func(cfg *settings) error {
		p := cfg.Peers[sender.id]
		p.Update = true
		cfg.Peers[sender.id] = p
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.receiveOffer(s, req); err == nil || !strings.Contains(err.Error(), "attestation") {
		t.Fatalf("expected an unattested package to be rejected: %v", err)
	}
	if len(m.views()) != 0 {
		t.Fatal("an update offer created a transfer before verification")
	}
}

func TestUpdateArchiveRejectsTampering(t *testing.T) {
	data := []byte("release archive")
	sum := sha256.Sum256(data)
	archive := updateArchive{Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	file := filepath.Join(t.TempDir(), "release.zip")
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := archive.verifyFile(file); err != nil {
		t.Fatal(err)
	}
	data[0] ^= 1
	if err := os.WriteFile(file, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := archive.verifyFile(file); err == nil {
		t.Fatal("accepted a modified archive of the same size")
	}
}

func TestPackagedUpdateArchiveTransport(t *testing.T) {
	binary := integrationCroc(t)
	for _, via := range []route{directRoute, relayRoute} {
		t.Run(string(via), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			dir := t.TempDir()
			source, output := filepath.Join(dir, "payload"), filepath.Join(dir, "inbox")
			for _, path := range []string{source, output} {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			name := packageLabel() + ".zip"
			body := randomBytes(256 << 10)
			if err := os.WriteFile(filepath.Join(source, name), body, 0600); err != nil {
				t.Fatal(err)
			}
			var base int
			var cfg relayConfig
			if via == relayRoute {
				cfg = testStockRelay(t)
			} else {
				var err error
				base, err = chooseCrocPort()
				if err != nil {
					t.Fatal(err)
				}
				cfg.Password = randomID()
			}
			code := freshCode()
			sender, err := startCroc(ctx, crocSpec{
				Binary: binary, Source: source, Work: filepath.Join(dir, "send"), Code: code,
				Route: via, Relay: cfg, Port: base,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { cancel(); <-sender.done }()
			endpoint := ""
			if via == directRoute {
				port, err := localCrocReady(ctx, sender, base, cfg.Password)
				if err != nil {
					t.Fatal(err)
				}
				endpoint = net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
			}
			receiver, err := startCroc(ctx, crocSpec{
				Binary: binary, Output: output, Work: filepath.Join(dir, "receive"), Code: code,
				Route: via, Relay: cfg, Endpoint: endpoint,
			})
			if err != nil {
				t.Fatal(err)
			}
			<-receiver.done
			<-sender.done
			if sender.err != nil || receiver.err != nil {
				t.Fatalf("sender error %v, receiver error %v", sender.err, receiver.err)
			}
			verifyFile(t, filepath.Join(output, "payload", name), body)
		})
	}
}
