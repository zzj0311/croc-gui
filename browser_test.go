package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBrowseSortAcrossPages(t *testing.T) {
	root := t.TempDir()
	modified := time.Unix(1750000000, 0)
	for i := 1; i <= pageSize+9; i++ {
		name := filepath.Join(root, fmt.Sprintf("file%d", i))
		if err := os.WriteFile(name, make([]byte, i%7), 0600); err != nil {
			t.Fatal(err)
		}
		stamp := modified.Add(time.Duration(i%4) * time.Second)
		if err := os.Chtimes(name, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	for i, number := range []int{1, 2, 10} {
		name := filepath.Join(root, fmt.Sprintf("folder%d", number))
		if err := os.Mkdir(name, 0700); err != nil {
			t.Fatal(err)
		}
		stamp := modified.Add(time.Duration(i) * time.Second)
		if err := os.Chtimes(name, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	tree := fileTree{stateDir: t.TempDir()}
	ref := fileReference(t, root)
	for _, column := range []string{"name", "size", "modified"} {
		for _, desc := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-descending-%t", column, desc), func(t *testing.T) {
				req := listRequest{fileRef: ref, Sort: column, Descending: desc}
				first, err := tree.list(t.Context(), req, browserPreferences{})
				if err != nil || len(first.Entries) != pageSize || first.Next == "" {
					t.Fatalf("first page has %d entries and cursor %t: %v", len(first.Entries), first.Next != "", err)
				}
				req.After = first.Next
				second, err := tree.list(t.Context(), req, browserPreferences{})
				if err != nil || len(second.Entries) != 12 || second.Next != "" {
					t.Fatalf("second page has %d entries and cursor %t: %v", len(second.Entries), second.Next != "", err)
				}
				items := append(first.Entries, second.Entries...)
				seen := make(map[string]bool)
				number := func(e entry) int {
					n, _ := strconv.Atoi(strings.TrimPrefix(strings.TrimPrefix(e.Name, "file"), "folder"))
					return n
				}
				for index, item := range items {
					if seen[item.Name] || item.Folder != (index < 3) {
						t.Fatalf("unexpected entry %q at row %d", item.Name, index)
					}
					seen[item.Name] = true
					if index == 0 || index == 3 {
						continue
					}
					prev := items[index-1]
					n := 0
					if column == "size" && !item.Folder {
						n = cmp.Compare(prev.Size, item.Size)
					} else if column == "modified" {
						n = prev.Modified.Compare(item.Modified)
					}
					if n == 0 {
						n = cmp.Compare(number(prev), number(item))
					}
					if desc && n <= 0 || !desc && n >= 0 {
						t.Fatalf("unexpected order across pages: %q before %q", prev.Name, item.Name)
					}
				}
				req.Descending = !req.Descending
				if _, err := tree.list(t.Context(), req, browserPreferences{}); err == nil {
					t.Fatal("accepted a cursor from a different sort order")
				}
			})
		}
	}
	legacy, err := tree.list(t.Context(), listRequest{fileRef: ref}, browserPreferences{})
	if err != nil || len(legacy.Entries) != pageSize || legacy.Next != legacy.Entries[pageSize-1].Name {
		t.Fatalf("legacy listing lost its filename cursor: %v", err)
	}
}

func TestResolveBrowserHomeAndPaths(t *testing.T) {
	home := t.TempDir()
	env := "HOME"
	if runtime.GOOS == "windows" {
		env = "USERPROFILE"
	}
	t.Setenv(env, home)
	folder := filepath.Join(home, "My folder")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, ".ssh"), 0700); err != nil {
		t.Fatal(err)
	}
	tree := fileTree{stateDir: t.TempDir()}
	for _, path := range []string{"~", "~/My folder", folder} {
		loc, err := tree.resolveFolder(t.Context(), path)
		if err != nil || loc.Volume.ID == "" || loc.Path == nil {
			t.Fatalf("resolve %q: %+v, %v", path, loc, err)
		}
	}
	for _, path := range []string{"My folder", "~/missing", "~other", filepath.Join(home, ".ssh")} {
		if _, err := tree.resolveFolder(t.Context(), path); err == nil {
			t.Fatalf("unexpectedly resolved %q", path)
		}
	}
	loc, err := tree.resolveFolder(t.Context(), folder)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tree.resolveFolder(t.Context(), loc.Volume.Path); err != nil {
		t.Fatalf("could not resolve a volume root: %v", err)
	}
	link := filepath.Join(home, "linked")
	if os.Symlink(folder, link) == nil {
		if _, err := tree.resolveFolder(t.Context(), link); err == nil {
			t.Fatal("followed an arbitrary symlink")
		}
	}
}

func TestBrowseNaturalNameOrdering(t *testing.T) {
	order, _, err := browseOrder(listRequest{Sort: "name"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if order(entry{Name: "File2"}, entry{Name: "file10"}) >= 0 ||
		order(entry{Name: "README"}, entry{Name: "readme"}) == 0 {
		t.Fatal("names must sort naturally with a deterministic case-sensitive tie-breaker")
	}
}

func TestSharingDeviceControlsVolumeVisibility(t *testing.T) {
	host, first, second := testStore(t), testStore(t), testStore(t)
	pairStores(t, host, first, true)
	pairStores(t, host, second, true)
	tree := fileTree{stateDir: host.dir}
	path := t.TempDir()
	loc, err := tree.resolveFolder(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(wantVisible bool) {
		t.Helper()
		manager := &jobs{ctx: t.Context(), store: host, tree: tree}
		for _, peer := range []*store{first, second} {
			s := &session{peer: peer.id}
			data, err := manager.handleRPC(s, "list", json.RawMessage("{}"))
			if err != nil {
				t.Fatal(err)
			}
			visible := false
			for _, v := range data.(listing).Volumes {
				if v.ID == loc.Volume.ID {
					visible = true
				}
			}
			if visible != wantVisible {
				t.Fatalf("volume visibility is %t, expected %t", visible, wantVisible)
			}
			req, _ := json.Marshal(path)
			if _, err := manager.handleRPC(s, "resolve-folder", req); err != nil {
				t.Fatalf("visibility broke path access: %v", err)
			}
		}
	}
	restart := func(preference string) {
		t.Helper()
		if err := host.update(func(s *settings) error {
			s.Browser.Volumes[loc.Volume.ID] = preference
			s.Browser.Homes.Linux = "/srv/home"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		host, err = openStore(host.dir)
		if err != nil {
			t.Fatal(err)
		}
		if host.snapshot().Browser.Homes.Linux != "/srv/home" {
			t.Fatal("home preference did not survive reopening the store")
		}
	}
	restart("hide")
	check(false)
	restart("show")
	check(true)
	if err := host.update(func(s *settings) error {
		peer := s.Peers[first.id]
		peer.Read = false
		s.Peers[first.id] = peer
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	req, _ := json.Marshal(path)
	manager := &jobs{ctx: t.Context(), store: host, tree: tree}
	if _, err := manager.handleRPC(&session{peer: first.id}, "resolve-folder", req); err == nil {
		t.Fatal("resolved a path without full read access")
	}
}

func TestAutomaticVolumeVisibility(t *testing.T) {
	for _, item := range []struct {
		os, path string
		hide     bool
	}{
		{"linux", "/", false}, {"linux", "/mnt/c", false}, {"linux", "/mnt/wslg/distro", true},
		{"linux", "/mnt/wsl-work", false}, {"linux", "/usr/lib/wsl/lib", true},
		{"linux", "/var/lib/docker/overlay2/id/merged", true}, {"linux", "/mnt/archive", false},
		{"darwin", "/", false}, {"darwin", "/System/Volumes/Data", true}, {"darwin", "/Volumes/Backup", false},
		{"windows", "G:\\", false},
	} {
		if got := hideVolumeByDefault(item.os, item.path); got != item.hide {
			t.Errorf("%s %s hidden=%t, want %t", item.os, item.path, got, item.hide)
		}
	}
}

func TestSharedBrowseLayoutSurvivesRestartAndNewPairing(t *testing.T) {
	host, editor, reader := testStore(t), testStore(t), testStore(t)
	pairStores(t, host, editor, true)
	tree := fileTree{stateDir: host.dir}
	parent := t.TempDir()
	folder := filepath.Join(parent, "Shared home")
	hidden := filepath.Join(parent, "Private notes.txt")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hidden, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	parentRef, folderRef, hiddenRef := fileReference(t, parent), fileReference(t, folder), fileReference(t, hidden)
	request := func(peerID, method string, req any) (any, error) {
		t.Helper()
		data, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		manager := &jobs{ctx: t.Context(), store: host, tree: tree}
		return manager.handleRPC(&session{peer: peerID}, method, data)
	}
	access := func(body string) {
		t.Helper()
		a := &api{store: host, jobs: &jobs{}}
		req := httptest.NewRequest(http.MethodPost, "/api/peer/"+editor.id, strings.NewReader(body))
		req.SetPathValue("id", editor.id)
		res := httptest.NewRecorder()
		a.peer(res, req)
		if res.Code != http.StatusNoContent {
			t.Fatalf("could not save access: %s", res.Body.String())
		}
	}
	setHome := browserEdit{Action: "set-home", Item: &folderRef}
	if _, err := request(editor.id, "browse-edit", setHome); err == nil {
		t.Fatal("Full read access alone allowed changing Home")
	}
	access(`{"read":true,"manageBrowsing":true}`)
	access(`{"read":true}`) // A legacy dashboard leaves the grant unspecified.
	if _, err := request(editor.id, "browse-edit", browserEdit{Action: "set-home", Item: &hiddenRef}); err == nil {
		t.Fatal("a regular file was accepted as Home")
	}
	for _, edit := range []browserEdit{setHome, {Action: "hide", Item: &folderRef}, {Action: "hide", Item: &hiddenRef}} {
		if _, err := request(editor.id, "browse-edit", edit); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	host, err = openStore(host.dir)
	if err != nil {
		t.Fatal(err)
	}
	pairStores(t, host, reader, true)
	got, err := request(reader.id, "list", listRequest{fileRef: parentRef})
	if err != nil {
		t.Fatal(err)
	}
	page := got.(listing)
	if page.Browser == nil || page.Browser.CanManage || filepath.Base(page.Browser.Home) != filepath.Base(folder) || len(page.Entries) != 0 {
		t.Fatalf("unexpected default layout for the new peer: %+v", page)
	}
	got, err = request(reader.id, "list", listRequest{fileRef: parentRef, ShowHidden: true})
	if err != nil {
		t.Fatal(err)
	}
	entries := got.(listing).Entries
	if len(entries) != 2 || !entries[0].Folder || !entries[0].Hidden || !entries[1].Hidden {
		t.Fatalf("Show hidden did not reveal both paths: %+v", entries)
	}
	if _, err := request(reader.id, "resolve-folder", page.Browser.Home); err != nil {
		t.Fatal("hiding a folder prevented direct navigation", err)
	}
	if err := os.Remove(folder); err != nil {
		t.Fatal(err)
	}
	if _, err := request(reader.id, "resolve-folder", page.Browser.Home); err == nil {
		t.Fatal("an unavailable Home was resolved")
	}
	if _, err := request(reader.id, "browse-edit", browserEdit{Action: "reset-home"}); err == nil {
		t.Fatal("a newly paired reader reset the shared Home")
	}
	if _, err := request(editor.id, "browse-edit", browserEdit{Action: "show", Item: &hiddenRef}); err != nil {
		t.Fatal(err)
	}
	if _, err := request(editor.id, "browse-edit", browserEdit{Action: "reset-home"}); err != nil || host.snapshot().Browser.Home != "" {
		t.Fatalf("could not restore the account Home: %v", err)
	}
	access(`{"read":false,"manageBrowsing":true}`)
	if host.snapshot().Peers[editor.id].ManageBrowsing {
		t.Fatal("Manage browsing survived loss of Full read access")
	}
	if _, err := request(editor.id, "browse-edit", setHome); err == nil {
		t.Fatal("a revoked editor could change Home")
	}
}

func TestBrowseSearchFiltersBeforePagination(t *testing.T) {
	root := t.TempDir()
	for i := 1; i <= pageSize+4; i++ {
		name := fmt.Sprintf("report%d.txt", i)
		if err := os.WriteFile(filepath.Join(root, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	folder := filepath.Join(root, "Z Report folder")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	tree := fileTree{stateDir: t.TempDir()}
	ref := fileReference(t, root)
	file, _, location, err := tree.open(ref)
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(browserPathKey(file, location), "report254.txt")
	_ = file.Close()
	prefs := browserPreferences{HiddenPaths: map[string]bool{key: true}, VisibilityRevision: 1}
	search := func(req listRequest) listing {
		t.Helper()
		result, err := tree.list(t.Context(), req, prefs)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	req := listRequest{fileRef: ref, Query: "REPORT252", Sort: "name"}
	if page := search(req); len(page.Entries) != 1 || page.Entries[0].Name != "report252.txt" {
		t.Fatalf("missing a match beyond the first page: %+v", page.Entries)
	}
	req.Query = "REPORT254"
	if page := search(req); len(page.Entries) != 0 {
		t.Fatal("normal search revealed a hidden result")
	}
	req.ShowHidden = true
	if page := search(req); len(page.Entries) != 1 || !page.Entries[0].Hidden {
		t.Fatalf("search did not flag the revealed result: %+v", page.Entries)
	}
	req.Query, req.Descending = "report", true
	first := search(req)
	if len(first.Entries) != pageSize || !first.Entries[0].Folder || first.Entries[1].Name != "report254.txt" {
		t.Fatalf("search did not keep folders first and sort descending: %+v", first.Entries[:min(2, len(first.Entries))])
	}
	req.After = first.Next
	if next := search(req); len(next.Entries) != 5 || next.Entries[len(next.Entries)-1].Name != "report1.txt" {
		t.Fatalf("unexpected second search page: %+v", next.Entries)
	}
	prefs.VisibilityRevision++
	if _, err := tree.list(t.Context(), req, prefs); err == nil {
		t.Fatal("a stale cursor survived a visibility change")
	}
}

func TestBrowseVolumeVisibilityCanReturnToAutomatic(t *testing.T) {
	host, editor := testStore(t), testStore(t)
	pairStores(t, host, editor, true)
	tree := fileTree{stateDir: host.dir}
	ref := fileReference(t, t.TempDir())
	ref.Path = nil
	paths := host.snapshot().Browser.volumeList(localVolumes())
	initial := true
	for _, v := range paths {
		if v.ID == ref.Volume {
			initial = v.visible()
		}
	}
	if err := host.update(func(cfg *settings) error {
		p := cfg.Peers[editor.id]
		p.ManageBrowsing = true
		cfg.Peers[editor.id] = p
		cfg.Browser.Volumes[ref.Volume] = "hide"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	findVolume := func(showHidden bool) *volume {
		t.Helper()
		page, err := tree.list(t.Context(), listRequest{ShowHidden: showHidden}, host.snapshot().Browser)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range page.Volumes {
			if v.ID == ref.Volume {
				return &v
			}
		}
		return nil
	}
	if findVolume(false) != nil {
		t.Fatal("normal browsing showed a volume hidden by the old settings")
	}
	if v := findVolume(true); v == nil || !v.Hidden || v.Visibility != "hide" {
		t.Fatalf("Show hidden lost the existing volume override: %+v", v)
	}
	for _, action := range []string{"show", "auto"} {
		if err := host.editBrowser(t.Context(), editor.id, tree, browserEdit{Action: action, Item: &ref}); err != nil {
			t.Fatal(err)
		}
		if v := findVolume(true); v == nil || v.Visibility != action || v.Hidden != (action == "auto" && !initial) {
			t.Fatalf("unexpected volume after %s: %+v", action, v)
		}
	}
}
