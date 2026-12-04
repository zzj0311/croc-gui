package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPlanLargeSourceInPlace(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "large.bin")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := makeSparse(f); err != nil {
		t.Skip("sparse files are unavailable on this test volume")
	}
	const size = int64(500) << 30
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	tree := fileTree{stateDir: filepath.Join(root, "private")}
	refs, err := tree.localRefs([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := tree.plan(t.Context(), refs)
	if err != nil || plan.Bytes != size || len(plan.Files) != 1 {
		t.Fatal("failed to plan a 500 GiB file without a copy", err)
	}
	opened, err := tree.reopenSource(t.Context(), plan.Files[0])
	if err != nil {
		t.Fatal(err)
	}
	if n, err := opened.ReadAt(make([]byte, 1), size-1); n != 1 || err != nil {
		t.Fatal("could not read the original large file", err)
	}
	_ = opened.Close()
	if err := f.Truncate(1); err != nil {
		t.Fatal(err)
	}
	if changed, err := tree.reopenSource(t.Context(), plan.Files[0]); !errors.Is(err, errSourceChanged) {
		if changed != nil {
			_ = changed.Close()
		}
		t.Fatal("a changed source is still eligible", err)
	}
}
