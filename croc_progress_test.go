package main

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCrocProgressOutput(t *testing.T) {
	var got []crocProgress
	var paths []crocPath
	out := &progressOutput{
		report: func(p crocProgress) { got = append(got, p) },
		path:   func(p crocPath) { paths = append(paths, p) },
	}
	for _, fragment := range []string{
		"Some croc output 98%\nCROCGUI_PRO",
		"GRESS 549755813888 137438953472\n",
		strings.Repeat("X", 1024) + "CROCGUI_PROGRESS 99 0\n",
		"CROCGUI_PROGRESS 40 50\nCROCGUI_PROGRESS 600 500 100\nCROCGUI_PROGRESS 2 0 -1\n",
		"CROCGUI_PATH ::ffff:192.0.2.4\t192.0.2.5\nCROCGUI_PATH bad\t192.0.2.6\n",
	} {
		_, _ = out.Write([]byte(fragment))
	}
	want := []crocProgress{{549755813888, 137438953472, -1}, {600, 500, 100}}
	if !slices.Equal(got, want) {
		t.Fatalf("progress records = %v, want %v", got, want)
	}
	if expected := (crocPath{netip.MustParseAddr("192.0.2.4"), netip.MustParseAddr("192.0.2.5")}); !slices.Equal(paths, []crocPath{expected}) {
		t.Fatalf("path records = %v, want %v", paths, expected)
	}
}

func TestPackagedCrocReportsReusedBytes(t *testing.T) {
	binary := integrationCroc(t)
	cfg := testStockRelay(t)
	device := fixtureDevice(t, binary, cfg)
	root := t.TempDir()
	inbox := filepath.Join(root, "receive")

	// The first file is complete and the second has the correct length but
	// contains only its first 768 KiB. Croc must use its chunk map for progress.
	first, second := randomBytes(64<<10), randomBytes(2<<20)
	const existing = 768 << 10
	for _, dir := range []string{filepath.Join(root, "source"), filepath.Join(inbox, "payload")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	firstPath := filepath.Join(root, "source", "first.bin")
	secondPath := filepath.Join(root, "source", "second.bin")
	if err := os.WriteFile(firstPath, first, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secondPath, second, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inbox, "payload", "first.bin"), first, 0600); err != nil {
		t.Fatal(err)
	}
	partial := make([]byte, len(second))
	copy(partial, second[:existing])
	received := filepath.Join(inbox, "payload", "second.bin")
	if err := os.WriteFile(received, partial, 0600); err != nil {
		t.Fatal(err)
	}
	plan, err := device.jobs.tree.plan(t.Context(), []fileRef{fileReference(t, firstPath), fileReference(t, secondPath)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	code := freshCode()
	var sent, receivedProgress []crocProgress
	var sentPaths, receivedPaths []crocPath
	sender, err := device.jobs.startSourceWorker(ctx, &job{plan: plan}, crocSpec{
		Work: filepath.Join(root, "sender-work"), Code: code, Route: relayRoute, Relay: cfg,
		Progress: func(p crocProgress) { sent = append(sent, p) },
		Path:     func(p crocPath) { sentPaths = append(sentPaths, p) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); <-sender.done }()
	receiver, err := startCroc(ctx, crocSpec{
		Binary: binary, Work: filepath.Join(root, "receiver-work"), Code: code, Route: relayRoute, Relay: cfg, Output: inbox,
		Progress: func(p crocProgress) { receivedProgress = append(receivedProgress, p) },
		Path:     func(p crocPath) { receivedPaths = append(receivedPaths, p) },
	})
	if err != nil {
		t.Fatal(err)
	}
	<-receiver.done
	<-sender.done
	if sender.err != nil || receiver.err != nil {
		t.Fatalf("croc errors on send and receive: %v, %v", sender.err, receiver.err)
	}
	reused := int64(len(first) + existing)
	for name, progress := range map[string][]crocProgress{"sender": sent, "receiver": receivedProgress} {
		if len(progress) < 2 || progress[0] != (crocProgress{reused, reused, 0}) ||
			progress[len(progress)-1] != (crocProgress{plan.Bytes, reused, plan.Bytes - reused}) {
			t.Errorf("%s did not report the reused bytes and final total: %v", name, progress)
		}
	}
	loopback := netip.MustParseAddr("127.0.0.1")
	for name, paths := range map[string][]crocPath{"sender": sentPaths, "receiver": receivedPaths} {
		if !slices.Equal(paths, []crocPath{{loopback, loopback}}) {
			t.Errorf("%s observed unexpected payload sockets: %v", name, paths)
		}
	}
	verifyFile(t, received, second)
}
