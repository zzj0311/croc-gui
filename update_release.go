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
	"runtime"
	"strconv"
	"strings"
	"time"

	"crocgui/internal/releaseinfo"
)

const maxUpdateArchive = 128 << 20
const githubReleaseAPI = "https://api.github.com/repos/" + releaseinfo.Repository + "/releases/"

type releaseAsset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
	State  string `json:"state"`
}

type githubRelease struct {
	Tag        string         `json:"tag_name"`
	Draft      bool           `json:"draft"`
	Prerelease bool           `json:"prerelease"`
	Assets     []releaseAsset `json:"assets"`
}

type updateView struct {
	Installed string `json:"installed"`
	Latest    string `json:"latest"`
	Available bool   `json:"available"`
	Cached    bool   `json:"cached,omitempty"`
}

func stableVersion(s string) ([3]uint64, bool) {
	var version [3]uint64
	if !strings.HasPrefix(s, "v") {
		return version, false
	}
	parts := strings.Split(strings.TrimPrefix(s, "v"), ".")
	if len(parts) != len(version) {
		return version, false
	}
	for i, field := range parts {
		n, err := strconv.ParseUint(field, 10, 32)
		if err != nil || strconv.FormatUint(n, 10) != field {
			return version, false
		}
		version[i] = n
	}
	return version, true
}

func newerRelease(current, candidate string) bool {
	old, oldOK := stableVersion(current)
	new, newOK := stableVersion(candidate)
	if !oldOK || !newOK {
		return false
	}
	for i := range old {
		if old[i] != new[i] {
			return new[i] > old[i]
		}
	}
	return false
}

func packageLabel() string {
	return "CrocGUI-" + runtime.GOOS + "-" + runtime.GOARCH
}

func releaseRequest(ctx context.Context, url, accept, token string, headers ...http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if req.URL.Scheme != "https" || req.URL.Host != "api.github.com" {
		return nil, errors.New("invalid GitHub release endpoint")
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "Croc-GUI/"+releaseinfo.Version)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if len(headers) > 0 {
		for name, values := range headers[0] {
			req.Header[name] = values
		}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{
		Timeout: 3 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			host := req.URL.Host
			if len(via) > 4 || req.URL.Scheme != "https" ||
				(host != "api.github.com" && host != "release-assets.githubusercontent.com" && host != "objects.githubusercontent.com") {
				return errors.New("unexpected GitHub download redirect")
			}
			if host != "api.github.com" {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
	return client.Do(req)
}

func latestUpdate(ctx context.Context, token string) (updateView, releaseAsset, error) {
	view := updateView{Installed: releaseinfo.Version}
	release, err := latestRelease(ctx, token)
	if err != nil {
		return view, releaseAsset{}, err
	}
	view.Latest = release.Tag
	if !newerRelease(view.Installed, view.Latest) {
		return view, releaseAsset{}, nil
	}
	if asset, ok := findReleaseAsset(release, packageLabel()+".zip", maxUpdateArchive); ok {
		view.Available = true
		return view, asset, nil
	}
	return view, releaseAsset{}, errors.New("the new release has no verified package for this computer")
}

func latestRelease(ctx context.Context, token string) (githubRelease, error) {
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	response, err := smallReleaseRequest(checkCtx, githubReleaseAPI+"latest", "application/vnd.github+json", token)
	if err != nil {
		return githubRelease{}, errors.New("could not reach GitHub Releases")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return githubRelease{}, releaseCheckError(response, token, time.Now())
	}
	var release githubRelease
	if err := json.NewDecoder(io.LimitReader(response.Body, 2<<20)).Decode(&release); err != nil {
		return githubRelease{}, errors.New("invalid response from GitHub Releases")
	}
	if _, ok := stableVersion(release.Tag); !ok || release.Draft || release.Prerelease {
		return githubRelease{}, errors.New("GitHub did not return a stable Croc GUI release")
	}
	return release, nil
}

func findReleaseAsset(release githubRelease, name string, limit int64) (releaseAsset, bool) {
	for _, asset := range release.Assets {
		if asset.Name == name && asset.ID > 0 && asset.State == "uploaded" &&
			asset.Size > 0 && asset.Size <= limit && assetSHA(asset) != "" {
			return asset, true
		}
	}
	return releaseAsset{}, false
}

func releaseCheckError(response *http.Response, token string, now time.Time) error {
	switch response.StatusCode {
	case http.StatusForbidden, http.StatusTooManyRequests:
		if !githubThrottled(response) {
			return errors.New("GitHub denied access to the release check (HTTP 403).")
		}
		retryAt := githubRetryAt(response.Header, now)
		if wait := retryAt.Sub(now); wait > 0 {
			if wait < time.Minute {
				return fmt.Errorf("GitHub API rate limit reached. Try again in %s.", ((wait-1)/time.Second+1)*time.Second)
			}
			if wait == time.Minute {
				return errors.New("GitHub API rate limit reached. Try again in a minute.")
			}
			return fmt.Errorf("GitHub API rate limit reached. Try again in about %d minutes.", (wait-1)/time.Minute+1)
		}
		return errors.New("GitHub API rate limit reached. Try again in a few minutes.")
	case http.StatusUnauthorized:
		if token != "" {
			return errors.New("GitHub rejected the saved release token. Clear it in Settings and try again.")
		}
	case http.StatusNotFound:
		return errors.New("GitHub could not find the latest Croc GUI release (HTTP 404).")
	}
	return fmt.Errorf("GitHub release check returned HTTP %d", response.StatusCode)
}

func githubThrottled(response *http.Response) bool {
	if response.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if response.StatusCode != http.StatusForbidden {
		return false
	}
	h := response.Header
	if h.Get("X-RateLimit-Remaining") == "0" || h.Get("Retry-After") != "" {
		return true
	}
	var result struct{ Message string }
	return json.NewDecoder(io.LimitReader(response.Body, 8<<10)).Decode(&result) == nil &&
		strings.Contains(strings.ToLower(result.Message), "rate limit")
}

func githubTemporary(status int) bool {
	return status == http.StatusRequestTimeout || status >= 500 && status <= 599
}

func smallReleaseRequest(ctx context.Context, url, accept, token string) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		response, err := releaseRequest(ctx, url, accept, token)
		if attempt == 2 {
			return response, err
		}
		delay := time.Duration(attempt*2+1) * time.Second
		if response != nil {
			wait := time.Until(githubRetryAt(response.Header, time.Now()))
			throttled := wait > 0 && (response.StatusCode == http.StatusTooManyRequests ||
				response.StatusCode == http.StatusForbidden && (response.Header.Get("Retry-After") != "" ||
					response.Header.Get("X-RateLimit-Remaining") == "0"))
			if !githubTemporary(response.StatusCode) && !throttled {
				return response, err
			}
			delay = max(delay, wait)
			deadline, bounded := ctx.Deadline()
			if bounded && !time.Now().Add(delay).Before(deadline) || !bounded && delay > 15*time.Second {
				return response, err
			}
			response.Body.Close()
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func githubRetryAt(header http.Header, now time.Time) time.Time {
	after := header.Get("Retry-After")
	var at time.Time
	if seconds, err := strconv.ParseUint(after, 10, 32); err == nil {
		at = now.Add(time.Duration(seconds) * time.Second)
	} else {
		at, _ = http.ParseTime(after)
	}
	if header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil && time.Unix(reset, 0).After(at) {
			at = time.Unix(reset, 0)
		}
	}
	return at
}

func assetSHA(asset releaseAsset) string {
	digest, ok := strings.CutPrefix(asset.Digest, "sha256:")
	if !ok || !validHex(digest, 64) {
		return ""
	}
	return digest
}

func downloadUpdate(ctx context.Context, asset releaseAsset, token, dest string) error {
	url := githubReleaseAPI + "assets/" + strconv.FormatInt(asset.ID, 10)
	response, err := smallReleaseRequest(ctx, url, "application/octet-stream", token)
	if err != nil {
		return errors.New("could not download the update archive")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub download returned HTTP %d", response.StatusCode)
	}
	if response.ContentLength >= 0 && response.ContentLength != asset.Size {
		return errors.New("the update archive size does not match GitHub")
	}
	file, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(response.Body, asset.Size+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil || n != asset.Size || hex.EncodeToString(hash.Sum(nil)) != assetSHA(asset) {
		_ = os.Remove(dest)
		return errors.New("the downloaded update did not match GitHub's SHA-256 and size")
	}
	return nil
}
