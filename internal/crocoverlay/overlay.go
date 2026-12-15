package crocoverlay

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type edit struct{ old, next string }

//go:embed progress.go.txt
var progressSource string

// Write produces an overlay for the pinned croc v11.6.8 module.
func Write(module, dir string) (string, error) {
	changes := map[string][]edit{
		"croc.go": {
			{"type Options struct {", "type Options struct {\n\tOpenSource func(int) (*os.File, error) `json:\"-\"`\n\tSkipLocalDiscovery bool `json:\"-\"`"},
			{"\t\t// broadcast on ipv4\n\t\tgo c.broadcastOnLocalNetwork(false)\n\t\t// broadcast on ipv6\n\t\tgo c.broadcastOnLocalNetwork(true)", `		if !c.Options.SkipLocalDiscovery && os.Getenv("CROC_GUI_SKIP_DISCOVERY") != "1" {
			go c.broadcastOnLocalNetwork(false)
			go c.broadcastOnLocalNetwork(true)
		}`},
			{"type Client struct {", "type Client struct {\n\tguiProgress *guiTransferProgress\n\tguiResumeVerified bool"},
			{"func (c *Client) Send(filesInfo []FileInfo, emptyFoldersToTransfer []FileInfo, totalNumberFolders int) (err error) {\n\tdefer func() { err = c.redactError(err) }()", `
func (c *Client) Send(filesInfo []FileInfo, emptyFoldersToTransfer []FileInfo, totalNumberFolders int) (err error) {
	defer func() { err = c.redactError(err) }()
	defer c.guiReportTransportError(&err)`},
			{"func (c *Client) Receive() (err error) {\n\tdefer func() { err = c.redactError(err) }()", `
func (c *Client) Receive() (err error) {
	defer func() { err = c.redactError(err) }()
	defer c.guiReportTransportError(&err)`},
			{"\tc = new(Client)", `	c = new(Client)
	if os.Getenv("CROC_GUI_PROGRESS") == "1" {
		c.guiProgress = new(guiTransferProgress)
	}`},
			{"\tc.Options.RoomName = c.nextReconnectRoom", `	if c.guiProgress != nil {
		c.guiProgress.reconnect = true
	}
	c.Options.RoomName = c.nextReconnectRoom`},
			{"func (c *Client) canRetryTransfer(err error, attempt int) bool {", `func (c *Client) canRetryTransfer(err error, attempt int) bool {
	if os.Getenv("CROC_GUI_MANAGE_RECONNECT") == "1" {
		return false
	}`},
			{"\tif byteToDo > 0 {", `	if c.guiProgress != nil {
		c.guiProgress.begin(c.FilesToTransfer, c.FilesToTransferCurrentNum, byteToDo)
	}
	if byteToDo > 0 {`},
			{"func (c *Client) recipientGetFileReady(finished bool) (err error) {\n\tif finished {", `func (c *Client) recipientGetFileReady(finished bool) (err error) {
	if finished {
		if err := c.guiVerifyResume(); err != nil {
			_ = message.Send(c.connection(0), c.Key, message.Message{Type: message.TypeError, Message: "saved bytes did not match the source"})
			return err
		}`},
			{"\tif err == nil {\n\t\tif c.numberOfTransferredFiles+len(c.EmptyFoldersToTransfer) == 0 {", `	if err == nil {
		if err = c.guiVerifyResume(); err != nil {
			return err
		}
		if c.guiResumeVerified {
			if c.guiProgress != nil {
				c.guiProgress.verified(c.FilesToTransfer)
			}
			fmt.Fprintln(os.Stdout, "\nCROCGUI_RESUME_VERIFIED")
		}
		if c.numberOfTransferredFiles+len(c.EmptyFoldersToTransfer) == 0 {`},
			{"\tvar decompressedBuffer []byte\n\tfor {", "\tvar decompressedBuffer []byte\n\tvar guiPathReported bool\n\tfor {"},
			{"\t\tc.TotalSent += int64(len(data[8:]))", `		if p := c.guiProgress; p != nil {
			if !guiPathReported {
				guiPathReported = true
				if c.selectedDataTransport.Load() != selectedTransportTailcat {
					p.transport("tcp")
					p.observe(dataConn.Connection())
				}
			}
			p.advance(nil, int64(len(data[8:])))
		}
		c.TotalSent += int64(len(data[8:]))`},
			{"\tvar compressedBuffer []byte\n\tfor {", "\tvar compressedBuffer []byte\n\tvar guiPathReported bool\n\tfor {"},
			{"\t\t\tif queue.progress != nil {", `			if !guiPathReported && c.guiProgress != nil {
				guiPathReported = true
				if c.selectedDataTransport.Load() != selectedTransportTailcat {
					c.guiProgress.transport("tcp")
					c.guiProgress.observe(dataConn.Connection())
				}
			}
			if queue.progress != nil {`},
			{"\tcase message.TypeFinished:\n\t\terr = message.Send", `	case message.TypeFinished:
		if c.Options.IsSender && c.Options.OpenSource != nil {
			for index := range c.FilesToTransfer {
				if err := c.validateSourceUnchanged(index); err != nil {
					_ = message.Send(c.connection(0), c.Key, message.Message{Type: message.TypeError, Message: "source changed during transfer"})
					return true, err
				}
			}
		}
		err = message.Send`},
			{"\t\tc.fread, err = os.Open(pathToFile)", `		if c.Options.OpenSource != nil {
			c.fread, err = c.Options.OpenSource(c.FilesToTransferCurrentNum)
		} else {
			c.fread, err = os.Open(pathToFile)
		}`},
		},
		"tailcat_negotiation.go": {
			{"\tif localTailcat && c.tailcat.peerCapable {", `	if localTailcat && c.tailcat.peerCapable {
		if c.guiProgress != nil {
			c.guiProgress.transport("negotiating")
		}`},
			{"func (c *Client) tailcatError(stage string, err error, tokenValue string) error {", `func (c *Client) tailcatError(stage string, err error, tokenValue string) error {
	if c.guiProgress != nil {
		switch stage {
		case "listener setup":
			c.guiProgress.transport("p2p-listener-failed")
		case "peer connection", "peer readiness":
			c.guiProgress.transport("p2p-peer-failed")
		default:
			c.guiProgress.transport("p2p-setup-failed")
		}
	}`},
			{"func (c *Client) tailcatPathEvent(status string) {", `func (c *Client) tailcatPathEvent(status string) {
	if p := c.guiProgress; p != nil {
		switch status {
		case "path=direct":
			p.transport("p2p")
		case "path=derp":
			p.transport("derp")
		case "path=connecting":
			p.transport("negotiating")
		}
	}`},
		},
		"staged_transport.go": {
			{"\t\"fmt\"\n", "\t\"fmt\"\n\t\"os\"\n"},
			{"\treturn stagedRelayDelay\n", `	if os.Getenv("CROC_GUI_PREFER_P2P") == "1" {
		return 15 * time.Second
	}
	return stagedRelayDelay
`},
			{"\treturn stagedSelectionTimeout\n", `	if os.Getenv("CROC_GUI_PREFER_P2P") == "1" {
		return 22 * time.Second
	}
	return stagedSelectionTimeout
`},
		},
		"chunk_queue.go": {
			{"\tc.startSenderUnit(attempt, file, c.FilesToTransfer[c.FilesToTransferCurrentNum].Size,\n\t\tc.currentFileUsesCompression(), c.CurrentFileChunkRanges, nil)", `	var progress func(int64, int)
	if p := c.guiProgress; p != nil {
		unit := p.unit
		progress = func(_ int64, n int) {
			p.advance(unit, int64(n))
			c.addProgress(int64(n))
		}
	}
	c.startSenderUnit(attempt, file, c.FilesToTransfer[c.FilesToTransferCurrentNum].Size,
		c.currentFileUsesCompression(), c.CurrentFileChunkRanges, progress)`},
		},
		"file_preparation.go": {
			{"\t\"github.com/schollz/croc/v11/src/message\"", "\t\"github.com/schollz/croc/v11/src/message\"\n\t\"github.com/schollz/croc/v11/src/utils\""},
			{"\tfullPath := sourceFilePath(fileInfo)", `	if c.Options.OpenSource != nil {
		file, err := c.Options.OpenSource(index)
		if err != nil { return err }
		defer file.Close()
		before, err := file.Stat()
		if err != nil { return err }
		hash, err := utils.HashOpenFileCtx(c.clientContext(), file, algorithm, fileInfo.Size > 1e7)
		if err != nil { return err }
		after, err := file.Stat()
		if err != nil { return err }
		if !sourceInfoMatches(fileInfo, before, after) {
			return fmt.Errorf("source changed while preparing %q", fileInfo.Name)
		}
		c.FilesToTransfer[index].Hash = hash
		c.FilesToTransfer[index].Prepared = true
		c.sourceSnapshots[index] = after
		return nil
	}
	fullPath := sourceFilePath(fileInfo)`},
			{"\tcurrent, err := os.Lstat(sourceFilePath(c.FilesToTransfer[index]))", `	var current os.FileInfo
	var err error
	if c.Options.OpenSource != nil {
		var file *os.File
		file, err = c.Options.OpenSource(index)
		if err != nil { return err }
		defer file.Close()
		current, err = file.Stat()
	} else {
		current, err = os.Lstat(sourceFilePath(c.FilesToTransfer[index]))
	}`},
		},
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	replacements := make(map[string]string, len(changes))
	for name, edits := range changes {
		original := filepath.Join(module, "src", "croc", name)
		data, err := os.ReadFile(original)
		if err != nil {
			return "", err
		}
		code := string(data)
		for _, edit := range edits {
			if strings.Count(code, edit.old) != 1 {
				return "", fmt.Errorf("unexpected croc source in %s", name)
			}
			code = strings.Replace(code, edit.old, edit.next, 1)
		}
		replacement := filepath.Join(dir, name)
		if err := os.WriteFile(replacement, []byte(code), 0600); err != nil {
			return "", err
		}
		replacements[original] = replacement
	}
	progress := filepath.Join(dir, "crocgui_progress.go")
	if err := os.WriteFile(progress, []byte(progressSource), 0600); err != nil {
		return "", err
	}
	replacements[filepath.Join(module, "src", "croc", "crocgui_progress.go")] = progress
	data, err := json.Marshal(struct{ Replace map[string]string }{replacements})
	if err != nil {
		return "", err
	}
	filename := filepath.Join(dir, "overlay.json")
	return filename, os.WriteFile(filename, data, 0600)
}
