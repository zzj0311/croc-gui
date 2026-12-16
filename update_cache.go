package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

const cachedUpdateMetadata = "release.json"

var errUpdateSelectionChanged = errors.New("the available release changed. Select Install latest and restart to check again")

type peerUpdatePackage struct {
	proof   signedUpdate
	version string
	archive updateArchive
	source  string // The controller's cached payload directory.
	release func()
}

func (a *api) cachedPeerUpdate(ctx context.Context, info remoteUpdateInfo, expected string) (updateView, peerUpdatePackage, error) {
	token := a.store.snapshot().GitHubToken
	release, err := latestRelease(ctx, token)
	return a.cachedPeerRelease(ctx, info, expected, token, release, err)
}

func (a *api) cachedPeerRelease(ctx context.Context, info remoteUpdateInfo, expected, token string, release githubRelease, lookupErr error) (updateView, peerUpdatePackage, error) {
	view := updateView{Installed: info.Installed}
	if !validUpdatePlatform(info.Platform) {
		return view, peerUpdatePackage{}, errors.New("the device reported an unsupported update platform")
	}
	if _, ok := stableVersion(info.Installed); !ok {
		return view, peerUpdatePackage{}, errors.New("the device did not report a stable installed version")
	}
	root := a.store.dir
	dir := filepath.Join(root, "update-cache", info.Platform)
	if lookupErr != nil {
		version, unpin, err := pinCachedPeerUpdate(root, info.Platform)
		if err != nil {
			return view, peerUpdatePackage{}, lookupErr
		}
		cached, err := loadCachedUpdate(dir, info.Platform, version)
		if err != nil || !newerRelease(info.Installed, version) {
			unpin()
			return view, peerUpdatePackage{}, lookupErr
		}
		view.Latest = version
		if expected != "" && version != expected {
			unpin()
			return view, peerUpdatePackage{}, errUpdateSelectionChanged
		}
		view.Available, view.Cached = true, true
		cached.release = unpin
		return view, cached, nil
	}
	view.Latest = release.Tag
	if expected != "" && release.Tag != expected {
		return view, peerUpdatePackage{}, errUpdateSelectionChanged
	}
	if !newerRelease(info.Installed, release.Tag) {
		return view, peerUpdatePackage{}, nil
	}
	unpin, err := pinUpdatePackage(root, release.Tag, filepath.Join(dir, release.Tag))
	if err != nil {
		return view, peerUpdatePackage{}, err
	}
	cached, err := loadCachedUpdate(dir, info.Platform, release.Tag)
	if err == nil {
		view.Available, view.Cached = true, true
		cached.release = unpin
		return view, cached, nil
	}
	cached, err = downloadCachedUpdate(ctx, root, dir, info.Platform, release, token)
	if err != nil {
		unpin()
		return view, peerUpdatePackage{}, err
	}
	cached.release = unpin
	view.Available = true
	return view, cached, nil
}

func loadCachedUpdate(dir, platform, version string) (peerUpdatePackage, error) {
	var result peerUpdatePackage
	dir = filepath.Join(dir, version)
	payload := filepath.Join(dir, "payload")
	if !updateDirectory(filepath.Dir(filepath.Dir(dir))) || !updateDirectory(filepath.Dir(dir)) ||
		!updateDirectory(dir) || !updateDirectory(payload) ||
		updateExpired(updateFileTime(filepath.Join(payload, platform+".zip")), time.Now()) {
		return result, os.ErrNotExist
	}
	file, err := os.Open(filepath.Join(dir, cachedUpdateMetadata))
	if err != nil {
		return result, err
	}
	defer file.Close()
	if err := json.NewDecoder(io.LimitReader(file, 2*(maxUpdateManifest+maxUpdateBundle))).Decode(&result.proof); err != nil {
		return result, err
	}
	manifest, err := verifyUpdateManifest(result.proof)
	if err != nil || manifest.Version != version {
		return result, errors.New("invalid cached release manifest")
	}
	result.archive, err = manifest.archive(platform)
	if err != nil {
		return result, err
	}
	result.version, result.source = version, payload
	return result, result.archive.verifyFile(filepath.Join(result.source, platform+".zip"))
}

func downloadCachedUpdate(ctx context.Context, root, dir, platform string, release githubRelease, token string) (peerUpdatePackage, error) {
	var result peerUpdatePackage
	manifestAsset, manifestOK := findReleaseAsset(release, updateManifestName, maxUpdateManifest)
	bundleAsset, bundleOK := findReleaseAsset(release, updateBundleName, maxUpdateBundle)
	zipAsset, zipOK := findReleaseAsset(release, platform+".zip", maxUpdateArchive)
	if !manifestOK || !bundleOK || !zipOK {
		return result, errors.New("GitHub does not have a verified peer update package for this device")
	}
	if err := makePrivateDir(filepath.Dir(dir)); err != nil {
		return result, err
	}
	if err := makePrivateDir(dir); err != nil {
		return result, err
	}
	stage, unpinStage, err := newPeerCacheStage(root, dir, release.Tag)
	if err != nil {
		return result, err
	}
	defer unpinStage()
	defer os.RemoveAll(stage)
	for _, part := range []struct {
		asset releaseAsset
		data  *[]byte
	}{{manifestAsset, &result.proof.Manifest}, {bundleAsset, &result.proof.Bundle}} {
		filename := filepath.Join(stage, part.asset.Name)
		if err := downloadUpdate(ctx, part.asset, token, filename); err != nil {
			return result, err
		}
		*part.data, err = os.ReadFile(filename)
		if err != nil {
			return result, err
		}
		_ = os.Remove(filename)
	}
	manifest, err := verifyUpdateManifest(result.proof)
	if err != nil || manifest.Version != release.Tag {
		return result, errors.New("the attested update manifest does not match the GitHub release")
	}
	result.archive, err = manifest.archive(platform)
	if err != nil || result.archive.Size != zipAsset.Size || result.archive.SHA256 != assetSHA(zipAsset) {
		return result, errors.New("GitHub's archive does not match the verified release manifest")
	}
	payload := filepath.Join(stage, "payload")
	if err := os.Mkdir(payload, 0700); err != nil {
		return result, err
	}
	if err := downloadReleaseArchive(ctx, root, release.Tag, zipAsset, token, filepath.Join(payload, zipAsset.Name)); err != nil {
		return result, err
	}
	metadata, err := json.Marshal(result.proof)
	if err != nil {
		return result, err
	}
	if err := os.WriteFile(filepath.Join(stage, cachedUpdateMetadata), metadata, 0600); err != nil {
		return result, err
	}
	destination := filepath.Join(dir, release.Tag)
	if err := os.RemoveAll(destination); err != nil {
		return result, err
	}
	if err := os.Rename(stage, destination); err != nil {
		return result, err
	}
	result.version, result.source = release.Tag, filepath.Join(destination, "payload")
	return result, nil
}
