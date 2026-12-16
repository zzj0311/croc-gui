package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var updateRetention = struct {
	sync.Mutex
	inUse map[string]int
}{inUse: make(map[string]int)}

type updateCacheEntry struct {
	path, version string
	written       time.Time
}

func updateDirectory(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0
}

func updateFileTime(path string) time.Time {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return time.Time{}
	}
	return info.ModTime()
}

func updateDownloadTime(dir string, record downloadRecord) time.Time {
	written := updateFileTime(filepath.Join(dir, "archive.part"))
	if written.IsZero() {
		return record.Updated
	}
	return written
}

func updateExpired(written, now time.Time) bool {
	return written.IsZero() || now.Sub(written) >= savedPartialLifetime
}

func scanUpdateCache(root string) []updateCacheEntry {
	var entries []updateCacheEntry
	if base := filepath.Join(root, "update-downloads"); updateDirectory(base) {
		names, _ := os.ReadDir(base)
		for _, name := range names {
			dir := filepath.Join(base, name.Name())
			if !validHex(name.Name(), 64) || updateRetention.inUse[dir] != 0 || !updateDirectory(dir) {
				continue
			}
			record, ok := readDownloadRecord(dir)
			entry := updateCacheEntry{path: dir}
			if ok {
				entry.version, entry.written = record.Version, updateDownloadTime(dir, record)
			}
			entries = append(entries, entry)
		}
	}
	if base := filepath.Join(root, "update-cache"); updateDirectory(base) {
		platforms, _ := os.ReadDir(base)
		for _, platform := range platforms {
			dir := filepath.Join(base, platform.Name())
			if !validUpdatePlatform(platform.Name()) || !updateDirectory(dir) {
				continue
			}
			names, _ := os.ReadDir(dir)
			for _, name := range names {
				path := filepath.Join(dir, name.Name())
				if !updateDirectory(path) {
					continue
				}
				if _, stable := stableVersion(name.Name()); stable {
					var written time.Time
					if updateDirectory(filepath.Join(path, "payload")) && !updateFileTime(filepath.Join(path, cachedUpdateMetadata)).IsZero() {
						written = updateFileTime(filepath.Join(path, "payload", platform.Name()+".zip"))
					}
					entries = append(entries, updateCacheEntry{path, name.Name(), written})
				} else if stage, ok := strings.CutPrefix(name.Name(), ".download-"); ok {
					entry := updateCacheEntry{path: path}
					if split := strings.LastIndexByte(stage, '-'); split > 0 {
						info, err := name.Info()
						if _, stable := stableVersion(stage[:split]); stable && err == nil {
							entry.version, entry.written = stage[:split], info.ModTime()
						}
					}
					entries = append(entries, entry)
				}
			}
		}
	}
	return entries
}

// The caller holds updateRetention. Persist the selected version before
// removing superseded packages so a restart cannot revive an old download.
func selectUpdateCache(root, want string, now time.Time) (string, error) {
	entries := scanUpdateCache(root)
	selection := filepath.Join(root, "update-version.json")
	var version string
	if data, err := os.ReadFile(selection); err == nil {
		_ = json.Unmarshal(data, &version)
	}
	if _, stable := stableVersion(version); !stable {
		version = ""
	}
	previous := version
	if version == "" {
		for _, entry := range entries {
			if entry.version != "" && !updateExpired(entry.written, now) &&
				(version == "" || newerRelease(version, entry.version)) {
				version = entry.version
			}
		}
	}
	if want != "" && (version == "" || newerRelease(version, want)) {
		version = want
	}
	if version != "" && version != previous {
		if err := writePrivateJSON(selection, version); err != nil {
			return "", err
		}
	}
	for _, entry := range entries {
		if updateRetention.inUse[entry.path] != 0 {
			continue
		}
		if updateExpired(entry.written, now) || entry.version != "" && entry.version != version {
			_ = os.RemoveAll(entry.path)
		}
	}
	return version, nil
}

func pruneUpdateCache(root string, now time.Time) {
	updateRetention.Lock()
	defer updateRetention.Unlock()
	_, _ = selectUpdateCache(root, "", now)
}

func pinUpdatePackage(root, version, path string) (func(), error) {
	if _, ok := stableVersion(version); !ok {
		return nil, errors.New("invalid update version")
	}
	updateRetention.Lock()
	defer updateRetention.Unlock()
	selected, err := selectUpdateCache(root, version, time.Now())
	if err != nil {
		return nil, err
	}
	if selected != version {
		return nil, errUpdateSelectionChanged
	}
	return pinUpdatePathLocked(root, path), nil
}

func newPeerCacheStage(root, dir, version string) (string, func(), error) {
	updateRetention.Lock()
	defer updateRetention.Unlock()
	stage, err := os.MkdirTemp(dir, ".download-"+version+"-")
	if err != nil {
		return "", nil, err
	}
	return stage, pinUpdatePathLocked(root, stage), nil
}

func pinUpdatePathLocked(root, path string) func() {
	updateRetention.inUse[path]++
	return sync.OnceFunc(func() {
		updateRetention.Lock()
		defer updateRetention.Unlock()
		if updateRetention.inUse[path]--; updateRetention.inUse[path] == 0 {
			delete(updateRetention.inUse, path)
		}
		_, _ = selectUpdateCache(root, "", time.Now())
	})
}

func pinCachedPeerUpdate(root, platform string) (string, func(), error) {
	updateRetention.Lock()
	defer updateRetention.Unlock()
	version, err := selectUpdateCache(root, "", time.Now())
	if err != nil {
		return "", nil, err
	}
	if version == "" {
		return "", nil, errors.New("there is no retained update")
	}
	path := filepath.Join(root, "update-cache", platform, version)
	return version, pinUpdatePathLocked(root, path), nil
}
