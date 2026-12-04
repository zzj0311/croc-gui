package main

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func setAutoStart(enabled bool) error {
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	grave := string(rune(96))
	escape := strings.NewReplacer(`\`, `\\\\`, `"`, `\\"`, grave, `\\`+grave, "$", `\\$`, "%", "%%")
	data := "[Desktop Entry]\nType=Application\nName=Croc GUI\nExec=\"" + escape.Replace(exe) + "\" --background\nTerminal=false\n"
	return writeAutoStart(filepath.Join(dir, "autostart", "crocgui.desktop"), enabled, []byte(data))
}

func publishPayload(from, to string) error {
	return unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE)
}
