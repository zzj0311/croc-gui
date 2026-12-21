package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"crocgui/internal/releaseinfo"
)

//go:embed web
var webFiles embed.FS

type api struct {
	quit        context.CancelFunc
	store       *store
	links       *links
	jobs        *jobs
	host        string
	token       string
	relayTest   chan struct{}
	desktop     *desktopControls
	update      chan struct{}
	peerUpdates sync.Mutex
	batchMu     sync.Mutex
	batch       *peerUpdateBatch
	pairing     *pairingManager
	headless    bool
}

type deviceView struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Status         string `json:"status"`
	ControlAdapter string `json:"controlAdapter,omitempty"`
	Paired         bool   `json:"paired"`
	Read           bool   `json:"read"`
	Update         bool   `json:"update"`
	SaveTo         bool   `json:"saveTo"`
	DirectAddress  string `json:"directAddress,omitempty"`
	DirectIssue    string `json:"directIssue,omitempty"`
}

type configView struct {
	Name           string       `json:"name"`
	ReceiveDir     string       `json:"receiveDir"`
	RelayAddress   string       `json:"relayAddress"`
	RelayPassword  bool         `json:"hasRelayPassword"`
	AutoStart      bool         `json:"autoStart"`
	HasGitHubToken bool         `json:"hasGitHubToken"`
	Version        string       `json:"version"`
	UpdateNotice   string       `json:"updateNotice,omitempty"`
	AskPairing     bool         `json:"askPairing"`
	HeadlessLinux  bool         `json:"headlessLinux,omitempty"`
	UpdatePlatform string       `json:"updatePlatform"`
	BrowserHomes   browserHomes `json:"browserHomes"`
	PreviewLimitMB int          `json:"previewLimitMB"`
}

type dashboard struct {
	Config          configView       `json:"config"`
	Devices         []deviceView     `json:"devices"`
	Jobs            []jobView        `json:"jobs"`
	Croc            bool             `json:"croc"`
	Pairing         []pairingView    `json:"pairing,omitempty"`
	SavedPartials   int              `json:"savedPartials"`
	UpdateDownloads []updateDownload `json:"updateDownloads,omitempty"`
	PeerUpdateBatch *peerUpdateBatch `json:"peerUpdateBatch,omitempty"`
	SleepProtection string           `json:"sleepProtection,omitempty"`
}

func (a *api) handler() http.Handler {
	return a.makeHandler(false)
}

func (a *api) makeHandler(native bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", a.state)
	mux.HandleFunc("POST /api/transfers/clear-partials", func(w http.ResponseWriter, _ *http.Request) {
		n, err := a.jobs.cleanRetained(time.Now(), true)
		reply(w, map[string]int{"removed": n}, err)
	})
	mux.HandleFunc("GET /api/invite", func(w http.ResponseWriter, r *http.Request) {
		reply(w, struct {
			Invite string `json:"invite"`
		}{a.store.invite()}, nil)
	})
	mux.HandleFunc("POST /api/preview", a.pair)
	mux.HandleFunc("POST /api/pair", a.pair)
	mux.HandleFunc("POST /api/pairing/{action}", a.pairingAction)
	mux.HandleFunc("POST /api/peer/{id}", a.peer)
	mux.HandleFunc("POST /api/settings", a.settings)
	mux.HandleFunc("GET /api/browser-volumes", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, a.store.snapshot().Browser.volumeList(localVolumes()), nil)
	})
	mux.HandleFunc("GET /api/headless-service", a.headlessStatus)
	mux.HandleFunc("POST /api/test-relay", a.testRelay)
	mux.HandleFunc("GET /api/update", func(w http.ResponseWriter, r *http.Request) {
		view, _, err := latestUpdate(r.Context(), a.store.snapshot().GitHubToken)
		reply(w, view, err)
	})
	mux.HandleFunc("POST /api/update/install", a.installRelease)
	mux.HandleFunc("GET /api/peer/{id}/update", a.peerUpdateInfo)
	mux.HandleFunc("POST /api/peer/{id}/update", a.requestPeerUpdate)
	mux.HandleFunc("POST /api/peer-updates", a.startPeerUpdateBatch)
	mux.HandleFunc("POST /api/peer/{id}/list", a.list)
	mux.HandleFunc("POST /api/peer/{id}/resolve-folder", a.resolveFolder)
	mux.HandleFunc("POST /api/peer/{id}/browse-edit", a.editBrowser)
	mux.HandleFunc("POST /api/peer/{id}/file-preview", a.filePreview)
	mux.HandleFunc("POST /api/peer/{id}/fetch", a.fetch)
	mux.HandleFunc("GET /api/peer/{id}/copy-targets", a.copyTargets)
	mux.HandleFunc("POST /api/peer/{id}/copy", a.copy)
	mux.HandleFunc("POST /api/desktop/show", func(w http.ResponseWriter, r *http.Request) {
		if a.desktop == nil {
			http.NotFound(w, r)
			return
		}
		a.desktop.show()
		reply(w, nil, nil)
	})
	if native {
		mux.HandleFunc("GET /native/token", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, struct {
				Token string `json:"token"`
			}{a.token}, nil)
		})
		mux.HandleFunc("POST /api/desktop/pick", a.pickFiles)
		mux.HandleFunc("POST /api/desktop/pick-save-folder", func(w http.ResponseWriter, r *http.Request) {
			if a.desktop == nil || a.desktop.pickSaveFolder == nil {
				http.NotFound(w, r)
				return
			}
			folder, err := a.desktop.pickSaveFolder()
			reply(w, folder, err)
		})
		mux.HandleFunc("POST /api/desktop/target", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Peer string `json:"peer"`
			}
			if decode(w, r, &req) {
				a.desktop.selectPeer(req.Peer)
				reply(w, nil, nil)
			}
		})
		mux.HandleFunc("GET /api/desktop/quick", func(w http.ResponseWriter, _ *http.Request) {
			reply(w, a.desktop.quick.snapshot(), nil)
		})
		mux.HandleFunc("POST /api/desktop/quick/hide", func(w http.ResponseWriter, _ *http.Request) {
			a.desktop.hideQuick()
			reply(w, nil, nil)
		})
		mux.HandleFunc("POST /api/desktop/quick", func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Peer string `json:"peer"`
			}
			if decode(w, r, &req) {
				a.desktop.quick.selectPeer(req.Peer)
				reply(w, a.desktop.quick.snapshot(), nil)
			}
		})
	}
	mux.HandleFunc("POST /api/job/{id}/{action}", a.job)
	mux.HandleFunc("POST /api/quit", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, nil)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		a.quit()
	})
	content, _ := fs.Sub(webFiles, "web")
	mux.Handle("GET /", http.FileServerFS(content))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' blob:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		if !native && r.Host != a.host {
			http.Error(w, "Invalid dashboard host", http.StatusMisdirectedRequest)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			expected := "Bearer " + a.token
			origin := r.Header.Get("Origin")
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(expected)) != 1 ||
				(!native && origin != "" && origin != "http://"+a.host) {
				http.Error(w, "Open Croc GUI from the tray to connect", http.StatusUnauthorized)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func (a *api) pickFiles(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Peer   string `json:"peer"`
		Folder bool   `json:"folder"`
	}
	if !decode(w, r, &req) {
		return
	}
	paths, err := a.desktop.pick(req.Folder)
	if err != nil || len(paths) == 0 {
		reply(w, nil, err)
		return
	}
	view, err := a.jobs.sendPaths(req.Peer, paths)
	reply(w, view, err)
}

func reply(w http.ResponseWriter, value any, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		value = struct {
			Error string `json:"error"`
		}{err.Error()}
	} else if value == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	_ = json.NewEncoder(w).Encode(value)
}

func decode(w http.ResponseWriter, r *http.Request, out any) bool {
	reader := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20))
	reader.DisallowUnknownFields()
	if err := reader.Decode(out); err != nil || reader.Decode(new(any)) != io.EOF {
		reply(w, nil, errors.New("invalid or oversized request"))
		return false
	}
	return true
}

func (a *api) state(w http.ResponseWriter, _ *http.Request) {
	cfg := a.store.snapshot()
	notice, _ := os.ReadFile(filepath.Join(a.store.dir, "update-status"))
	data := dashboard{
		Config: configView{
			Name: cfg.Name, ReceiveDir: cfg.ReceiveDir, RelayAddress: cfg.Relay.Address,
			RelayPassword: cfg.Relay.Password != "", AutoStart: cfg.AutoStart,
			HasGitHubToken: cfg.GitHubToken != "", Version: releaseinfo.Version, UpdateNotice: string(notice),
			AskPairing: cfg.AskPairing, HeadlessLinux: a.isHeadlessLinux(),
			UpdatePlatform: packageLabel(),
			BrowserHomes:   cfg.Browser.Homes,
			PreviewLimitMB: cfg.previewLimitMB(),
		},
		Devices: make([]deviceView, 0), Jobs: a.jobs.views(), Croc: a.jobs.binary != "",
		SavedPartials: a.jobs.savedPartialCount(), UpdateDownloads: partialUpdateViews(a.store.dir),
		PeerUpdateBatch: a.batchView(), SleepProtection: a.jobs.sleepNotice(),
	}
	if a.pairing != nil {
		data.Pairing = a.pairing.views()
	}
	for id, p := range cfg.Peers {
		view := deviceView{ID: id, Name: p.Name, Status: "offline", Paired: true, Read: p.Read, Update: p.Update, SaveTo: p.SaveTo}
		view.DirectAddress, view.DirectIssue = p.DirectAddress, a.links.directStatus(id)
		if s := a.links.current(id, ""); s != nil {
			view.Status, view.ControlAdapter = string(s.route), s.adapter
			if s.route == directRoute {
				view.DirectIssue = ""
			}
		}
		data.Devices = append(data.Devices, view)
	}
	for _, d := range a.links.discoveries() {
		if _, paired := cfg.Peers[d.ID]; !paired {
			data.Devices = append(data.Devices, deviceView{ID: d.ID, Name: d.Name, Status: "nearby"})
		}
	}
	sort.Slice(data.Devices, func(i, j int) bool {
		left, right := data.Devices[i], data.Devices[j]
		if left.Paired != right.Paired {
			return left.Paired
		}
		if left.Name != right.Name {
			return left.Name < right.Name
		}
		return left.ID < right.ID
	})
	reply(w, data, nil)
}

func (a *api) pair(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Invite string `json:"invite"`
		ID     string `json:"id,omitempty"`
		Read   *bool  `json:"read,omitempty"`
		Update *bool  `json:"update,omitempty"`
	}
	if !decode(w, r, &req) {
		return
	}
	p, err := a.store.parseInvite(req.Invite)
	if err != nil {
		reply(w, nil, err)
		return
	}
	if r.URL.Path == "/api/preview" {
		saved, paired := a.store.snapshot().Peers[p.ID]
		reply(w, deviceView{ID: p.ID, Name: p.Name, Paired: paired, Read: !paired || saved.Read, Update: !paired || saved.Update}, nil)
		return
	}
	if req.ID != p.ID {
		reply(w, nil, errors.New("review the invite before approving it"))
		return
	}
	err = a.store.update(func(cfg *settings) error {
		if saved, exists := cfg.Peers[p.ID]; exists {
			if string(saved.Exchange) != string(p.Exchange) {
				return errors.New("the device exchange key has changed")
			}
			p.Read, p.Update = saved.Read, saved.Update
			p.SaveTo = saved.SaveTo
			p.DirectAddress = saved.DirectAddress
		} else {
			p.Read, p.Update = req.Read == nil || *req.Read, req.Update == nil || *req.Update
		}
		cfg.Peers[p.ID] = p
		return nil
	})
	reply(w, deviceView{ID: p.ID, Name: p.Name, Paired: true, Read: p.Read, Update: p.Update}, err)
}

func (a *api) peer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Read           bool    `json:"read"`
		Update         *bool   `json:"update"`
		SaveTo         *bool   `json:"saveTo"`
		ManageBrowsing *bool   `json:"manageBrowsing,omitempty"` // Accepted from older dashboard builds.
		Remove         bool    `json:"remove"`
		DirectAddress  *string `json:"directAddress,omitempty"`
	}
	if !decode(w, r, &req) {
		return
	}
	id := r.PathValue("id")
	if req.DirectAddress != nil {
		*req.DirectAddress = strings.TrimSpace(*req.DirectAddress)
		if *req.DirectAddress != "" && !validDirectAddress(*req.DirectAddress) {
			reply(w, nil, errors.New("enter a direct address as host:port"))
			return
		}
	}
	err := a.store.update(func(cfg *settings) error {
		p, ok := cfg.Peers[id]
		if !ok {
			return errors.New("device is not paired")
		}
		if req.Remove {
			delete(cfg.Peers, id)
		} else {
			p.Read = req.Read
			if req.DirectAddress != nil {
				p.DirectAddress = *req.DirectAddress
			}
			if req.Update != nil {
				p.Update = *req.Update
			}
			if req.SaveTo != nil {
				p.SaveTo = *req.SaveTo
			}
			cfg.Peers[id] = p
		}
		return nil
	})
	if err == nil {
		if req.DirectAddress != nil {
			a.links.mu.Lock()
			delete(a.links.probeAfter, id)
			delete(a.links.directIssue, id)
			a.links.mu.Unlock()
		}
		if req.Remove {
			a.links.drop(id)
			a.jobs.cancelPeer(id, false)
			a.jobs.previews.purge(id)
		} else if !req.Read {
			a.jobs.cancelPeer(id, true)
		}
		if req.Update != nil && !*req.Update {
			a.jobs.cancelIncomingUpdates(id)
		}
	}
	reply(w, nil, err)
}

func (a *api) settings(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name             string              `json:"name"`
		ReceiveDir       string              `json:"receiveDir"`
		RelayAddress     string              `json:"relayAddress"`
		RelayPassword    string              `json:"relayPassword"`
		ClearPassword    bool                `json:"clearPassword"`
		AutoStart        bool                `json:"autoStart"`
		AskPairing       *bool               `json:"askPairing,omitempty"`
		GitHubToken      string              `json:"githubToken"`
		ClearGitHubToken bool                `json:"clearGitHubToken"`
		Browser          *browserPreferences `json:"browser,omitempty"`
		PreviewLimitMB   *int                `json:"previewLimitMB,omitempty"`
	}
	if !decode(w, r, &req) {
		return
	}
	if req.Browser != nil {
		if err := validateBrowserPreferences(req.Browser); err != nil {
			reply(w, nil, err)
			return
		}
	}
	if req.PreviewLimitMB != nil && (*req.PreviewLimitMB < 0 || *req.PreviewLimitMB > maxPreviewMB) {
		reply(w, nil, errors.New("enter a preview limit between 0 and 50 MB"))
		return
	}
	req.Name, req.RelayAddress = strings.TrimSpace(req.Name), strings.TrimSpace(req.RelayAddress)
	req.RelayPassword = strings.TrimSpace(req.RelayPassword)
	req.GitHubToken = strings.TrimSpace(req.GitHubToken)
	if len(req.GitHubToken) > 1024 || strings.ContainsAny(req.GitHubToken, " \x00\r\n\t") {
		reply(w, nil, errors.New("enter a valid GitHub release token"))
		return
	}
	if !validName(req.Name) || !filepath.IsAbs(req.ReceiveDir) || strings.ContainsRune(req.ReceiveDir, 0) {
		reply(w, nil, errors.New("enter a device name and an absolute receive folder path"))
		return
	}
	req.ReceiveDir = filepath.Clean(req.ReceiveDir)
	rel, err := filepath.Rel(a.store.dir, req.ReceiveDir)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		reply(w, nil, errors.New("choose a receive folder outside the app data directory"))
		return
	}
	if (req.RelayAddress != "" && !validRelayAddress(req.RelayAddress)) ||
		len(req.RelayPassword) > 1024 || strings.ContainsRune(req.RelayPassword, 0) {
		reply(w, nil, errors.New("enter a relay address in host:port form and a valid password"))
		return
	}
	old := a.store.snapshot()
	err = a.store.update(func(cfg *settings) error {
		cfg.Name, cfg.ReceiveDir = req.Name, req.ReceiveDir
		if req.PreviewLimitMB != nil {
			cfg.PreviewLimitMB = req.PreviewLimitMB
		}
		if req.Browser != nil {
			cfg.Browser.Homes = req.Browser.Homes
			for id, preference := range req.Browser.Volumes {
				if preference == "auto" {
					delete(cfg.Browser.Volumes, id)
				} else {
					cfg.Browser.Volumes[id] = preference
				}
			}
			if len(req.Browser.Volumes) > 0 {
				cfg.Browser.VisibilityRevision++
			}
			if len(cfg.Browser.Volumes) > 4096 {
				return errors.New("too many saved volume preferences")
			}
		}
		if req.AskPairing != nil {
			cfg.AskPairing = *req.AskPairing
		}
		cfg.Relay.Address = req.RelayAddress
		if req.ClearPassword || req.RelayAddress == "" {
			cfg.Relay.Password = ""
		} else if req.RelayPassword != "" {
			cfg.Relay.Password = req.RelayPassword
		}
		if req.ClearGitHubToken {
			cfg.GitHubToken = ""
		} else if req.GitHubToken != "" {
			cfg.GitHubToken = req.GitHubToken
		}
		if cfg.AutoStart != req.AutoStart {
			if a.isHeadlessLinux() {
				return errors.New("manage headless startup with the systemd user service")
			}
			if err := setAutoStart(req.AutoStart); err != nil {
				return err
			}
			cfg.AutoStart = req.AutoStart
		}
		return nil
	})
	if err != nil && req.AutoStart != old.AutoStart {
		_ = setAutoStart(old.AutoStart)
	}
	reply(w, nil, err)
}

func (a *api) installRelease(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Version string `json:"version"`
	}
	if !decode(w, r, &req) {
		return
	}
	if _, ok := stableVersion(req.Version); !ok {
		reply(w, nil, errors.New("check for the latest update again"))
		return
	}
	if _, err := a.prepareRelease(r.Context(), req.Version, ""); err != nil {
		reply(w, nil, err)
		return
	}
	reply(w, nil, nil)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	a.quit()
}

func (a *api) testRelay(w http.ResponseWriter, r *http.Request) {
	select {
	case a.relayTest <- struct{}{}:
		defer func() { <-a.relayTest }()
	default:
		reply(w, nil, errors.New("a relay test is already running"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	reply(w, checkRelay(ctx, a.store.snapshot().Relay, a.jobs.binary, a.jobs.work), nil)
}

func (a *api) list(w http.ResponseWriter, r *http.Request) {
	var req listRequest
	if !decode(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var result listing
	peer := r.PathValue("id")
	err := a.jobs.callReadPeer(ctx, peer, "list", req, &result)
	reply(w, result, err)
}

func (a *api) resolveFolder(w http.ResponseWriter, r *http.Request) {
	var path string
	if !decode(w, r, &path) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	var result folderLocation
	peer := r.PathValue("id")
	err := a.jobs.callReadPeer(ctx, peer, "resolve-folder", path, &result)
	reply(w, result, err)
}

func (a *api) editBrowser(w http.ResponseWriter, r *http.Request) {
	var req browserEdit
	if !decode(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	err := a.jobs.callReadPeer(ctx, r.PathValue("id"), "browse-edit", req, nil)
	reply(w, nil, err)
}

func (a *api) fetch(w http.ResponseWriter, r *http.Request) {
	var refs []fileRef
	if !decode(w, r, &refs) {
		return
	}
	view, err := a.jobs.fetch(r.PathValue("id"), refs)
	reply(w, view, err)
}

func (a *api) job(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	switch r.PathValue("action") {
	case "save-to":
		var req placementRequest
		if !decode(w, r, &req) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		value, err := a.jobs.jobPlacement(ctx, id, req)
		reply(w, value, err)
	case "cancel":
		reply(w, nil, a.jobs.cancelLocal(id))
	case "retry":
		view, err := a.jobs.retry(id)
		reply(w, view, err)
	case "open":
		a.jobs.mu.Lock()
		var path string
		if j := a.jobs.items[id]; j != nil && j.State == "complete" {
			path = j.Destination
		}
		a.jobs.mu.Unlock()
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			reply(w, nil, errors.New("the destination folder is unavailable"))
			return
		}
		reply(w, nil, openDesktop(path))
	default:
		http.NotFound(w, r)
	}
}
