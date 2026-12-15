package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	previewLifetime = 30 * time.Minute
	previewQuota    = 128 * previewMB
	previewEntries  = 1024
	previewParallel = 4
)

type previewRecord struct {
	Peer    string
	Stamp   string
	Size    int64
	Media   string
	Digest  string
	Created time.Time
}

type previewCacheEntry struct {
	path string
	size int64
	previewRecord
}

type previewFlight struct {
	peer    string
	waiters int
	cancel  context.CancelFunc
	done    chan struct{}
	result  filePreview
	err     error
}

type previewCache struct {
	dir     string
	mu      sync.Mutex
	flights map[string]*previewFlight
}

func newPreviewCache(root string) *previewCache {
	cache := &previewCache{flights: make(map[string]*previewFlight)}
	dir := filepath.Join(root, "file-previews")
	if err := makePrivateDir(dir); err == nil {
		cache.dir = dir
	}
	return cache
}

func (c *previewCache) fetch(ctx, owner context.Context, peer, key string, load func(context.Context) (filePreview, error)) (filePreview, error) {
	for {
		if err := ctx.Err(); err != nil {
			return filePreview{}, err
		}
		c.mu.Lock()
		f := c.flights[key]
		if f != nil && f.waiters == 0 {
			c.mu.Unlock()
			// Finish cancelling the abandoned read before starting it again.
			select {
			case <-f.done:
				continue
			case <-ctx.Done():
				return filePreview{}, ctx.Err()
			}
		}
		if f == nil {
			if len(c.flights) >= previewParallel {
				c.mu.Unlock()
				return filePreview{}, errors.New("too many file previews are open")
			}
			worker, stop := context.WithTimeout(owner, 3*time.Minute)
			f = &previewFlight{peer: peer, cancel: stop, done: make(chan struct{})}
			c.flights[key] = f
			go c.run(worker, key, f, load)
		}
		f.waiters++
		c.mu.Unlock()
		defer c.detach(f)
		select {
		case <-f.done:
			if err := ctx.Err(); err != nil {
				return filePreview{}, err
			}
			return f.result, f.err
		case <-ctx.Done():
			return filePreview{}, ctx.Err()
		}
	}
}

func (c *previewCache) run(ctx context.Context, key string, f *previewFlight, load func(context.Context) (filePreview, error)) {
	defer f.cancel()
	result, err := load(ctx)
	c.mu.Lock()
	if err == nil && ctx.Err() != nil {
		result, err = filePreview{}, ctx.Err()
	}
	f.result, f.err = result, err
	delete(c.flights, key)
	close(f.done)
	c.mu.Unlock()
}

func (c *previewCache) detach(f *previewFlight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f.waiters--
	if f.waiters == 0 {
		f.cancel()
	}
}

func openPreviewRecord(path string) (*os.File, *bufio.Reader, previewRecord, error) {
	var record previewRecord
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, record, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxPreviewMB*previewMB+4096 {
		return nil, nil, record, errors.New("invalid preview cache file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, nil, record, err
	}
	reader := bufio.NewReaderSize(file, 4096)
	header, err := reader.ReadSlice('\n')
	if err != nil || json.Unmarshal(header, &record) != nil || !validHex(record.Peer, 64) ||
		!validHex(record.Stamp, 64) || !validHex(record.Digest, 64) || record.Created.IsZero() ||
		record.Size < 0 || record.Size >= maxPreviewMB*previewMB || record.Size+int64(len(header)) != info.Size() {
		_ = file.Close()
		return nil, nil, previewRecord{}, errors.New("invalid preview cache record")
	}
	return file, reader, record, nil
}

func (c *previewCache) load(key, peer string, want previewInfo, now time.Time) (filePreview, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dir == "" {
		return filePreview{}, false
	}
	path := filepath.Join(c.dir, key+".preview")
	file, reader, record, err := openPreviewRecord(path)
	if err != nil {
		return filePreview{}, false
	}
	if record.Peer != peer || record.Stamp != want.Stamp || record.Size != want.Size || expiredPreview(record, now) {
		_ = file.Close()
		_ = os.Remove(path)
		return filePreview{}, false
	}
	data := make([]byte, record.Size)
	_, err = io.ReadFull(reader, data)
	_ = file.Close()
	sum := sha256.Sum256(data)
	media, mediaErr := validatePreview(data)
	if err != nil || hex.EncodeToString(sum[:]) != record.Digest || mediaErr != nil || media != record.Media {
		_ = os.Remove(path)
		return filePreview{}, false
	}
	return filePreview{media, data}, true
}

func (c *previewCache) save(ctx context.Context, key, peer string, info previewInfo, preview filePreview, now time.Time) {
	if c.dir == "" || ctx.Err() != nil {
		return
	}
	sum := sha256.Sum256(preview.data)
	record := previewRecord{
		Peer: peer, Stamp: info.Stamp, Size: info.Size, Media: preview.media,
		Created: now, Digest: hex.EncodeToString(sum[:]),
	}
	header, err := json.Marshal(record)
	if err != nil {
		return
	}
	size := info.Size + int64(len(header)+1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	target := filepath.Join(c.dir, key+".preview")
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	entries, total, count := c.scan(now, "")
	slices.SortFunc(entries, func(a, b previewCacheEntry) int { return a.Created.Compare(b.Created) })
	for _, entry := range entries {
		if total+size <= previewQuota && count < previewEntries {
			break
		}
		if err := os.Remove(entry.path); err == nil {
			total -= entry.size
			count--
		}
	}
	if total+size > previewQuota || count >= previewEntries {
		return
	}
	file, err := os.CreateTemp(c.dir, ".preview-")
	if err != nil {
		return
	}
	defer os.Remove(file.Name())
	_, err = file.Write(append(header, '\n'))
	if err == nil {
		_, err = file.Write(preview.data)
	}
	if err == nil && ctx.Err() == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err == nil && closeErr == nil && ctx.Err() == nil {
		_ = os.Rename(file.Name(), target)
	}
}

// The caller holds c.mu, including during writes, so temporary files found here
// were abandoned. Files that could not be deleted still count toward the quota.
func (c *previewCache) scan(now time.Time, purgePeer string) ([]previewCacheEntry, int64, int) {
	if c.dir == "" {
		return nil, 0, 0
	}
	dir, err := os.ReadDir(c.dir)
	if err != nil {
		return nil, previewQuota, previewEntries
	}
	var entries []previewCacheEntry
	var total int64
	var count int
	for _, item := range dir {
		name := item.Name()
		key, complete := strings.CutSuffix(name, ".preview")
		if !item.Type().IsRegular() || !(complete && validHex(key, 64) || strings.HasPrefix(name, ".preview-")) {
			continue
		}
		path := filepath.Join(c.dir, name)
		info, err := item.Info()
		if err != nil {
			continue
		}
		var record previewRecord
		if complete {
			file, _, read, err := openPreviewRecord(path)
			if err == nil {
				_ = file.Close()
				record = read
			}
		}
		expired := expiredPreview(record, now)
		if expired || record.Peer == purgePeer {
			if err := os.Remove(path); err == nil {
				continue
			}
		}
		total += info.Size()
		count++
		if !expired && record.Peer != purgePeer {
			entries = append(entries, previewCacheEntry{path, info.Size(), record})
		}
	}
	return entries, total, count
}

func expiredPreview(record previewRecord, now time.Time) bool {
	age := now.Sub(record.Created)
	return record.Created.IsZero() || age < 0 || age >= previewLifetime
}

func (c *previewCache) prune(now time.Time, peers map[string]peer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, _, _ := c.scan(now, "")
	for _, entry := range entries {
		if _, paired := peers[entry.Peer]; !paired {
			_ = os.Remove(entry.path)
		}
	}
}

func (c *previewCache) purge(peer string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, flight := range c.flights {
		if flight.peer == peer {
			flight.cancel()
		}
	}
	c.scan(time.Now(), peer)
}
