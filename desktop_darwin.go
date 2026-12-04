package main

import (
	"bytes"
	"encoding/xml"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func setAutoStart(enabled bool) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	var name bytes.Buffer
	_ = xml.EscapeText(&name, []byte(exe))
	data := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>Label</key><string>local.crocgui.app</string>
<key>ProgramArguments</key><array><string>` + name.String() + `</string><string>--background</string></array>
<key>RunAtLoad</key><true/>
</dict></plist>`
	return writeAutoStart(filepath.Join(home, "Library", "LaunchAgents", "local.crocgui.app.plist"), enabled, []byte(data))
}

func publishPayload(from, to string) error {
	return unix.RenamexNp(from, to, unix.RENAME_EXCL)
}
