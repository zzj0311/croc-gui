package main

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func TestUpdateOnlyAcceptsNewerStableVersions(t *testing.T) {
	for _, tc := range []struct {
		old, next string
		want      bool
	}{
		{"v0.2.0", "v0.10.0", true},
		{"v2.0.0", "v1.10.99", false},
		{"v0.2.0", "v0.2.0", false},
		{"v0.2.0", "v0.3.0-rc.1", false},
	} {
		if newerRelease(tc.old, tc.next) != tc.want {
			t.Fatalf("unexpected update decision for %s to %s", tc.old, tc.next)
		}
	}
}

func TestUpdateRejectsEscapingArchivePath(t *testing.T) {
	dir := t.TempDir()
	filename := filepath.Join(dir, "release.zip")
	out, err := os.Create(filename)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(out)
	entry, err := z.Create(packageLabel() + "/../../escape")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = entry.Write([]byte("not an application file"))
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	_ = out.Close()
	if err := unpackUpdate(filename, dir); err == nil {
		t.Fatal("accepted an escaping archive path")
	}
}

func TestInstallRollsBackWhenReplacementIsMissing(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, ".crocgui-update-fixture")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{"app": "original app", "croc": "original croc", "new": "updated app"}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	moves := []updateMove{
		{filepath.Join(dir, "new"), filepath.Join(dir, "app")},
		{filepath.Join(dir, "missing"), filepath.Join(dir, "croc")},
	}
	if err := replaceInstall(stage, moves); err == nil {
		t.Fatal("expected replacement to fail")
	}
	for name, want := range files {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(data) != want {
			t.Fatalf("%s was not restored: %q, %v", name, data, err)
		}
	}
}
