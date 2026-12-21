package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func isCrossDeviceMove(err error) bool { return errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) }

func resolveStatePath(path string) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windowsReadSharing, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if errors.Is(err, os.ErrNotExist) {
		parent := filepath.Dir(path)
		if parent != path {
			resolved, err := resolveStatePath(parent)
			if err != nil {
				return "", err
			}
			return filepath.Join(resolved, filepath.Base(path)), nil
		}
	}
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	resolved, ok := windowsHandlePath(handle)
	if !ok {
		return "", errors.New("could not resolve the app data directory")
	}
	resolved = strings.TrimPrefix(resolved, `\\?\`)
	drive := filepath.VolumeName(resolved)
	if len(drive) != 2 || drive[1] != ':' {
		return "", errors.New("the app data directory must be on a local drive")
	}
	name, err = windows.UTF16PtrFromString(drive + string(filepath.Separator))
	if err != nil {
		return "", err
	}
	switch windows.GetDriveType(name) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_RAMDISK:
		return resolved, nil
	default:
		return "", errors.New("the app data directory must be on a local drive")
	}
}

func showStartupError(err error) {
	if errors.Is(err, alreadyRunning) {
		return
	}
	title, _ := windows.UTF16PtrFromString("Croc GUI could not start")
	message, convertErr := windows.UTF16PtrFromString(err.Error())
	if convertErr == nil {
		dialog := windows.NewLazySystemDLL("user32.dll").NewProc("MessageBoxW")
		_, _, _ = dialog.Call(0, uintptr(unsafe.Pointer(message)), uintptr(unsafe.Pointer(title)), 0x00010010)
	}
}

func lockInstance(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	err = windows.LockFileEx(windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if err != nil {
		_ = file.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, alreadyRunning
		}
		return nil, err
	}
	return file, nil
}

func openDesktop(target string) error {
	verb, _ := windows.UTF16PtrFromString("open")
	value, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, verb, value, nil, nil, windows.SW_SHOWNORMAL)
}

func setAutoStart(enabled bool) error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Run`, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	if !enabled {
		err := key.DeleteValue("CrocGUI")
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return key.SetStringValue("CrocGUI", `"`+exe+`" --background`)
}

func publishPayload(source, destination string) error {
	from, err := windows.UTF16PtrFromString(source)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(destination)
	if err != nil {
		return err
	}
	return windows.MoveFile(from, to)
}
