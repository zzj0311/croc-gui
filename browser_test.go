package main

import (
	"cmp"
	"encoding/json"
	"fmt"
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
				first, err := tree.list(t.Context(), req)
				if err != nil || len(first.Entries) != pageSize || first.Next == "" {
					t.Fatalf("first page has %d entries and cursor %t: %v", len(first.Entries), first.Next != "", err)
				}
				req.After = first.Next
				second, err := tree.list(t.Context(), req)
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
				if _, err := tree.list(t.Context(), req); err == nil {
					t.Fatal("accepted a cursor from a different sort order")
				}
			})
		}
	}
	legacy, err := tree.list(t.Context(), listRequest{fileRef: ref})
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
	order, _, err := browseOrder(listRequest{Sort: "name"})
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
