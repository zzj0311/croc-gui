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
		nil, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		windows.FILE_OPEN, windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT, 0, 0); err != nil {
		if errors.Is(err, windows.STATUS_REPARSE_POINT_ENCOUNTERED) {
			return nil, excludedFile
		}
		return nil, err
	}
	var info windows.ByHandleFileInformation
	fileType, err := windows.GetFileType(handle)
	if err != nil || fileType != windows.FILE_TYPE_DISK ||
		windows.GetFileInformationByHandle(handle, &info) != nil ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = windows.CloseHandle(handle)
		return nil, excludedFile
	}
	// Reject alternate spellings such as an NTFS short name for an excluded entry.
	if !sameWindowsName(handle, name) {
		_ = windows.CloseHandle(handle)
		return nil, excludedFile
	}
	return os.NewFile(uintptr(handle), filepath.Join(parent.Name(), name)), nil
}

func sameWindowsName(handle windows.Handle, name string) bool {
	buf := make([]uint16, 512)
	n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
	if err == nil && n >= uint32(len(buf)) && n < 65536 {
		buf = make([]uint16, n+1)
		n, err = windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
	}
	return err == nil && n < uint32(len(buf)) &&
		strings.EqualFold(filepath.Base(windows.UTF16ToString(buf[:n])), name)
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
