package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func fixtureReleaseAsset(body []byte) releaseAsset {
	hash := sha256.Sum256(body)
	return releaseAsset{ID: 17, Name: "CrocGUI-windows-amd64.zip", Size: int64(len(body)),
		Digest: "sha256:" + hex.EncodeToString(hash[:]), State: "uploaded"}
}

type interruptedUpdate struct{ cancel context.CancelFunc }

func (r interruptedUpdate) Read([]byte) (int, error) {
	r.cancel()
	return 0, io.ErrUnexpectedEOF
}

func TestGitHubArchiveResumesFromPersistentRange(t *testing.T) {
	root := t.TempDir()
	archive := []byte("a complete verified release")
	asset := fixtureReleaseAsset(archive)
	ctx, cancel := context.WithCancel(t.Context())
	err := resumeReleaseArchive(ctx, root, "v0.3.0", asset, filepath.Join(root, "not-installed.zip"),
		func(_ context.Context, h http.Header) (*http.Response, error) {
			if h.Get("Range") != "" || h.Get("Accept-Encoding") != "identity" {
				t.Fatalf("unexpected headers: %v", h)
			}
			return &http.Response{StatusCode: 200, ContentLength: asset.Size, Header: http.Header{"Etag": {`"archive-1"`}},
				Body: io.NopCloser(io.MultiReader(bytes.NewReader(archive[:9]), interruptedUpdate{cancel}))}, nil
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected interruption, got %v", err)
	}
	views := partialUpdateViews(root)
	if len(views) != 1 || views[0].Bytes != 9 || views[0].State != "saved" {
		t.Fatalf("saved bytes: %+v", views)
	}
	if _, err := os.Stat(filepath.Join(root, "not-installed.zip")); !os.IsNotExist(err) {
		t.Fatal("the partial archive reached the destination")
	}

	dest := filepath.Join(root, "release.zip")
	err = resumeReleaseArchive(t.Context(), root, "v0.3.0", asset, dest, func(_ context.Context, h http.Header) (*http.Response, error) {
		if h.Get("Range") != "bytes=9-" || h.Get("If-Range") != `"archive-1"` {
			t.Fatalf("unexpected resume headers: %v", h)
		}
		return &http.Response{StatusCode: 206, ContentLength: asset.Size - 9,
			Header: http.Header{"Content-Range": {fmt.Sprintf("bytes 9-%d/%d", asset.Size-1, asset.Size)}},
			Body:   io.NopCloser(bytes.NewReader(archive[9:]))}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	verifyFile(t, dest, archive)
	second := filepath.Join(root, "reuse.zip")
	if err := resumeReleaseArchive(t.Context(), root, "v0.3.0", asset, second, func(context.Context, http.Header) (*http.Response, error) {
		t.Fatal("the verified archive was downloaded again")
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	verifyFile(t, second, archive)
}

func TestGitHubArchiveHandlesIgnoredAndInvalidRanges(t *testing.T) {
	archive := []byte("the full payload")
	asset := fixtureReleaseAsset(archive)
	for _, status := range []int{http.StatusOK, http.StatusRequestedRangeNotSatisfiable, http.StatusPartialContent} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "update-downloads", downloadKey("v0.3.0", asset))
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "archive.part"), []byte("wrong"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := writePrivateJSON(filepath.Join(dir, "asset.json"), downloadRecord{Version: "v0.3.0", Asset: asset, Updated: time.Now()}); err != nil {
				t.Fatal(err)
			}
			count := 0
			dest := filepath.Join(root, "release.zip")
			err := resumeReleaseArchive(t.Context(), root, "v0.3.0", asset, dest, func(_ context.Context, h http.Header) (*http.Response, error) {
				count++
				if count == 1 && h.Get("Range") != "bytes=5-" {
					t.Fatalf("initial headers: %v", h)
				}
				if count > 1 && h.Get("Range") != "" {
					t.Fatalf("clean retry carried an old range: %v", h)
				}
				if count == 1 && status != http.StatusOK {
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Range": {"bytes 4-15/16"}},
						Body: io.NopCloser(bytes.NewReader(nil))}, nil
				}
				return &http.Response{StatusCode: 200, ContentLength: asset.Size, Body: io.NopCloser(bytes.NewReader(archive))}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			verifyFile(t, dest, archive)
		})
	}
}

func TestGitHubRateLimitKeepsRetryTime(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(root, "release.zip")
	asset := fixtureReleaseAsset([]byte("archive"))
	attempts := 0
	err := resumeReleaseArchive(t.Context(), root, "v0.3.0", asset, dest, func(context.Context, http.Header) (*http.Response, error) {
		attempts++
		return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"600"}}, Body: http.NoBody}, nil
	})
	views := partialUpdateViews(root)
	if err == nil || attempts != 1 || len(views) != 1 || views[0].RetryAt == nil || time.Until(*views[0].RetryAt) < 9*time.Minute {
		t.Fatalf("attempts %d, state %+v, error %v", attempts, views, err)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("unexpected archive: %v", err)
	}
}

func TestGitHubDownloadSharesVerifiedAsset(t *testing.T) {
	root := t.TempDir()
	body := []byte("shared verified archive")
	asset := fixtureReleaseAsset(body)
	var requests atomic.Int32
	requesting, serve := make(chan struct{}), make(chan struct{})
	request := func(context.Context, http.Header) (*http.Response, error) {
		if requests.Add(1) == 1 {
			close(requesting)
		}
		<-serve
		return &http.Response{StatusCode: 200, ContentLength: asset.Size, Body: io.NopCloser(bytes.NewReader(body))}, nil
	}
	results := make(chan error, 2)
	first, second := filepath.Join(root, "local.zip"), filepath.Join(root, "peer.zip")
	go func() { results <- resumeReleaseArchive(t.Context(), root, "v0.3.0", asset, first, request) }()
	<-requesting
	go func() { results <- resumeReleaseArchive(t.Context(), root, "v0.3.0", asset, second, request) }()
	close(serve)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if n := requests.Load(); n != 1 {
		t.Fatalf("downloaded one asset %d times", n)
	}
	verifyFile(t, first, body)
	verifyFile(t, second, body)
}

func TestGitHubDownloadStartsFreshForChangedAssetAndRetriesExpiredRedirect(t *testing.T) {
	root := t.TempDir()
	oldBody := []byte("prior asset contents")
	old := fixtureReleaseAsset(oldBody)
	ctx, cancel := context.WithCancel(t.Context())
	err := resumeReleaseArchive(ctx, root, "v0.3.0", old, filepath.Join(root, "old.zip"),
		func(context.Context, http.Header) (*http.Response, error) {
			return &http.Response{StatusCode: 200, ContentLength: old.Size,
				Body: io.NopCloser(io.MultiReader(bytes.NewReader(oldBody[:3]), interruptedUpdate{cancel}))}, nil
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("could not seed an interrupted download: %v", err)
	}
	archive := []byte("new verified contents")
	asset := fixtureReleaseAsset(archive)
	asset.ID = old.ID
	attempts := 0
	dest := filepath.Join(root, "release.zip")
	err = resumeReleaseArchive(t.Context(), root, "v0.3.0", asset, dest, func(_ context.Context, h http.Header) (*http.Response, error) {
		attempts++
		if h.Get("Range") != "" {
			t.Fatalf("new asset reused an old download: %v", h)
		}
		if attempts == 1 {
			return &http.Response{StatusCode: 403, Body: http.NoBody,
				Request: &http.Request{URL: &url.URL{Host: "release-assets.githubusercontent.com"}}}, nil
		}
		return &http.Response{StatusCode: 200, ContentLength: asset.Size, Body: io.NopCloser(bytes.NewReader(archive))}, nil
	})
	if err != nil || attempts != 2 {
		t.Fatalf("expired redirect got %d attempts: %v", attempts, err)
	}
	verifyFile(t, dest, archive)
}
