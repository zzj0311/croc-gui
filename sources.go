package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

var errSourceChanged = errors.New("a selected file changed or was replaced; select it again")

type sourceIdentity struct {
	Volume uint64
	File   uint64
}

type sourceFile struct {
	Ref      fileRef
	Name     string
	Folder   string
	Size     int64
	Modified time.Time
	Mode     os.FileMode
	Identity sourceIdentity
}

type sourcePlan struct {
	Files   []sourceFile
	Empty   []string
	Folders int
	Bytes   int64
}

func (p *sourcePlan) sameSnapshot(other *sourcePlan) bool {
	if p.Bytes != other.Bytes || p.Folders != other.Folders || len(p.Files) != len(other.Files) ||
		len(p.Empty) != len(other.Empty) {
		return false
	}
	files := make(map[string]sourceFile, len(p.Files))
	for _, file := range p.Files {
		files[file.Folder+file.Name] = file
	}
	for _, file := range other.Files {
		expected, ok := files[file.Folder+file.Name]
		if !ok || expected.Identity != file.Identity || expected.Size != file.Size ||
			expected.Mode != file.Mode || !expected.Modified.Equal(file.Modified) ||
			expected.Ref.Volume != file.Ref.Volume || !slices.Equal(expected.Ref.Path, file.Ref.Path) {
			return false
		}
	}
	a, b := slices.Clone(p.Empty), slices.Clone(other.Empty)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func (tree fileTree) localRefs(paths []string) ([]fileRef, error) {
	if len(paths) == 0 || len(paths) > 256 {
		return nil, errors.New("select between 1 and 256 files or folders")
	}
	volumes := localVolumes()
	refs := make([]fileRef, 0, len(paths))
	for _, name := range paths {
		if !filepath.IsAbs(name) {
			return nil, errors.New("choose files from a local volume")
		}
		name = nativeSourcePath(filepath.Clean(name))
		var ref fileRef
		longest := 0
		for _, v := range volumes {
			rel, err := filepath.Rel(v.Path, name)
			if err == nil && rel != "." && filepath.IsLocal(rel) && len(v.Path) > longest {
				ref = fileRef{Volume: v.ID, Path: strings.Split(filepath.ToSlash(rel), "/")}
				longest = len(v.Path)
			}
		}
		if longest == 0 {
			return nil, errors.New("choose files or folders inside a readable local volume")
		}
		refs = append(refs, ref)
	}
	return refs, validateRefs(refs)
}

func (tree fileTree) plan(ctx context.Context, refs []fileRef) (*sourcePlan, error) {
	if err := validateRefs(refs); err != nil {
		return nil, err
	}
	plan := &sourcePlan{Folders: 1}
	names := make(map[string]bool)
	for _, ref := range refs {
		name := ref.Path[len(ref.Path)-1]
		if !portableComponent(name) {
			return nil, errors.New("selection contains a name that cannot be transferred across platforms")
		}
		file, info, location, err := tree.open(ref)
		if err != nil {
			return nil, err
		}
		target := path.Join("payload", uniqueName(name, names))
		err = tree.planEntry(ctx, plan, ref, file, info, location, target)
		_ = file.Close()
		if err != nil {
			return nil, err
		}
	}
	return plan, nil
}

func (tree fileTree) planEntry(ctx context.Context, plan *sourcePlan, ref fileRef, file *os.File, info os.FileInfo, source, dest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ref.Path) > 128 || len(plan.Files)+plan.Folders >= maxTreeEntries {
		return errors.New("selection contains too many nested entries")
	}
	if !info.IsDir() {
		identity, err := sourceFileIdentity(file, info)
		if err != nil {
			return err
		}
		if info.Size() < 0 || info.Size() > math.MaxInt64-plan.Bytes {
			return errors.New("selected files are too large")
		}
		plan.Bytes += info.Size()
		plan.Files = append(plan.Files, sourceFile{
			Ref: ref, Name: path.Base(dest), Folder: path.Dir(dest) + "/",
			Size: info.Size(), Modified: info.ModTime(), Mode: info.Mode(), Identity: identity,
		})
		return nil
	}
	plan.Folders++
	taken := make(map[string]bool)
	for {
		entries, readErr := file.ReadDir(256)
		for _, item := range entries {
			name := item.Name()
			if !localComponent(name) || protectedName(name) || item.Type()&os.ModeSymlink != 0 {
				continue
			}
			childPath := filepath.Join(source, name)
			child, childInfo, err := tree.openChild(file, name, childPath, info)
			if errors.Is(err, excludedFile) {
				continue
			}
			if err != nil {
				return fmt.Errorf("unable to read %q in the selected folder", name)
			}
			key := portableKey(name)
			if !portableComponent(name) || taken[key] {
				_ = child.Close()
				return errors.New("folder contains names that conflict on the receiving platform")
			}
			taken[key] = true
			childRef := fileRef{Volume: ref.Volume, Path: append(append([]string(nil), ref.Path...), name)}
			err = tree.planEntry(ctx, plan, childRef, child, childInfo, childPath, path.Join(dest, name))
			_ = child.Close()
			if err != nil {
				return err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return errors.New("unable to read selected folder")
		}
	}
	if len(taken) == 0 {
		plan.Empty = append(plan.Empty, dest+"/")
	}
	return nil
}

func (tree fileTree) reopenSource(ctx context.Context, expected sourceFile) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, info, _, err := tree.open(expected.Ref)
	if err != nil {
		return nil, errSourceChanged
	}
	identity, err := sourceFileIdentity(file, info)
	if err != nil || identity != expected.Identity || !info.Mode().IsRegular() ||
		info.Size() != expected.Size || info.Mode() != expected.Mode || !info.ModTime().Equal(expected.Modified) {
		_ = file.Close()
		return nil, errSourceChanged
	}
	return openSourceData(file, info)
}
