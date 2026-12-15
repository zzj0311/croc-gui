package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

const (
	pageSize       = 250
	maxTreeEntries = 100000
	incomingPrefix = ".crocgui-incoming-"
)

type volume struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Path       string `json:"-"`
	Hidden     bool   `json:"hidden,omitempty"`
	Visibility string `json:"visibility,omitempty"`
}

func localVolumes() []volume {
	paths := volumePaths()
	slices.Sort(paths)
	var volumes []volume
	for _, path := range slices.Compact(paths) {
		digest := sha256.Sum256([]byte(path))
		volumes = append(volumes, volume{ID: hex.EncodeToString(digest[:16]), Name: path, Path: path})
	}
	return volumes
}

type fileRef struct {
	Volume string   `json:"volume"`
	Path   []string `json:"path"`
}

type listRequest struct {
	fileRef
	After      string `json:"after"`
	Sort       string `json:"sort,omitempty"`
	Descending bool   `json:"descending,omitempty"`
	Query      string `json:"query,omitempty"`
	ShowHidden bool   `json:"showHidden,omitempty"`
}

type entry struct {
	Name     string    `json:"name"`
	Folder   bool      `json:"folder"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	Hidden   bool      `json:"hidden,omitempty"`
}

type listing struct {
	Volumes  []volume        `json:"volumes,omitempty"`
	Entries  []entry         `json:"entries"`
	Next     string          `json:"next,omitempty"`
	Platform string          `json:"platform,omitempty"`
	Browser  *browserProfile `json:"browser,omitempty"`
}

type fileTree struct {
	stateDir string
}

var excludedFile = errors.New("path is excluded")

// Cloud placeholders represent ordinary files or directories even when Go
// reports ModeIrregular for their Windows Cloud Files reparse tag.
type cloudFileInfo struct{ os.FileInfo }

func (info cloudFileInfo) Mode() os.FileMode { return info.FileInfo.Mode() &^ os.ModeIrregular }

func localComponent(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 1024 ||
		strings.ContainsAny(name, "/\x00") || !utf8.ValidString(name) {
		return false
	}
	if runtime.GOOS == "windows" {
		return portableComponent(name)
	}
	return true
}

func portableComponent(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 255 || !utf8.ValidString(name) ||
		strings.ContainsAny(name, "/\\:<>|\"?*") || strings.HasSuffix(name, ".") ||
		strings.HasSuffix(name, " ") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return false
	}
	stem, _, _ := strings.Cut(name, ".")
	stem = strings.ToUpper(strings.TrimRight(stem, " "))
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return false
	}
	suffix := ""
	if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
		suffix = stem[3:]
	}
	return utf8.RuneCountInString(suffix) != 1 || !strings.Contains("123456789¹²³", suffix)
}

func portableKey(name string) string { return norm.NFC.String(strings.ToLower(name)) }

func protectedName(name string) bool {
	name = strings.ToLower(name)
	return name == ".ssh" || name == ".gnupg" || strings.HasPrefix(name, incomingPrefix)
}

func (tree fileTree) allowed(path string, info os.FileInfo) bool {
	if protectedName(filepath.Base(path)) || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 ||
		!(info.IsDir() || info.Mode().IsRegular()) {
		return false
	}
	relative, err := filepath.Rel(tree.stateDir, path)
	if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return false
	}
	identity := tree.stateDir
	if info.Mode().IsRegular() {
		identity = filepath.Join(identity, "settings.json")
	}
	private, err := os.Stat(identity)
	if cloud, ok := info.(cloudFileInfo); ok {
		info = cloud.FileInfo
	}
	return err != nil || !os.SameFile(info, private)
}

func (tree fileTree) open(ref fileRef) (*os.File, os.FileInfo, string, error) {
	if len(ref.Path) > 128 {
		return nil, nil, "", errors.New("folder path is too deep")
	}
	for _, name := range ref.Path {
		if !localComponent(name) || protectedName(name) {
			return nil, nil, "", errors.New("path is unavailable")
		}
	}
	for _, v := range localVolumes() {
		if v.ID != ref.Volume {
			continue
		}
		current, err := os.Open(v.Path)
		if err != nil {
			break
		}
		info, err := current.Stat()
		if err != nil || !info.IsDir() || !tree.allowed(v.Path, info) {
			_ = current.Close()
			break
		}
		location := v.Path
		for _, name := range ref.Path {
			if !info.IsDir() {
				_ = current.Close()
				return nil, nil, "", errors.New("path is unavailable")
			}
			location = filepath.Join(location, name)
			next, nextInfo, err := tree.openChild(current, name, location, info)
			_ = current.Close()
			if err != nil {
				return nil, nil, "", err
			}
			current, info = next, nextInfo
		}
		return current, info, location, nil
	}
	return nil, nil, "", errors.New("volume is unavailable")
}

func (tree fileTree) openChild(parent *os.File, name, path string, parentInfo os.FileInfo) (*os.File, os.FileInfo, error) {
	file, err := openChild(parent, name)
	if err != nil {
		if errors.Is(err, excludedFile) {
			return nil, nil, excludedFile
		}
		return nil, nil, errors.New("path is unavailable")
	}
	info, err := readableFileStat(file)
	if err != nil {
		_ = file.Close()
		return nil, nil, errors.New("path is unavailable")
	}
	if !sameVolume(parentInfo, info) || !tree.allowed(path, info) {
		_ = file.Close()
		return nil, nil, excludedFile
	}
	return file, info, nil
}

func (tree fileTree) list(ctx context.Context, req listRequest, prefs browserPreferences) (listing, error) {
	if len(req.Query) > 1024 {
		return listing{}, errors.New("search text is too long")
	}
	fold := cases.Fold()
	query := fold.String(norm.NFC.String(strings.TrimSpace(req.Query)))
	matches := func(name string) bool {
		return query == "" || strings.Contains(fold.String(norm.NFC.String(name)), query)
	}
	if req.Volume == "" && len(req.Path) == 0 {
		result := listing{Platform: runtime.GOOS}
		for _, v := range prefs.volumeList(localVolumes()) {
			if (req.ShowHidden || v.visible()) && matches(v.Name) {
				v.volume.Hidden, v.volume.Visibility = !v.visible(), v.Preference
				result.Volumes = append(result.Volumes, v.volume)
			}
		}
		return result, nil
	}
	order, cursor, err := browseOrder(req, prefs.VisibilityRevision)
	if err != nil {
		return listing{}, err
	}
	file, info, path, err := tree.open(req.fileRef)
	if err != nil {
		return listing{}, err
	}
	defer file.Close()
	if !info.IsDir() {
		return listing{}, errors.New("choose a folder to browse")
	}
	key := path
	if len(prefs.HiddenPaths) != 0 {
		key = browserPathKey(file, path)
	}
	items := make([]entry, 0, pageSize)
	count := 0
	for {
		if err := ctx.Err(); err != nil {
			return listing{}, err
		}
		chunk, readErr := file.ReadDir(256)
		for _, item := range chunk {
			count++
			if count > maxTreeEntries {
				return listing{}, errors.New("folder contains too many entries to list")
			}
			name := item.Name()
			hidden := len(prefs.HiddenPaths) != 0 && prefs.HiddenPaths[filepath.Join(key, name)]
			if (cursor == nil && name <= req.After) || !localComponent(name) || protectedName(name) ||
				item.Type()&os.ModeSymlink != 0 || hidden && !req.ShowHidden || !matches(name) {
				continue
			}
			// Open metadata relative to the directory already checked above.
			child, itemInfo, err := tree.openChild(file, name, filepath.Join(path, name), info)
			if err == nil {
				_ = child.Close()
				candidate := entry{Name: name, Folder: itemInfo.IsDir(), Size: itemInfo.Size(), Modified: itemInfo.ModTime(), Hidden: hidden}
				if cursor == nil || cursor.Last.Name == "" || order(candidate, cursor.Last) > 0 {
					items = append(items, candidate)
				}
			}
		}
		if len(items) > pageSize {
			slices.SortFunc(items, order)
			items = items[:min(pageSize+1, len(items))]
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return listing{}, errors.New("unable to read folder")
		}
	}
	slices.SortFunc(items, order)
	var next string
	if len(items) > pageSize {
		items = items[:pageSize]
		next = items[len(items)-1].Name
		if cursor != nil {
			cursor.Last = items[len(items)-1]
			data, err := json.Marshal(cursor)
			if err != nil {
				return listing{}, errors.New("could not create the next folder page")
			}
			next = base64.RawURLEncoding.EncodeToString(data)
		}
	}
	return listing{Entries: items, Next: next}, nil
}

func uniqueName(name string, taken map[string]bool) string {
	candidate := name
	for i := 2; taken[portableKey(candidate)]; i++ {
		ext := filepath.Ext(name)
		candidate = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(name, ext), i, ext)
	}
	taken[portableKey(candidate)] = true
	return candidate
}
