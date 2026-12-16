package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestWindowsStateDirectoryFollowsLocalJunction(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "Moved app data")
	if err := makePrivateDir(target); err != nil {
		t.Fatal(err)
	}
	existing, err := openStore(target)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "Croc GUI")
	command := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", alias, target)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("create a local app-data junction: %v, %s", err, out)
	}
	defer os.Remove(alias)
	resolved, err := resolveStatePath(alias)
	if err != nil || !updateDirectory(resolved) {
		t.Fatalf("resolve app-data junction: %q (%v)", resolved, err)
	}
	original, originalErr := os.Stat(target)
	physical, physicalErr := os.Stat(resolved)
	if originalErr != nil || physicalErr != nil || !os.SameFile(original, physical) {
		t.Fatalf("resolved a different app-data directory: %q (%v, %v)", resolved, originalErr, physicalErr)
	}
	if err := makePrivateDir(resolved); err != nil {
		t.Fatal(err)
	}
	loaded, err := openStore(resolved)
	if err != nil || loaded.id != existing.id {
		t.Fatalf("opened a different pairing identity: %v", err)
	}
	tree := fileTree{stateDir: resolved}
	settings := filepath.Join(resolved, "settings.json")
	info, err := os.Stat(settings)
	if err != nil || tree.allowed(settings, info) {
		t.Fatal("the moved settings became browseable")
	}
}
