//go:build crocworker

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync/atomic"

	"github.com/schollz/croc/v11/src/croc"
	"github.com/schollz/croc/v11/src/models"
)

func runSourceWorker(ctx context.Context) int {
	var req sourceRequest
	if err := json.NewDecoder(io.LimitReader(os.Stdin, 64<<20)).Decode(&req); err != nil || !req.valid() {
		return 1
	}
	secret := os.Getenv("CROC_SECRET")
	if !validCode(secret) {
		return 1
	}
	password := os.Getenv("CROC_PASS")
	if password == "" {
		password = models.DEFAULT_PASSPHRASE
	}
	tree := fileTree{req.State}
	var changed atomic.Bool
	open := func(index int) (*os.File, error) {
		if index < 0 || index >= len(req.Plan.Files) {
			return nil, errors.New("unknown source file")
		}
		file, err := tree.reopenSource(ctx, req.Plan.Files[index])
		if errors.Is(err, errSourceChanged) {
			changed.Store(true)
		}
		return file, err
	}
	ops := croc.Options{
		IsSender: true, SharedSecret: secret, Curve: "p256", HashAlgorithm: "highway",
		NoPrompt: true, IgnoreStdin: true, DisableClipboard: true, NoUpdateCheck: true,
		NoCompress: true, RelayPassword: password, OpenSource: open,
		SkipLocalDiscovery: true,
	}
	if req.Route == directRoute {
		ops.OnlyLocal = true
		ops.RelayPorts = senderPorts(req.Port)
		ops.Transport = croc.TransportAuto
	} else {
		ops.RelayAddress = req.Relay
		ops.DisableLocal = true
		ops.Transport = croc.TransportRelay
		if req.NativeP2P {
			ops.Transport = croc.TransportAuto
		}
	}
	c, err := croc.NewCtx(ctx, ops)
	if err != nil {
		return 1
	}
	files := make([]croc.FileInfo, len(req.Plan.Files))
	for i, file := range req.Plan.Files {
		files[i] = croc.FileInfo{Name: file.Name, FolderRemote: file.Folder,
			Size: file.Size, ModTime: file.Modified, Mode: file.Mode}
	}
	empty := make([]croc.FileInfo, len(req.Plan.Empty))
	for i, folder := range req.Plan.Empty {
		empty[i] = croc.FileInfo{FolderRemote: folder, Mode: os.ModeDir}
	}
	if err := c.Send(files, empty, req.Plan.Folders); err != nil {
		if changed.Load() {
			return sourceChangedExitCode
		}
		return 1
	}
	return 0
}
