package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const savedPartialLifetime = 7 * 24 * time.Hour

type updateDownload struct {
	Version  string     `json:"version"`
	Platform string     `json:"platform"`
	Bytes    int64      `json:"bytes"`
	Total    int64      `json:"total"`
	State    string     `json:"state"`
	RetryAt  *time.Time `json:"retryAt,omitempty"`
}

type downloadRecord struct {
	Version string
	Asset   releaseAsset
	ETag    string
	Updated time.Time
	RetryAt time.Time
}

type downloadFlight struct {
	done chan struct{}
	view updateDownload
	err  error
}

var downloadFlights = struct {
	sync.Mutex
	items map[string]*downloadFlight
}{items: make(map[string]*downloadFlight)}

func downloadKey(version string, asset releaseAsset) string {
	value := fmt.Sprintf("%s\n%s\n%d\n%d\n%s", version, asset.Name, asset.ID, asset.Size, asset.Digest)
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func writePrivateJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".record-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func readDownloadRecord(dir string) (downloadRecord, bool) {
	var r downloadRecord
	file, err := os.Open(filepath.Join(dir, "asset.json"))
	if err != nil {
		return r, false
	}
	defer file.Close()
	err = json.NewDecoder(io.LimitReader(file, 4096)).Decode(&r)
	_, stable := stableVersion(r.Version)
	return r, err == nil && stable && validUpdatePlatform(strings.TrimSuffix(r.Asset.Name, ".zip")) &&
		strings.HasSuffix(r.Asset.Name, ".zip") && r.Asset.Size > 0 && r.Asset.Size <= maxUpdateArchive &&
		r.Asset.ID > 0 && assetSHA(r.Asset) != "" && downloadKey(r.Version, r.Asset) == filepath.Base(dir)
}

func archivePartSize(path string) (int64, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return 0, errors.New("invalid update download file")
	}
	return info.Size(), nil
}

func partialUpdateViews(root string) []updateDownload {
	base := filepath.Join(root, "update-downloads")
	entries, _ := os.ReadDir(base)
	var views []updateDownload
	for _, entry := range entries {
		if !entry.IsDir() || !validHex(entry.Name(), 64) {
			continue
		}
		dir := filepath.Join(base, entry.Name())
		downloadFlights.Lock()
		if flight := downloadFlights.items[dir]; flight != nil {
			views = append(views, flight.view)
			downloadFlights.Unlock()
			continue
		}
		r, ok := readDownloadRecord(dir)
		if !ok || updateExpired(updateDownloadTime(dir, r), time.Now()) {
			downloadFlights.Unlock()
			continue
		}
		n, err := archivePartSize(filepath.Join(dir, "archive.part"))
		downloadFlights.Unlock()
		if err != nil || n > r.Asset.Size || (n == 0 && !r.RetryAt.After(time.Now())) {
			continue
		}
		v := updateDownload{Version: r.Version, Platform: strings.TrimSuffix(r.Asset.Name, ".zip"), Bytes: n, Total: r.Asset.Size, State: "saved"}
		if r.RetryAt.After(time.Now()) {
			v.RetryAt = &r.RetryAt
		}
		views = append(views, v)
	}
	return views
}

type assetRequest func(context.Context, http.Header) (*http.Response, error)

func downloadReleaseArchive(ctx context.Context, root, version string, asset releaseAsset, token, dest string) error {
	url := githubReleaseAPI + "assets/" + strconv.FormatInt(asset.ID, 10)
	return resumeReleaseArchive(ctx, root, version, asset, dest, func(ctx context.Context, h http.Header) (*http.Response, error) {
		return releaseRequest(ctx, url, "application/octet-stream", token, h)
	})
}

func resumeReleaseArchive(ctx context.Context, root, version string, asset releaseAsset, dest string, request assetRequest) error {
	dir := filepath.Join(root, "update-downloads", downloadKey(version, asset))
	release, err := pinUpdatePackage(root, version, dir)
	if err != nil {
		return err
	}
	defer release()
	return copyReleaseArchive(ctx, dir, version, asset, dest, request)
}

func copyReleaseArchive(ctx context.Context, dir, version string, asset releaseAsset, dest string, request assetRequest) error {
	part := filepath.Join(dir, "archive.part")
	archive := updateArchive{Size: asset.Size, SHA256: assetSHA(asset)}
	downloadFlights.Lock()
	flight := downloadFlights.items[dir]
	if flight != nil {
		downloadFlights.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-flight.done:
			if flight.err != nil {
				return flight.err
			}
		}
		// Reacquire before copying so cleanup cannot remove the verified archive.
		return copyReleaseArchive(ctx, dir, version, asset, dest, request)
	}
	flight = &downloadFlight{done: make(chan struct{}), view: updateDownload{
		Version: version, Platform: strings.TrimSuffix(asset.Name, ".zip"), Total: asset.Size, State: "downloading",
	}}
	downloadFlights.items[dir] = flight
	downloadFlights.Unlock()
	defer func() {
		downloadFlights.Lock()
		delete(downloadFlights.items, dir)
		close(flight.done)
		downloadFlights.Unlock()
	}()
	if err := makePrivateDir(filepath.Dir(dir)); err != nil {
		flight.err = err
		return err
	}
	if err := makePrivateDir(dir); err != nil {
		flight.err = err
		return err
	}
	r, ok := readDownloadRecord(dir)
	if !ok || updateExpired(updateDownloadTime(dir, r), time.Now()) {
		if err := os.Remove(part); err != nil && !os.IsNotExist(err) {
			flight.err = err
			return err
		}
		r = downloadRecord{Version: version, Asset: asset, Updated: time.Now()}
		if err := writePrivateJSON(filepath.Join(dir, "asset.json"), r); err != nil {
			flight.err = err
			return err
		}
	}
	flight.err = fetchUpdateArchive(ctx, part, &r, archive, request, func(n int64, state string, retryAt time.Time) {
		downloadFlights.Lock()
		flight.view.Bytes, flight.view.State = n, state
		flight.view.RetryAt = nil
		if !retryAt.IsZero() {
			flight.view.RetryAt = &retryAt
		}
		downloadFlights.Unlock()
	})
	if flight.err != nil {
		return flight.err
	}
	f, err := os.Open(part)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := writeNewUpdateFile(dest, f, 0600, asset.Size); err != nil {
		return err
	}
	if err := archive.verifyFile(dest); err != nil {
		return err
	}
	// A copy into the peer cache has the same expiry as the original bytes.
	written := updateDownloadTime(dir, r)
	return os.Chtimes(dest, written, written)
}

func strongETag(s string) string {
	if len(s) >= 2 && len(s) <= 256 && s[0] == '"' && s[len(s)-1] == '"' && !strings.ContainsAny(s[1:len(s)-1], "\"\r\n") {
		return s
	}
	return ""
}

func updateRangeLength(header string, offset, size int64) int64 {
	value, ok := strings.CutPrefix(header, "bytes ")
	rangeText, whole, slash := strings.Cut(value, "/")
	first, last, dash := strings.Cut(rangeText, "-")
	start, startErr := strconv.ParseInt(first, 10, 64)
	end, endErr := strconv.ParseInt(last, 10, 64)
	total, totalErr := strconv.ParseInt(whole, 10, 64)
	if !ok || !slash || !dash || startErr != nil || endErr != nil || totalErr != nil ||
		start != offset || total != size || end < start || end >= size {
		return 0
	}
	return end - start + 1
}

func fetchUpdateArchive(ctx context.Context, part string, r *downloadRecord, archive updateArchive, request assetRequest,
	progress func(int64, string, time.Time)) error {
	record := filepath.Join(filepath.Dir(part), "asset.json")
	save := func() error { r.Updated = time.Now(); return writePrivateJSON(record, *r) }
	reset := func() error {
		r.ETag = ""
		if err := os.Remove(part); err != nil && !os.IsNotExist(err) {
			return err
		}
		return save()
	}
	var last error
	r.ETag = strongETag(r.ETag)
	canWait := func(now time.Time) bool {
		if deadline, ok := ctx.Deadline(); ok {
			return r.RetryAt.Before(deadline)
		}
		return r.RetryAt.Sub(now) <= 15*time.Second
	}
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		offset, err := archivePartSize(part)
		if err != nil {
			return err
		}
		if offset == archive.Size {
			progress(offset, "verifying", time.Time{})
			if archive.verifyFile(part) == nil {
				return nil
			}
		}
		if offset >= archive.Size {
			if err := reset(); err != nil {
				return err
			}
			offset = 0
		}
		if wait := time.Until(r.RetryAt); wait > 0 {
			if !canWait(time.Now()) {
				return fmt.Errorf("GitHub asks you to retry after %s", r.RetryAt.Local().Format("15:04:05 MST"))
			}
			progress(offset, "retrying", r.RetryAt)
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		progress(offset, "downloading", time.Time{})
		h := http.Header{"Accept-Encoding": {"identity"}}
		if offset > 0 {
			h.Set("Range", fmt.Sprintf("bytes=%d-", offset))
			if r.ETag != "" {
				h.Set("If-Range", r.ETag)
			}
		}
		response, err := request(ctx, h)
		if err != nil {
			last = errors.New("could not download the update archive")
		} else {
			status := response.StatusCode
			etag := strongETag(response.Header.Get("ETag"))
			length := updateRangeLength(response.Header.Get("Content-Range"), offset, archive.Size)
			switch {
			case offset > 0 && (status == http.StatusRequestedRangeNotSatisfiable ||
				status == http.StatusPartialContent && (length == 0 ||
					(r.ETag != "" && etag != "" && etag != r.ETag))):
				response.Body.Close()
				if err := reset(); err != nil {
					return err
				}
				last = errors.New("GitHub returned a mismatched download range")
				continue
			case status == http.StatusOK || (status == http.StatusPartialContent && offset > 0):
				if status == http.StatusOK {
					offset = 0
					length = archive.Size
					r.ETag = etag
				} else if r.ETag == "" {
					r.ETag = etag
				}
				if response.Uncompressed || (response.Header.Get("Content-Encoding") != "" && response.Header.Get("Content-Encoding") != "identity") ||
					(response.ContentLength >= 0 && response.ContentLength != length) {
					response.Body.Close()
					if err := reset(); err != nil {
						return err
					}
					last = errors.New("the update archive response did not match its expected size or encoding")
					if status == http.StatusPartialContent {
						continue
					}
					return last
				}
				flags := os.O_CREATE | os.O_WRONLY | os.O_APPEND
				if offset == 0 {
					flags = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
				}
				f, err := os.OpenFile(part, flags, 0600)
				if err != nil {
					response.Body.Close()
					return err
				}
				r.RetryAt = time.Time{}
				if err := save(); err != nil {
					f.Close()
					response.Body.Close()
					return err
				}
				w := downloadWriter{file: f, bytes: offset, progress: progress}
				n, copyErr := io.Copy(&w, io.LimitReader(response.Body, length+1))
				response.Body.Close()
				err = errors.Join(f.Sync(), f.Close())
				if err != nil {
					return err
				}
				if w.err != nil {
					return w.err
				}
				if n > length {
					if err := reset(); err != nil {
						return err
					}
					return errors.New("GitHub sent more bytes than its declared download range")
				}
				if offset+n >= archive.Size {
					if offset+n == archive.Size && ctx.Err() != nil {
						return ctx.Err()
					}
					progress(offset+n, "verifying", time.Time{})
					if offset+n == archive.Size && copyErr == nil && archive.verifyFile(part) == nil {
						return nil
					}
					if err := reset(); err != nil {
						return err
					}
					last = errors.New("the downloaded update did not match GitHub's SHA-256 and size")
				} else {
					last = errors.New("the update download was interrupted")
					if copyErr == nil && n == length {
						continue
					}
				}
			default:
				r.RetryAt = githubRetryAt(response.Header, time.Now())
				expiredRedirect := response.Request != nil && response.Request.URL.Host != "api.github.com" &&
					(status == http.StatusForbidden || status == http.StatusNotFound)
				throttled := githubThrottled(response)
				retryable := expiredRedirect || githubTemporary(status) || throttled
				response.Body.Close()
				if !retryable {
					return fmt.Errorf("GitHub download returned HTTP %d", status)
				}
				if throttled && r.RetryAt.IsZero() {
					r.RetryAt = time.Now().Add(time.Minute)
				}
				last = fmt.Errorf("GitHub download returned HTTP %d", status)
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !r.RetryAt.After(time.Now()) {
			delay := time.Duration(attempt*2+1) * time.Second
			if response != nil && response.StatusCode == http.StatusTooManyRequests {
				delay = time.Minute
			}
			r.RetryAt = time.Now().Add(delay)
		}
		if err := save(); err != nil {
			return err
		}
		if !canWait(time.Now()) {
			return fmt.Errorf("%w. Retry after %s", last, r.RetryAt.Local().Format("15:04:05 MST"))
		}
	}
	return last
}

type downloadWriter struct {
	file     *os.File
	bytes    int64
	progress func(int64, string, time.Time)
	err      error
}

func (w *downloadWriter) Write(p []byte) (int, error) {
	n, err := w.file.Write(p)
	w.err = err
	w.bytes += int64(n)
	w.progress(w.bytes, "downloading", time.Time{})
	return n, err
}
