package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPreviewFormats(t *testing.T) {
	picture := image.NewRGBA(image.Rect(0, 0, 2, 3))
	for _, tc := range []struct {
		media string
		write func(io.Writer, image.Image) error
	}{
		{"image/png", png.Encode},
		{"image/jpeg", func(w io.Writer, img image.Image) error { return jpeg.Encode(w, img, nil) }},
		{"image/gif", func(w io.Writer, img image.Image) error { return gif.Encode(w, img, nil) }},
	} {
		var data bytes.Buffer
		if err := tc.write(&data, picture); err != nil {
			t.Fatal(err)
		}
		if typ, err := validatePreview(data.Bytes()); err != nil || typ != tc.media {
			t.Fatalf("expected %s, got %s (%v)", tc.media, typ, err)
		}
	}
	webp, err := base64.StdEncoding.DecodeString("UklGRiIAAABXRUJQVlA4IBYAAAAwAQCdASoBAAEAAUAmJaQAA3AA/v3AgAAA")
	if err != nil {
		t.Fatal(err)
	}
	if typ, err := validatePreview(webp); err != nil || typ != "image/webp" {
		t.Fatalf("expected WebP, got %s (%v)", typ, err)
	}
	for _, tc := range []struct {
		data []byte
		want string
	}{
		{[]byte("<script>repeat()</script>\n"), "text/plain; charset=utf-8"},
		{[]byte{}, "text/plain; charset=utf-8"},
		{[]byte{0xff, 0xfe, 'a', 0, 0x3d, 0xd8, 0x42, 0xde}, "text/plain; charset=utf-16le"},
		{[]byte{0xfe, 0xff, 0, 'a'}, "text/plain; charset=utf-16be"},
		{[]byte{0xff, 0xfe, 0, 0xd8}, ""},
		{[]byte{'a', 0, 'b'}, ""},
	} {
		typ, err := validatePreview(tc.data)
		if tc.want == "" && err == nil || typ != tc.want {
			t.Fatalf("preview of %q returned %q, %v", tc.data, typ, err)
		}
	}
}

func TestPreviewDirectRelayAndCacheRecheck(t *testing.T) {
	for _, route := range []route{directRoute, relayRoute} {
		t.Run(string(route), func(t *testing.T) {
			var relay relayConfig
			if route == relayRoute {
				relay = testStockRelay(t)
			}
			host, viewer := fixtureDevice(t, "", relay), fixtureDevice(t, "", relay)
			pairStores(t, host.store, viewer.store, true)
			pairStores(t, viewer.store, host.store, false)
			var chunks, metadata atomic.Int32
			host.links.rpc = func(s *session, method string, req json.RawMessage) (any, error) {
				if method == "preview-chunk" {
					chunks.Add(1)
				}
				if method == "preview-info" {
					metadata.Add(1)
				}
				return host.jobs.handleRPC(s, method, req)
			}
			if route == relayRoute {
				host.links.updateRelayWorkers(host.store.snapshot())
				viewer.links.updateRelayWorkers(viewer.store.snapshot())
				waitForRoute(t, viewer, host.store.id, relayRoute)
			} else {
				connectFixtureDirect(t, viewer, host)
			}
			dir := t.TempDir()
			filename := filepath.Join(dir, "preview.txt")
			data := bytes.Repeat([]byte("A line in this text file.\n"), 26000)
			if err := os.WriteFile(filename, data, 0600); err != nil {
				t.Fatal(err)
			}
			ref := fileReference(t, filename)
			api := &api{jobs: viewer.jobs, host: "127.0.0.1:12345", token: randomID()}
			req := httptest.NewRequest(http.MethodPost, "http://"+api.host+"/api/peer/"+host.store.id+"/file-preview", bytes.NewReader(mustPreviewJSON(t, ref)))
			req.Header.Set("Authorization", "Bearer "+api.token)
			response := httptest.NewRecorder()
			api.handler().ServeHTTP(response, req)
			if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "text/plain; charset=utf-8" ||
				response.Header().Get("Cache-Control") != "no-store" || !bytes.Equal(response.Body.Bytes(), data) {
				t.Fatalf("unexpected HTTP preview, status %d", response.Code)
			}
			before := chunks.Load()
			if before < 2 {
				t.Fatal("expected a preview that crosses a chunk boundary")
			}
			persisted, err := openStore(viewer.store.dir)
			if err != nil {
				t.Fatal(err)
			}
			restarted := &jobs{ctx: t.Context(), store: persisted, links: viewer.links, previews: newPreviewCache(persisted.dir)}
			restarted.previews.prune(time.Now(), persisted.snapshot().Peers)
			cached, err := restarted.previewFor(t.Context(), host.store.id, ref)
			if err != nil || !bytes.Equal(cached.data, data) || chunks.Load() != before || metadata.Load() != 3 {
				t.Fatalf("a restarted dashboard did not reauthorize and reuse cached bytes: %v", err)
			}
			changed := []byte("New file contents.")
			if err := os.WriteFile(filename, changed, 0600); err != nil {
				t.Fatal(err)
			}
			updated, err := restarted.previewFor(t.Context(), host.store.id, ref)
			if err != nil || !bytes.Equal(updated.data, changed) || chunks.Load() <= before {
				t.Fatalf("a changed file reused the old preview: %v", err)
			}
			if err := host.store.update(func(cfg *settings) error {
				p := cfg.Peers[viewer.store.id]
				p.Read = false
				cfg.Peers[viewer.store.id] = p
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := restarted.previewFor(t.Context(), host.store.id, ref); !errors.Is(err, errPreviewDenied) {
				t.Fatalf("a read-revoked peer could reopen its cached preview: %v", err)
			}
			if entries, err := os.ReadDir(restarted.previews.dir); err != nil || len(entries) != 0 {
				t.Fatalf("read denial did not purge the cache: %v, %v", entries, err)
			}
		})
	}
}

func mustPreviewJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPreviewRejectsChangesAndChecksSize(t *testing.T) {
	host, viewer := fixtureDevice(t, "", relayConfig{}), fixtureDevice(t, "", relayConfig{})
	pairStores(t, host.store, viewer.store, true)
	pairStores(t, viewer.store, host.store, true)
	filename := filepath.Join(t.TempDir(), "growing.txt")
	file, err := os.Create(filename)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := makeSparse(file); err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxPreviewMB * previewMB); err != nil {
		t.Fatal(err)
	}
	ref := fileReference(t, filename)
	session := &session{peer: viewer.store.id}
	if _, err := host.jobs.handleRPC(session, "preview-info", mustPreviewJSON(t, previewRequest{File: ref})); !errors.Is(err, errPreviewTooLarge) {
		t.Fatalf("remote accepted a preview at the hard ceiling: %v", err)
	}
	if err := file.Truncate(defaultPreviewMB * previewMB); err != nil {
		t.Fatal(err)
	}
	connectFixtureDirect(t, viewer, host)
	if _, err := viewer.jobs.previewFor(t.Context(), host.store.id, ref); !errors.Is(err, errPreviewTooLarge) {
		t.Fatalf("viewer accepted a preview at its default ceiling: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, bytes.Repeat([]byte("a"), previewChunkSize+4), 0600); err != nil {
		t.Fatal(err)
	}
	val, err := host.jobs.handleRPC(session, "preview-info", mustPreviewJSON(t, previewRequest{File: ref}))
	if err != nil {
		t.Fatal(err)
	}
	request := previewRequest{File: ref, Stamp: val.(previewInfo).Stamp}
	if _, err := host.jobs.handleRPC(session, "preview-chunk", mustPreviewJSON(t, request)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	request.Offset = previewChunkSize
	if _, err := host.jobs.handleRPC(session, "preview-chunk", mustPreviewJSON(t, request)); !errors.Is(err, errPreviewChanged) {
		t.Fatalf("a later preview chunk used a changed source: %v", err)
	}
}

func TestPreviewCacheExpiryAndEviction(t *testing.T) {
	cache := newPreviewCache(t.TempDir())
	peerID := randomID() + randomID()
	peers := map[string]peer{peerID: {ID: peerID}}
	now := time.Now()
	info := previewInfo{Stamp: strings.Repeat("a", 64), Size: 4}
	data := filePreview{"text/plain; charset=utf-8", []byte("text")}
	key := strings.Repeat("b", 64)
	cache.save(t.Context(), key, peerID, info, data, now)
	abandoned := filepath.Join(cache.dir, ".preview-abandoned")
	if err := os.WriteFile(abandoned, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	cache.prune(now.Add(previewLifetime), peers)
	if entries, err := os.ReadDir(cache.dir); err != nil || len(entries) != 0 {
		t.Fatalf("expiry or startup cleanup left files: %v, %v", entries, err)
	}
	var oldest string
	for i, letter := range []string{"c", "d", "e"} {
		path := filepath.Join(cache.dir, strings.Repeat(letter, 64)+".preview")
		if i == 0 {
			oldest = path
		}
		size := int64(43 * previewMB)
		record := previewRecord{Peer: peerID, Stamp: info.Stamp, Created: now.Add(time.Duration(i-3) * time.Minute),
			Digest: strings.Repeat("0", sha256.Size*2), Media: data.media, Size: size}
		file, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := makeSparse(file); err != nil {
			file.Close()
			t.Fatal(err)
		}
		header := mustPreviewJSON(t, record)
		if _, err := file.Write(append(header, '\n')); err != nil {
			file.Close()
			t.Fatal(err)
		}
		resizeErr := file.Truncate(int64(len(header)+1) + size)
		if err := errors.Join(resizeErr, file.Close()); err != nil {
			t.Fatal(err)
		}
	}
	cache.save(t.Context(), key, peerID, info, data, now)
	if _, err := os.Stat(oldest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the quota did not evict the oldest cache file: %v", err)
	}
	if got, ok := cache.load(key, peerID, info, now); !ok || !bytes.Equal(got.data, data.data) {
		t.Fatal("the fresh cache entry could not be loaded after eviction")
	}
	cache.prune(now, map[string]peer{})
	if entries, err := os.ReadDir(cache.dir); err != nil || len(entries) != 0 {
		t.Fatalf("startup after unpairing retained cached files: %v, %v", entries, err)
	}
}

func TestPreviewSharesReadAndCancelsAfterLastViewer(t *testing.T) {
	cache := newPreviewCache(t.TempDir())
	peer, key := randomID()+randomID(), randomID()+randomID()
	worker := make(chan context.Context, 2)
	load := func(ctx context.Context) (filePreview, error) {
		worker <- ctx
		<-ctx.Done()
		return filePreview{}, ctx.Err()
	}
	first, cancelFirst := context.WithCancel(t.Context())
	second, cancelSecond := context.WithCancel(t.Context())
	defer cancelFirst()
	defer cancelSecond()
	results := make(chan error, 2)
	start := func(ctx context.Context) {
		go func() { _, err := cache.fetch(ctx, t.Context(), peer, key, load); results <- err }()
	}
	start(first)
	var active context.Context
	select {
	case active = <-worker:
	case <-time.After(time.Second):
		t.Fatal("preview read did not start")
	}
	start(second)
	deadline := time.Now().Add(time.Second)
	for {
		cache.mu.Lock()
		joined := cache.flights[key] != nil && cache.flights[key].waiters == 2
		cache.mu.Unlock()
		if joined {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second viewer did not join the read")
		}
		time.Sleep(time.Millisecond)
	}
	cancelFirst()
	<-results
	if active.Err() != nil {
		t.Fatal("closing one preview stopped another viewer's read")
	}
	cancelSecond()
	select {
	case <-active.Done():
	case <-time.After(time.Second):
		t.Fatal("the read continued after both viewers closed")
	}
	if len(worker) != 0 {
		t.Fatal("the preview started a second read")
	}
}
