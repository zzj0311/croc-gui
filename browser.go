package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

type browserHomes struct {
	Windows string `json:"windows"`
	Linux   string `json:"linux"`
	MacOS   string `json:"darwin"`
}

type browserPreferences struct {
	Homes              browserHomes      `json:"homes"`
	Home               string            `json:"home,omitempty"`
	Volumes            map[string]string `json:"volumes,omitempty"`
	HiddenPaths        map[string]bool   `json:"hiddenPaths,omitempty"`
	VisibilityRevision uint64            `json:"visibilityRevision,omitempty"`
}

type browserProfile struct {
	Home      string `json:"home,omitempty"`
	CanManage bool   `json:"canManage"`
}

type browserEdit struct {
	Action string   `json:"action"`
	Item   *fileRef `json:"item,omitempty"`
}

const maxBrowserPaths = 4096

func (s *store) editBrowser(ctx context.Context, requester string, tree fileTree, req browserEdit) error {
	canManage := func(cfg settings) bool {
		p := cfg.Peers[requester]
		return p.Read && p.ManageBrowsing
	}
	denied := errors.New("the sharing device must grant Full read access and Manage browsing")
	if !canManage(s.snapshot()) {
		return denied
	}
	var path string
	if req.Action != "reset-home" {
		if req.Item == nil {
			return errors.New("choose a file, folder, or volume")
		}
		file, info, location, err := tree.open(*req.Item)
		if err != nil {
			return err
		}
		defer file.Close()
		switch req.Action {
		case "set-home":
			if !info.IsDir() || !browsePathSyntax(runtime.GOOS, location) {
				return errors.New("choose a folder to use as Home")
			}
			path = location
		case "show", "hide", "auto":
			if req.Action == "auto" && len(req.Item.Path) != 0 {
				return errors.New("automatic visibility only applies to volumes")
			}
			if len(req.Item.Path) != 0 {
				path = browserPathKey(file, location)
			}
		default:
			return errors.New("unknown browser preference")
		}
	} else if req.Item != nil {
		return errors.New("reset Home without a folder")
	}
	return s.update(func(cfg *settings) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !canManage(*cfg) {
			return denied
		}
		browser := &cfg.Browser
		switch req.Action {
		case "set-home", "reset-home":
			browser.Home = path
		case "show", "hide", "auto":
			switch {
			case req.Action == "auto":
				delete(browser.Volumes, req.Item.Volume)
			case len(req.Item.Path) == 0:
				browser.Volumes[req.Item.Volume] = req.Action
			case req.Action == "hide":
				browser.HiddenPaths[path] = true
			default:
				delete(browser.HiddenPaths, path)
			}
			if len(browser.HiddenPaths) > maxBrowserPaths || len(browser.Volumes) > maxBrowserPaths {
				return errors.New("too many saved visibility preferences")
			}
			browser.VisibilityRevision++
		}
		return nil
	})
}

type browseVolume struct {
	volume
	HiddenByDefault bool   `json:"hiddenByDefault"`
	Preference      string `json:"preference"`
}

func (p browserPreferences) volumeList(all []volume) []browseVolume {
	var volumes []browseVolume
	for _, v := range all {
		preference := p.Volumes[v.ID]
		if preference == "" {
			preference = "auto"
		}
		volumes = append(volumes, browseVolume{v, hideVolumeByDefault(runtime.GOOS, v.Path), preference})
	}
	return volumes
}

func (v browseVolume) visible() bool {
	return v.Preference == "show" || v.Preference != "hide" && !v.HiddenByDefault
}

func hideVolumeByDefault(platform, path string) bool {
	var roots []string
	switch platform {
	case "linux":
		roots = []string{"/boot", "/efi", "/snap", "/dev", "/proc", "/sys", "/run", "/tmp",
			"/mnt/wsl", "/mnt/wslg", "/usr/lib/wsl", "/usr/lib/modules",
			"/var/lib/docker", "/var/lib/containers", "/var/lib/kubelet"}
		if strings.HasPrefix(path, "/usr/src/linux-headers-") {
			return true
		}
	case "darwin":
		roots = []string{"/System/Volumes", "/private/var/vm"}
	}
	for _, root := range roots {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}

func validateBrowserPreferences(p *browserPreferences) error {
	for _, item := range []struct{ platform, path string }{
		{"windows", p.Homes.Windows}, {"linux", p.Homes.Linux}, {"darwin", p.Homes.MacOS},
	} {
		if item.path != "" && !browsePathSyntax(item.platform, item.path) {
			return errors.New("use an absolute Home folder path for that platform, or use ~")
		}
	}
	if len(p.Volumes) > 4096 {
		return errors.New("too many saved volume preferences")
	}
	for id, preference := range p.Volumes {
		if !validHex(id, 32) || preference != "auto" && preference != "show" && preference != "hide" {
			return errors.New("invalid volume preference")
		}
	}
	return nil
}

func browsePathSyntax(platform, path string) bool {
	if len(path) > 4096 || strings.ContainsAny(path, "\x00\r\n") {
		return false
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		return true
	}
	if platform != "windows" {
		return strings.HasPrefix(path, "/")
	}
	if strings.HasPrefix(path, "~\\") {
		return true
	}
	return len(path) >= 3 && (path[0] >= 'A' && path[0] <= 'Z' || path[0] >= 'a' && path[0] <= 'z') &&
		path[1] == ':' && (path[2] == '/' || path[2] == '\\')
}

type folderLocation struct {
	Volume volume   `json:"volume"`
	Path   []string `json:"path"`
}

func (tree fileTree) resolveFolder(ctx context.Context, path string) (folderLocation, error) {
	var result folderLocation
	if !browsePathSyntax(runtime.GOOS, path) {
		return result, errors.New("enter an absolute folder path or ~")
	}
	if path[0] == '~' {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return result, errors.New("the device home folder is unavailable")
		}
		path = home + path[1:]
	}
	path = nativeSourcePath(filepath.Clean(path))
	for _, v := range localVolumes() {
		rel, err := filepath.Rel(v.Path, path)
		if err != nil || !filepath.IsLocal(rel) || len(v.Path) <= len(result.Volume.Path) {
			continue
		}
		result = folderLocation{Volume: v, Path: []string{}}
		if rel != "." {
			result.Path = strings.Split(filepath.ToSlash(rel), "/")
		}
	}
	if err := ctx.Err(); err != nil {
		return folderLocation{}, err
	}
	file, info, _, err := tree.open(fileRef{Volume: result.Volume.ID, Path: result.Path})
	if err != nil {
		return folderLocation{}, errors.New("folder is unavailable or cannot be browsed")
	}
	defer file.Close()
	if !info.IsDir() {
		return folderLocation{}, errors.New("choose a folder to browse")
	}
	return result, nil
}

type browseCursor struct {
	Scope [32]byte
	Last  entry
}

// request.After stays a plain filename for dashboards that omit the sort.
func browseOrder(req listRequest, revision uint64) (func(entry, entry) int, *browseCursor, error) {
	if req.Sort == "" && req.Query == "" && !req.ShowHidden {
		return func(a, b entry) int { return cmp.Compare(a.Name, b.Name) }, nil, nil
	}
	if req.Sort == "" {
		req.Sort = "name"
	}
	if req.Sort != "name" && req.Sort != "size" && req.Sort != "modified" {
		return nil, nil, errors.New("invalid folder sort")
	}
	after := req.After
	req.After = ""
	scope, _ := json.Marshal(struct {
		listRequest
		Revision uint64
	}{req, revision})
	cursor := &browseCursor{Scope: sha256.Sum256(scope)}
	if after != "" {
		var saved browseCursor
		if len(after) > 8192 {
			return nil, nil, errors.New("the folder page is no longer valid")
		}
		data, err := base64.RawURLEncoding.DecodeString(after)
		if err != nil || json.Unmarshal(data, &saved) != nil ||
			saved.Scope != cursor.Scope || !localComponent(saved.Last.Name) {
			return nil, nil, errors.New("the folder page is no longer valid")
		}
		cursor.Last = saved.Last
	}
	names := collate.New(language.Und, collate.IgnoreCase, collate.Numeric)
	order := func(a, b entry) int {
		if a.Folder != b.Folder {
			if a.Folder {
				return -1
			}
			return 1
		}
		n := 0
		switch {
		case req.Sort == "size" && !a.Folder:
			n = cmp.Compare(a.Size, b.Size)
		case req.Sort == "modified":
			n = a.Modified.Compare(b.Modified)
		}
		if n == 0 {
			n = names.CompareString(a.Name, b.Name)
		}
		if n == 0 {
			n = cmp.Compare(a.Name, b.Name)
		}
		if req.Descending {
			return -n
		}
		return n
	}
	return order, cursor, nil
}
