package main

import (
	"context"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

func acquireSleepInhibitor(context.Context) (func(), error) {
	kernel := windows.NewLazySystemDLL("kernel32.dll")
	create := kernel.NewProc("PowerCreateRequest")
	set := kernel.NewProc("PowerSetRequest")
	clear := kernel.NewProc("PowerClearRequest")
	reason, err := windows.UTF16PtrFromString("Croc GUI has an active transfer")
	if err != nil {
		return nil, err
	}
	// The union must fit the larger detailed-string variant on x64 and ARM64.
	request := struct {
		version, flags uint32
		reason         *uint16
		detailed       [16]byte
	}{flags: 1, reason: reason}
	value, _, err := create.Call(uintptr(unsafe.Pointer(&request)))
	runtime.KeepAlive(request)
	handle := windows.Handle(value)
	if handle == windows.InvalidHandle {
		return nil, err
	}
	const systemRequired = 1
	if ok, _, err := set.Call(value, systemRequired); ok == 0 {
		_ = windows.CloseHandle(handle)
		return nil, err
	}
	return func() {
		_, _, _ = clear.Call(value, systemRequired)
		_ = windows.CloseHandle(handle)
	}, nil
}
