package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

const stageMarker = ".crocgui-owner"

type stageRecord struct {
	Directory string
	Token     string
}

func recordIncoming(work, dir, id string) (string, error) {
	token := randomID()
	if err := os.WriteFile(filepath.Join(dir, stageMarker), []byte(token), 0600); err != nil {
		return "", err
	}
	record := filepath.Join(work, "incoming-"+id+".json")
	data, _ := json.Marshal(stageRecord{dir, token})
	f, err := os.OpenFile(record, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(record)
		return "", err
	}
	return record, nil
}

func recoverIncoming(work string) {
	entries, _ := os.ReadDir(work)
	for _, entry := range entries {
		id, ok := strings.CutPrefix(entry.Name(), "incoming-")
		id, suffix := strings.CutSuffix(id, ".json")
		if !ok || !suffix || !validHex(id, 32) || !entry.Type().IsRegular() {
			continue
		}
		record := filepath.Join(work, entry.Name())
		data, err := os.ReadFile(record)
		var stage stageRecord
		if err != nil || json.Unmarshal(data, &stage) != nil || !filepath.IsAbs(stage.Directory) ||
			!strings.HasPrefix(filepath.Base(stage.Directory), incomingPrefix) || !validHex(stage.Token, 32) {
			continue
		}
		info, err := os.Lstat(stage.Directory)
		if os.IsNotExist(err) {
			_ = os.Remove(record)
			continue
		}
		if err != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			continue
		}
		marker, err := os.ReadFile(filepath.Join(stage.Directory, stageMarker))
		if err == nil && string(marker) == stage.Token && os.RemoveAll(stage.Directory) == nil {
			_ = os.Remove(record)
		}
	}
}
