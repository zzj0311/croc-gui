package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var reopenWindowsFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")

const windowsReadSharing = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

func cloudReparseTag(tag uint32) bool {
	// IO_REPARSE_TAG_CLOUD and its fifteen Cloud Files variants.
	return tag&^0x0000f000 == 0x9000001a
}

func windowsCloudFile(handle windows.Handle) bool {
	var info struct{ Attributes, Tag uint32 }
	err := windows.GetFileInformationByHandleEx(handle, windows.FileAttributeTagInfo,
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	return err == nil && info.Attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 && cloudReparseTag(info.Tag)
}

func readableFileStat(file *os.File) (os.FileInfo, error) {
	info, err := file.Stat()
	if err == nil && info.Mode()&os.ModeIrregular != 0 && windowsCloudFile(windows.Handle(file.Fd())) {
		return cloudFileInfo{info}, nil
	}
	return info, err
}

func openSourceData(file *os.File, info os.FileInfo) (*os.File, error) {
	if _, cloud := info.(cloudFileInfo); cloud {
		return reopenCloudFile(file, false)
	}
	return file, nil
}

// Reopen the inspected object by handle so Windows can process its placeholder.
// The original handle stays open while both file identities are checked.
func reopenCloudFile(file *os.File, directory bool) (*os.File, error) {
	defer file.Close()
	flags := uintptr(0)
	if directory {
		flags = windows.FILE_FLAG_BACKUP_SEMANTICS
	}
	handle, _, err := reopenWindowsFile.Call(file.Fd(), windows.GENERIC_READ, windowsReadSharing, flags)
	if handle == 0 || windows.Handle(handle) == windows.InvalidHandle {
		return nil, fmt.Errorf("open Windows cloud file: %w", err)
	}
	reopened := os.NewFile(handle, file.Name())
	originalID, originalErr := sourceFileIdentity(file, nil)
	reopenedID, reopenedErr := sourceFileIdentity(reopened, nil)
	if originalErr != nil || reopenedErr != nil || originalID != reopenedID {
		_ = reopened.Close()
		return nil, errSourceChanged
	}
	return reopened, nil
}

func sourceFileIdentity(file *os.File, _ os.FileInfo) (sourceIdentity, error) {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info)
	return sourceIdentity{
		Volume: uint64(info.VolumeSerialNumber),
		File:   uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow),
	}, err
}

func makePrivateDir(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: sd}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	if err := windows.CreateDirectory(name, &attrs); err == nil {
		return nil
	} else if !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return err
	}
	flags, err := windows.GetFileAttributes(name)
	if err != nil {
		return err
	}
	if flags&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || flags&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("the app data path must be a local directory")
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

func openChild(parent *os.File, name string) (*os.File, error) {
	component, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(parent.Fd()), ObjectName: component,
		Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var handle windows.Handle
	var status windows.IO_STATUS_BLOCK
	if err := windows.NtCreateFile(&handle, windows.FILE_GENERIC_READ, &attrs, &status,
		nil, 0, windowsReadSharing,
		windows.FILE_OPEN, windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0); err != nil {
		if errors.Is(err, windows.STATUS_REPARSE_POINT_ENCOUNTERED) {
			return nil, excludedFile
		}
		return nil, err
	}
	var info windows.ByHandleFileInformation
	fileType, err := windows.GetFileType(handle)
	if err != nil || fileType != windows.FILE_TYPE_DISK || windows.GetFileInformationByHandle(handle, &info) != nil {
		_ = windows.CloseHandle(handle)
		return nil, excludedFile
	}
	cloud := info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
	if cloud && !windowsCloudFile(handle) {
		_ = windows.CloseHandle(handle)
		return nil, excludedFile
	}
	// Reject alternate spellings such as an NTFS short name for an excluded entry.
	if !sameWindowsName(handle, name) {
		_ = windows.CloseHandle(handle)
		return nil, excludedFile
	}
	file := os.NewFile(uintptr(handle), filepath.Join(parent.Name(), name))
	if cloud && info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return reopenCloudFile(file, true)
	}
	return file, nil
}

func sameWindowsName(handle windows.Handle, name string) bool {
	path, ok := windowsHandlePath(handle)
	return ok && strings.EqualFold(filepath.Base(path), name)
}

func windowsHandlePath(handle windows.Handle) (string, bool) {
	buf := make([]uint16, 512)
	n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
	if err == nil && n >= uint32(len(buf)) && n < 65536 {
		buf = make([]uint16, n+1)
		n, err = windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
	}
	if err != nil || n == 0 || n >= uint32(len(buf)) {
		return "", false
	}
	return windows.UTF16ToString(buf[:n]), true
}

// Windows can give the local picker an 8.3 alias. Expand it before the
// handle-based walk, which still rejects junctions and protected names.
func nativeSourcePath(name string) string {
	short, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return name
	}
	long := make([]uint16, 512)
	n, err := windows.GetLongPathName(short, &long[0], uint32(len(long)))
	if err == nil && n >= uint32(len(long)) && n < 32768 {
		long = make([]uint16, n)
		n, err = windows.GetLongPathName(short, &long[0], uint32(len(long)))
	}
	if err != nil || n == 0 || n >= uint32(len(long)) {
		return name
	}
	return windows.UTF16ToString(long[:n])
}

// Child handles cannot traverse junctions or volume mount points.
func sameVolume(_, _ os.FileInfo) bool { return true }

func volumePaths() []string {
	mask, _ := windows.GetLogicalDrives()
	var paths []string
	for i := range 26 {
		if mask&(1<<i) == 0 {
			continue
		}
		path := fmt.Sprintf("%c:\\", 'A'+i)
		name, _ := windows.UTF16PtrFromString(path)
		switch windows.GetDriveType(name) {
		case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_CDROM, windows.DRIVE_RAMDISK:
			paths = append(paths, path)
		}
	}
	return paths
}
