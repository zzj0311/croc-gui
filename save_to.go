package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type placementView struct {
	Folder      string `json:"folder"`
	Path        string `json:"path,omitempty"`
	State       string `json:"state"`
	Error       string `json:"error,omitempty"`
	Moved       bool   `json:"moved"`
	Unavailable bool   `json:"unavailable,omitempty"`
	Wrapped     bool   `json:"wrapped,omitempty"`
}

type placementCommit struct {
	From, To, Stamp string
	Identity        sourceIdentity
	Move            bool
	Remove          *placementOriginal
}

type placementOriginal struct {
	Path, Stamp string
	Identity    sourceIdentity
	Items       []placementItem
	Empty       bool
}

type filePlacement struct {
	placementView
	Origin, Source, ID, Job, Default, Name string
	Stage, Token, Current, Stamp           string
	Snapshot                               string
	CurrentID                              sourceIdentity
	CopyStage, CopyToken                   string
	Commit                                 *placementCommit
	FlatCommit                             *placementFlatCommit
	Items                                  []placementItem
	Flatten                                bool
	Remove                                 *placementOriginal
	Updated                                time.Time
	busy                                   bool
	cancel                                 context.CancelFunc
}

type placementRequest struct {
	ID, Source, Folder, Action string
	List                       *fileRef
}

type placementFolders struct {
	Ref     *fileRef `json:"ref,omitempty"`
	Volumes []volume `json:"volumes,omitempty"`
	Names   []string `json:"names,omitempty"`
	More    bool     `json:"more,omitempty"`
	Path    string   `json:"path,omitempty"`
}

func (m *jobs) jobPlacement(ctx context.Context, id string, req placementRequest) (any, error) {
	m.mu.Lock()
	j := m.items[id]
	if j == nil || !j.CanSaveTo || j.updatePackage != nil {
		m.mu.Unlock()
		return nil, errors.New("Save to is unavailable for this transfer")
	}
	req.ID, req.Source = j.continuation(), m.store.id
	peer := j.Peer
	if j.Kind == "copy" {
		peer, req.Source = j.Target, j.Peer
	}
	if j.Kind == "fetch" {
		req.Source = j.Peer
		peer = ""
	}
	m.mu.Unlock()
	if peer == "" {
		return m.placementAction(ctx, m.store.id, req)
	}
	if req.Action == "list" {
		var result placementFolders
		err := m.links.call(ctx, peer, "save-to", req, &result)
		return result, err
	}
	var result placementView
	err := m.links.call(ctx, peer, "save-to", req, &result)
	if err == peerError("unsupported peer operation") {
		err = errors.New("this destination uses its default folder. Update it to choose a different folder")
	}
	return result, err
}

func placementKey(origin, source, id string) string {
	return stageKey(origin+":"+source, id)
}

func (m *jobs) placementRecords() string { return filepath.Join(m.store.dir, "save-to") }

func (m *jobs) persistPlacement(key string, p *filePlacement) error {
	dir := m.placementRecords()
	if err := makePrivateDir(dir); err != nil {
		return err
	}
	p.Updated = time.Now()
	return writePrivateJSON(filepath.Join(dir, key+".json"), p)
}

func (m *jobs) attachPlacementLocked(j *job, origin, source, id, destination string) {
	key := placementKey(origin, source, id)
	p := m.placements[key]
	if p == nil {
		p = &filePlacement{
			placementView: placementView{Folder: destination, State: "receiving"},
			Origin:        origin, Source: source, ID: id, Default: destination,
			Name: time.Now().Format("2006-01-02 150405") + " - " + j.ID[:8],
		}
	}
	p.Job = j.ID
	if m.persistPlacement(key, p) == nil {
		m.placements[key], j.saveKey = p, key
	}
}

func (m *jobs) bindPlacementLocked(j *job, origin, source, id, destination string, resume *transferResume) error {
	key := placementKey(origin, source, id)
	if p := m.placements[key]; p != nil && p.Snapshot != "" && (resume == nil || p.Snapshot != resume.Snapshot) {
		return errSourceChanged
	}
	m.attachPlacementLocked(j, origin, source, id, destination)
	if p := m.placements[j.saveKey]; p != nil && resume != nil && p.Snapshot == "" {
		p.Snapshot = resume.Snapshot
		return m.persistPlacement(key, p)
	}
	return nil
}

func (p *filePlacement) stageRecord() retainedReceive {
	return retainedReceive{Destination: p.Default, Directory: p.Stage, Token: p.Token}
}

func (p *filePlacement) ownsStage() bool {
	s := p.stageRecord()
	root, err := s.openDirectory()
	if err != nil {
		return false
	}
	_ = root.Close()
	return true
}

func (m *jobs) placementAllowed(origin string) bool {
	return origin == m.store.id || m.store.snapshot().Peers[origin].Read
}

func samePlacementFolder(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	left, leftErr := os.Stat(a)
	right, rightErr := os.Stat(b)
	return leftErr == nil && rightErr == nil && left.IsDir() && right.IsDir() && os.SameFile(left, right)
}

func (m *jobs) saveFolder(ctx context.Context, folder string) (string, os.FileInfo, error) {
	location, err := m.tree.resolveFolder(ctx, folder)
	if err != nil {
		return "", nil, err
	}
	file, info, path, err := m.tree.open(fileRef{Volume: location.Volume.ID, Path: location.Path})
	if err != nil {
		return "", nil, err
	}
	_ = file.Close()
	return path, info, nil
}

func (m *jobs) listSaveFolders(ctx context.Context, ref fileRef, after string) (placementFolders, error) {
	if ref.Volume == "" {
		return placementFolders{Volumes: localVolumes()}, nil
	}
	parent, info, path, err := m.tree.open(ref)
	if err != nil {
		return placementFolders{}, err
	}
	defer parent.Close()
	if !info.IsDir() {
		return placementFolders{}, errors.New("choose a folder")
	}
	names, err := parent.Readdirnames(-1)
	if err != nil {
		return placementFolders{}, err
	}
	// Order pages lexically and expose only directory names.
	sort.Strings(names)
	result := placementFolders{Path: path, Ref: &ref}
	for _, name := range names {
		if ctx.Err() != nil {
			return placementFolders{}, ctx.Err()
		}
		if name <= after || !localComponent(name) || protectedName(name) {
			continue
		}
		file, child, err := m.tree.openChild(parent, name, filepath.Join(path, name), info)
		if err == nil {
			_ = file.Close()
			if child.IsDir() {
				if len(result.Names) == 200 {
					result.More = true
					break
				}
				result.Names = append(result.Names, name)
			}
		}
	}
	return result, nil
}

func (m *jobs) placementAction(ctx context.Context, origin string, req placementRequest) (any, error) {
	if !validHex(req.ID, 32) || !validHex(req.Source, 64) {
		return nil, errors.New("invalid Save to transfer")
	}
	key := placementKey(origin, req.Source, req.ID)
	m.mu.Lock()
	p := m.placements[key]
	if !m.placementAllowed(origin) {
		m.mu.Unlock()
		if p != nil && req.Action == "status" {
			return placementView{Unavailable: true, Error: "The destination has not granted Full read access."}, nil
		}
		return nil, errors.New("the destination has not granted Full read access")
	}
	m.mu.Unlock()
	if p == nil {
		return nil, errors.New("waiting for the destination to accept this transfer")
	}
	if req.Action == "list" {
		ref, after := req.List, req.Folder
		if ref == nil {
			location, err := m.tree.resolveFolder(ctx, req.Folder)
			if err != nil {
				return nil, err
			}
			ref, after = &fileRef{Volume: location.Volume.ID, Path: location.Path}, ""
		}
		folders, err := m.listSaveFolders(ctx, *ref, after)
		if err == nil && !m.placementAllowed(origin) {
			return nil, errors.New("Full read access was revoked")
		}
		return folders, err
	}
	var folder string
	if req.Action == "set" && req.Folder != "" {
		var err error
		folder, _, err = m.saveFolder(ctx, req.Folder)
		if err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if req.Action == "status" {
		view := p.placementView
		view.Wrapped = p.Path != "" && len(p.Items) == 0
		if p.busy {
			view.State = "saving"
		}
		return view, nil
	}
	if req.Action == "cancel" && m.placementAllowed(origin) {
		if p.cancel == nil || p.State != "saving" {
			return nil, errors.New("there is no cancellable save for this transfer")
		}
		p.cancel()
		return p.placementView, nil
	}
	if req.Action != "set" || !m.placementAllowed(origin) {
		return nil, errors.New("Save to is unavailable")
	}
	explicit := folder != ""
	if folder == "" {
		folder = p.Default
	}
	unwrap := explicit && p.Path != "" && len(p.Items) == 0 && samePlacementFolder(filepath.Dir(p.Path), folder)
	if p.busy || p.Commit != nil || p.FlatCommit != nil || (p.Moved && !unwrap) {
		return nil, errors.New("this transfer cannot be moved again while saving or after it has moved")
	}
	if p.Path != "" && (len(p.Items) != 0 && samePlacementFolder(p.Path, folder) ||
		!explicit && len(p.Items) == 0 && samePlacementFolder(filepath.Dir(p.Path), folder)) {
		return p.placementView, nil
	}
	old, wasFlat := p.placementView, p.Flatten
	p.Flatten = explicit || len(p.Items) != 0
	p.Folder, p.Error = folder, ""
	if err := m.persistPlacement(key, p); err != nil {
		p.placementView, p.Flatten = old, wasFlat
		return nil, err
	}
	if p.Current != "" {
		m.startPlacementLocked(key, p)
	}
	p.Wrapped = p.Path != "" && len(p.Items) == 0
	return p.placementView, nil
}

// The receive worker has validated the payload and holds jobs.mu.
func (m *jobs) acceptPlacementLocked(j *job, payload, stamp string) (string, error) {
	key := j.saveKey
	p := m.placements[key]
	if p.Current != "" {
		return p.Path, nil
	}
	if !p.Flatten && p.Folder == p.Default {
		output := filepath.Join(p.Default, p.Name)
		if err := m.commitPlacementLocked(key, p, payload, output, stamp, false, nil); err == nil {
			return output, nil
		} else if p.Commit != nil {
			return "", err
		}
	}
	stage, err := os.MkdirTemp(p.Default, incomingPrefix+"save-")
	if err != nil {
		return "", err
	}
	p.Stage, p.Token = stage, randomID()
	if err := makePrivateDir(stage); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(stage, stageMarker), []byte(p.Token), 0600); err != nil {
		return "", err
	}
	if err := m.commitPlacementLocked(key, p, payload, filepath.Join(stage, "payload"), stamp, false, nil); err != nil {
		return "", err
	}
	m.startPlacementLocked(key, p)
	return "", nil
}

func placementIdentity(path string) (sourceIdentity, error) {
	file, err := os.Open(path)
	if err != nil {
		return sourceIdentity{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return sourceIdentity{}, err
	}
	return sourceFileIdentity(file, info)
}

func placementStamp(ctx context.Context, path string) (string, error) {
	return stampPlacementTree(ctx, path, false)
}

func placementStampMatches(ctx context.Context, path, stamp string) bool {
	current, err := placementStamp(ctx, path)
	if err != nil || current == stamp {
		return err == nil
	}
	// Older transfer receipts also recorded directory sizes and timestamps.
	legacy, err := stampPlacementTree(ctx, path, true)
	return err == nil && legacy == stamp
}

func stampPlacementTree(ctx context.Context, path string, legacy bool) (string, error) {
	hash := sha256.New()
	encode := json.NewEncoder(hash)
	err := filepath.WalkDir(path, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() || info.Mode()&(os.ModeIrregular|os.ModeSymlink) != 0 {
			return errors.New("the transfer folder contains an unsupported item")
		}
		rel, err := filepath.Rel(path, name)
		if err != nil {
			return err
		}
		if info.IsDir() && !legacy {
			return encode.Encode([]any{rel, info.Mode()})
		}
		return encode.Encode([]any{rel, info.Mode(), info.Size(), info.ModTime().UnixNano()})
	})
	return hex.EncodeToString(hash.Sum(nil)), err
}

func (m *jobs) commitPlacementLocked(key string, p *filePlacement, from, to, stamp string, move bool, remove *placementOriginal) error {
	identity, err := placementIdentity(from)
	if err != nil {
		return err
	}
	p.Commit = &placementCommit{From: from, To: to, Identity: identity, Stamp: stamp, Move: move, Remove: remove}
	if err = m.persistPlacement(key, p); err != nil {
		p.Commit = nil
		return err
	}
	if err := publishPayload(from, to); err != nil {
		p.Commit = nil
		_ = m.persistPlacement(key, p)
		return err
	}
	return m.finishPlacementCommitLocked(key, p)
}

func (m *jobs) finishPlacementCommitLocked(key string, p *filePlacement) error {
	commit := p.Commit
	p.Current, p.Stamp, p.CurrentID, p.Moved = commit.To, commit.Stamp, commit.Identity, p.Moved || commit.Move
	p.Remove = commit.Remove
	if p.Stage != "" && commit.To == filepath.Join(p.Stage, "payload") {
		p.State, p.Path = "ready", ""
	} else {
		p.State, p.Path = "saved", commit.To
	}
	p.Error, p.Commit = "", nil
	if err := m.persistPlacement(key, p); err != nil {
		p.Commit = commit
		return err
	}
	if j := m.items[p.Job]; j != nil {
		j.Destination = p.Path
		_ = m.persistJobLocked(j)
	}
	return nil
}

func (m *jobs) startPlacementLocked(key string, p *filePlacement) {
	if p.busy || p.Commit != nil || p.FlatCommit != nil || m.closing {
		return
	}
	p.busy, p.State = true, "saving"
	_ = m.persistPlacement(key, p)
	m.wakeChangedLocked()
	ctx, cancel := context.WithCancel(m.ctx)
	p.cancel = cancel
	from, target, stamp := p.Current, p.Folder, p.Stamp
	move := p.Path != ""
	m.workerLocked(func() {
		defer cancel()
		err := m.placeFiles(ctx, key, p, from, target, stamp, move)
		m.mu.Lock()
		defer m.mu.Unlock()
		p.busy, p.cancel = false, nil
		m.wakeChangedLocked()
		if err != nil {
			p.State, p.Error = "save-failed", err.Error()
			if errors.Is(ctx.Err(), context.Canceled) {
				p.Error = "Save cancelled. Choose Save to to try again."
			}
			_ = m.persistPlacement(key, p)
		}
	})
}

func (m *jobs) placeFiles(ctx context.Context, key string, p *filePlacement, from, target, stamp string, move bool) error {
	if !m.placementAllowed(p.Origin) && (p.Flatten || move || target != p.Default) {
		return errors.New("Full read access was revoked on the destination")
	}
	if !move && !p.ownsStage() {
		return errors.New("the verified transfer staging folder is unavailable")
	}
	folder, original, err := m.saveFolder(ctx, target)
	if err != nil {
		return err
	}
	if relative, err := filepath.Rel(nativeSourcePath(from), folder); err == nil && filepath.IsLocal(relative) {
		return errors.New("choose a destination outside the original transfer folder")
	}
	output := filepath.Join(folder, p.Name)
	items := p.Items
	checkSource := func() error {
		if len(items) != 0 {
			return checkPlacementItems(ctx, from, items)
		}
		if !placementStampMatches(ctx, from, stamp) {
			return errors.New("the original transfer folder has changed")
		}
		return nil
	}
	if err := checkSource(); err != nil {
		return err
	}
	identity, err := placementIdentity(from)
	if err != nil || identity != p.CurrentID {
		return errors.New("the original transfer folder was replaced")
	}
	commit := func(candidate, snapshot string, remove *placementOriginal) error {
		candidateItems := items
		if p.Flatten && (len(items) == 0 || candidate != from) {
			var err error
			candidateItems, err = readPlacementItems(ctx, candidate)
			if err != nil {
				return err
			}
		}
		_, info, err := m.saveFolder(ctx, folder)
		if err != nil || !os.SameFile(original, info) {
			return errors.New("the destination folder changed while saving")
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		m.store.mu.RLock()
		defer m.store.mu.RUnlock()
		if (p.Flatten || move || target != p.Default) && p.Origin != m.store.id && !m.store.settings.Peers[p.Origin].Read {
			return errors.New("Full read access was revoked on the destination")
		}
		if p.Flatten {
			return m.commitFlatPlacementLocked(key, p, candidate, folder, candidateItems, move, remove)
		}
		return m.commitPlacementLocked(key, p, candidate, output, snapshot, move, remove)
	}
	targetID, err := placementIdentity(folder)
	if err != nil {
		return err
	}
	crossVolume := targetID.Volume != identity.Volume
	if !crossVolume {
		var remove *placementOriginal
		if p.Flatten && move && len(items) == 0 {
			remove = &placementOriginal{Path: from, Identity: identity, Empty: true}
		}
		err = commit(from, stamp, remove)
		crossVolume = isCrossDeviceMove(err)
		if err != nil && !crossVolume {
			return err
		}
	}
	if crossVolume {
		stage, err := os.MkdirTemp(folder, incomingPrefix+"move-")
		if err != nil {
			return err
		}
		if err := makePrivateDir(stage); err != nil {
			_ = os.RemoveAll(stage)
			return err
		}
		token := randomID()
		if err := os.WriteFile(filepath.Join(stage, stageMarker), []byte(token), 0600); err != nil {
			_ = os.RemoveAll(stage)
			return err
		}
		m.mu.Lock()
		p.CopyStage, p.CopyToken = stage, token
		err = m.persistPlacement(key, p)
		m.mu.Unlock()
		defer m.cleanPlacementCopy(key, p)
		if err != nil {
			return err
		}
		payload := filepath.Join(stage, "payload")
		if err := copyPlacement(ctx, from, payload, items); err != nil {
			return err
		}
		if err := checkSource(); err != nil {
			return errors.New("the original transfer folder changed during the copy")
		}
		copyStamp, err := placementStamp(ctx, payload)
		if err != nil {
			return err
		}
		var remove *placementOriginal
		if move {
			remove = &placementOriginal{Path: from, Stamp: stamp, Identity: identity, Items: items}
		}
		if err := commit(payload, copyStamp, remove); err != nil {
			return err
		}
	}
	m.cleanPlacementOriginal(key, p)
	if p.Stage != "" {
		stage := p.stageRecord()
		_ = removeOwnedReceive(&stage)
	}
	return nil
}

func (m *jobs) cleanPlacementCopy(key string, p *filePlacement) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.CopyStage == "" || p.FlatCommit != nil {
		return
	}
	stage := retainedReceive{Destination: filepath.Dir(p.CopyStage), Directory: p.CopyStage, Token: p.CopyToken}
	if removeOwnedReceive(&stage) == nil {
		p.CopyStage, p.CopyToken = "", ""
		_ = m.persistPlacement(key, p)
	}
}

func (m *jobs) cleanPlacementOriginal(key string, p *filePlacement) {
	if p.Remove == nil {
		return
	}
	remove := p.Remove
	identity, err := placementIdentity(remove.Path)
	if err == nil && identity == remove.Identity {
		if err := removePlacedOriginal(m.ctx, remove); err != nil {
			return
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p.Remove = nil
	_ = m.persistPlacement(key, p)
}

func copyPlacement(ctx context.Context, from, to string, items []placementItem) error {
	root, err := os.OpenRoot(from)
	if err != nil {
		return err
	}
	defer root.Close()
	copyEntry := func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		name, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		target := filepath.Join(to, name)
		if entry.IsDir() {
			return os.Mkdir(target, 0700)
		}
		if !entry.Type().IsRegular() {
			return errors.New("the original transfer contains an unsupported item")
		}
		return copyPlacementFile(ctx, root, name, target)
	}
	if len(items) == 0 {
		return filepath.WalkDir(from, copyEntry)
	}
	if err := os.Mkdir(to, 0700); err != nil {
		return err
	}
	for _, item := range items {
		if err := filepath.WalkDir(filepath.Join(from, item.Name), copyEntry); err != nil {
			return err
		}
	}
	return nil
}

type placementReader struct {
	ctx context.Context
	io.Reader
}

func (r placementReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func copyPlacementFile(ctx context.Context, root *os.Root, source, target string) error {
	before, err := root.Lstat(source)
	if err != nil || !before.Mode().IsRegular() {
		return errors.New("the source file changed while saving")
	}
	in, err := root.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return errors.New("the source file changed while saving")
	}
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, sum), placementReader{ctx, in})
	if err == nil {
		err = out.Sync()
	}
	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}
	verify, err := os.Open(target)
	if err != nil {
		return err
	}
	defer verify.Close()
	check := sha256.New()
	if _, err := io.Copy(check, placementReader{ctx, verify}); err != nil {
		return err
	}
	if string(check.Sum(nil)) != string(sum.Sum(nil)) {
		return errors.New("the copied file did not match the verified transfer")
	}
	if err := os.Chmod(target, opened.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(target, opened.ModTime(), opened.ModTime())
}

func (m *jobs) restorePlacements() {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries, _ := os.ReadDir(m.placementRecords())
	for _, entry := range entries {
		key, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validHex(key, 64) || !entry.Type().IsRegular() {
			continue
		}
		var p filePlacement
		path := filepath.Join(m.placementRecords(), entry.Name())
		if readTransferRecord(path, &p, 4<<20) != nil ||
			key != placementKey(p.Origin, p.Source, p.ID) || !localComponent(p.Name) {
			continue
		}
		if p.Commit != nil {
			if identity, err := placementIdentity(p.Commit.To); err == nil && identity == p.Commit.Identity {
				_ = m.finishPlacementCommitLocked(key, &p)
			} else {
				p.Commit = nil
			}
		}
		if p.FlatCommit != nil {
			m.restoreFlatPlacementLocked(key, &p)
		}
		resume := p.Commit == nil && p.FlatCommit == nil && p.Current != "" && (p.State == "saving" || p.State == "ready" ||
			p.State == "saved" && !p.Moved && filepath.Dir(p.Path) != p.Folder && (len(p.Items) == 0 || p.Path != p.Folder))
		m.placements[key] = &p
		if p.Current != "" && p.Commit == nil && p.FlatCommit == nil {
			if j := m.items[p.Job]; j != nil && j.saveKey == key {
				j.State, j.Percent, j.Destination, j.Message = "complete", 100, p.Path, ""
				j.cancel()
				_ = m.persistJobLocked(j)
			}
		}
		if p.CopyStage != "" || p.Remove != nil || p.Path != "" && p.Stage != "" {
			p.busy = true
			m.workerLocked(func() {
				m.cleanPlacementCopy(key, &p)
				m.cleanPlacementOriginal(key, &p)
				if p.Path != "" && p.Stage != "" {
					stage := p.stageRecord()
					_ = removeOwnedReceive(&stage)
				}
				m.mu.Lock()
				p.busy = false
				if resume {
					m.startPlacementLocked(key, &p)
				}
				m.mu.Unlock()
			})
		} else if resume {
			m.startPlacementLocked(key, &p)
		}
	}
}

func (m *jobs) reapPlacementsLocked(now time.Time) {
	for key, p := range m.placements {
		if p.busy || p.Commit != nil || p.FlatCommit != nil || p.Remove != nil || p.CopyStage != "" ||
			p.Current != "" && p.Path == "" || now.Sub(p.Updated) < savedPartialLifetime {
			continue
		}
		if p.Stage != "" {
			stage := p.stageRecord()
			if removeOwnedReceive(&stage) != nil {
				continue
			}
		}
		if err := os.Remove(filepath.Join(m.placementRecords(), key+".json")); err == nil || os.IsNotExist(err) {
			delete(m.placements, key)
		}
	}
}
