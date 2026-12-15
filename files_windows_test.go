package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsCloudReparseTags(t *testing.T) {
	for tag := uint32(0x9000001a); tag <= 0x9000f01a; tag += 0x1000 {
		if !cloudReparseTag(tag) {
			t.Errorf("Windows Cloud Files tag %#x was excluded", tag)
		}
	}
	for _, tag := range []uint32{0, 0xa0000003, 0xa000000c, 0x80000021, 0x90000027} {
		if cloudReparseTag(tag) {
			t.Errorf("unrelated reparse tag %#x was allowed", tag)
		}
	}
}

func TestWindowsCloudPlaceholder(t *testing.T) {
	root := os.Getenv("CROCGUI_TEST_CLOUD_DIR")
	if root == "" {
		t.Skip("set CROCGUI_TEST_CLOUD_DIR to a temporary Windows Cloud Files fixture")
	}
	tree := fileTree{stateDir: t.TempDir()}
	ref := fileReference(t, root)
	listing, err := tree.list(t.Context(), listRequest{fileRef: ref}, browserPreferences{})
	if err != nil {
		t.Fatal("could not browse the Windows Cloud Files folder", err)
	}
	for _, item := range listing.Entries {
		if item.Folder && item.Name == "cloud-fixture" {
			ref = fileReference(t, filepath.Join(root, item.Name))
			plan, err := tree.plan(t.Context(), []fileRef{ref})
			if err != nil || len(plan.Files) != 1 {
				t.Fatal("could not plan the placeholder transfer", err)
			}
			file, err := tree.reopenSource(t.Context(), plan.Files[0])
			if err != nil {
				t.Fatal("could not open the placeholder payload", err)
			}
			defer file.Close()
			body, err := io.ReadAll(file)
			if err != nil || string(body) != "cloud fixture payload" {
				t.Fatal("placeholder payload did not match", err)
			}
			return
		}
	}
	t.Fatal("the cloud placeholder folder was absent from the listing")
}
