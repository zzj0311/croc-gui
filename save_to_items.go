package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type placementItem struct {
	Name, Stamp string
	Identity    sourceIdentity
}

type placementFlatCommit struct {
	From, To     string
	FromID, ToID sourceIdentity
	Items        []placementItem
	Move         bool
	Remove       *placementOriginal
}

func readPlacementItems(ctx context.Context, folder string) ([]placementItem, error) {
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil, err
	}
	items := make([]placementItem, 0, len(entries))
	for _, entry := range entries {
		if !localComponent(entry.Name()) || protectedName(entry.Name()) {
			return nil, errors.New("the transfer contains an unsupported item name")
		}
		path := filepath.Join(folder, entry.Name())
		stamp, err := placementStamp(ctx, path)
		if err != nil {
			return nil, err
		}
		id, err := placementIdentity(path)
		if err != nil {
			return nil, err
		}
		items = append(items, placementItem{Name: entry.Name(), Stamp: stamp, Identity: id})
	}
	if len(items) == 0 {
		return nil, errors.New("the transfer has no files or folders to save")
	}
	return items, nil
}

func matchingPlacementItem(path string, item placementItem) bool {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return false
	}
	id, err := placementIdentity(path)
	return err == nil && id == item.Identity
}

func checkPlacementItems(ctx context.Context, folder string, items []placementItem) error {
	for _, item := range items {
		path := filepath.Join(folder, item.Name)
		if !localComponent(item.Name) || !matchingPlacementItem(path, item) {
			return errors.New("an original transfer item was removed or replaced")
		}
		stamp, err := placementStamp(ctx, path)
		if err != nil || stamp != item.Stamp {
			return errors.New("an original transfer item has changed")
		}
	}
	return nil
}

func (m *jobs) commitFlatPlacementLocked(key string, p *filePlacement, from, to string, items []placementItem, move bool, remove *placementOriginal) error {
	fromID, err := placementIdentity(from)
	if err != nil {
		return err
	}
	toID, err := placementIdentity(to)
	if err != nil {
		return err
	}
	for _, item := range items {
		if _, err := os.Lstat(filepath.Join(to, item.Name)); err == nil {
			return fmt.Errorf("%q already exists in the destination. Choose another folder", item.Name)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	commit := &placementFlatCommit{From: from, To: to, FromID: fromID, ToID: toID, Items: items, Move: move, Remove: remove}
	p.FlatCommit = commit
	if err := m.persistPlacement(key, p); err != nil {
		p.FlatCommit = nil
		return err
	}
	for i, item := range items {
		if err := publishPayload(filepath.Join(from, item.Name), filepath.Join(to, item.Name)); err != nil {
			if rollbackErr := rollbackFlatPlacement(commit, items[:i]); rollbackErr != nil {
				return errors.Join(err, rollbackErr)
			}
			if i != 0 {
				refreshRolledBackStamp(p, commit)
			}
			p.FlatCommit = nil
			_ = m.persistPlacement(key, p)
			return err
		}
	}
	return m.finishFlatPlacementLocked(key, p)
}

func (m *jobs) finishFlatPlacementLocked(key string, p *filePlacement) error {
	commit := p.FlatCommit
	p.Current, p.CurrentID, p.Stamp = commit.To, commit.ToID, ""
	p.Path, p.State, p.Error = commit.To, "saved", ""
	p.Wrapped = false
	p.Moved, p.Items, p.Remove = p.Moved || commit.Move, commit.Items, commit.Remove
	p.FlatCommit = nil
	if err := m.persistPlacement(key, p); err != nil {
		p.FlatCommit = commit
		return err
	}
	if j := m.items[p.Job]; j != nil {
		j.Destination = p.Path
		_ = m.persistJobLocked(j)
	}
	return nil
}

func rollbackFlatPlacement(commit *placementFlatCommit, moved []placementItem) error {
	if len(moved) == 0 {
		return nil
	}
	from, fromErr := placementIdentity(commit.From)
	to, toErr := placementIdentity(commit.To)
	if fromErr != nil || toErr != nil || from != commit.FromID || to != commit.ToID {
		return errors.New("an interrupted save folder changed before recovery")
	}
	for i := len(moved) - 1; i >= 0; i-- {
		item := moved[i]
		itemPath := filepath.Join(commit.To, item.Name)
		if !localComponent(item.Name) || !matchingPlacementItem(itemPath, item) {
			return errors.New("a saved item was replaced before recovery")
		}
		if err := publishPayload(itemPath, filepath.Join(commit.From, item.Name)); err != nil {
			return err
		}
	}
	return nil
}

func (m *jobs) restoreFlatPlacementLocked(key string, p *filePlacement) {
	commit := p.FlatCommit
	targetID, err := placementIdentity(commit.To)
	if err != nil || targetID != commit.ToID || len(commit.Items) == 0 {
		p.State, p.Error = "save-failed", "The destination changed before the interrupted save could be recovered."
		return
	}
	var moved []placementItem
	for _, item := range commit.Items {
		if !localComponent(item.Name) {
			return
		}
		if matchingPlacementItem(filepath.Join(commit.To, item.Name), item) {
			moved = append(moved, item)
		} else if !matchingPlacementItem(filepath.Join(commit.From, item.Name), item) {
			p.State, p.Error = "save-failed", "An item could not be found while recovering the interrupted save."
			return
		}
	}
	if len(moved) == len(commit.Items) {
		_ = m.finishFlatPlacementLocked(key, p)
		return
	}
	if err := rollbackFlatPlacement(commit, moved); err != nil {
		p.State, p.Error = "save-failed", err.Error()
		return
	}
	if len(moved) != 0 {
		refreshRolledBackStamp(p, commit)
	}
	p.FlatCommit = nil
	p.State, p.Error = "save-failed", "The save was interrupted. Choose Save to… to retry it."
	_ = m.persistPlacement(key, p)
}

func refreshRolledBackStamp(p *filePlacement, commit *placementFlatCommit) {
	if p.Current != commit.From || len(p.Items) != 0 {
		return
	}
	names, err := os.ReadDir(commit.From)
	if err != nil || len(names) != len(commit.Items) || checkPlacementItems(context.Background(), commit.From, commit.Items) != nil {
		return
	}
	if stamp, err := placementStamp(context.Background(), commit.From); err == nil {
		p.Stamp = stamp
	}
}

func removePlacedOriginal(ctx context.Context, remove *placementOriginal) error {
	if remove.Empty {
		return os.Remove(remove.Path)
	}
	if len(remove.Items) != 0 {
		for _, item := range remove.Items {
			if !localComponent(item.Name) {
				return errors.New("invalid original transfer item")
			}
			path := filepath.Join(remove.Path, item.Name)
			if _, err := os.Lstat(path); os.IsNotExist(err) {
				continue
			}
			if err := checkPlacementItems(ctx, remove.Path, []placementItem{item}); err != nil {
				return err
			}
			if err := os.RemoveAll(path); err != nil {
				return err
			}
		}
		return nil
	}
	stamp, err := placementStamp(ctx, remove.Path)
	if err != nil || stamp != remove.Stamp {
		return errors.New("the original transfer folder has changed")
	}
	return os.RemoveAll(remove.Path)
}
