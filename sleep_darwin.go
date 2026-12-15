package main

import (
	"context"
	"fmt"

	"github.com/ebitengine/purego"
)

func acquireSleepInhibitor(context.Context) (func(), error) {
	const framework = "/System/Library/Frameworks/"
	ioKit, err := purego.Dlopen(framework+"IOKit.framework/IOKit", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		return nil, err
	}
	cf, err := purego.Dlopen(framework+"CoreFoundation.framework/CoreFoundation", purego.RTLD_LAZY|purego.RTLD_LOCAL)
	if err != nil {
		_ = purego.Dlclose(ioKit)
		return nil, err
	}
	defer purego.Dlclose(cf)
	var makeString func(uintptr, string, uint32) uintptr
	var releaseString func(uintptr)
	var assertSleep func(uintptr, uint32, uintptr, *uint32) int32
	var releaseAssertion func(uint32) int32
	purego.RegisterLibFunc(&makeString, cf, "CFStringCreateWithCString")
	purego.RegisterLibFunc(&releaseString, cf, "CFRelease")
	purego.RegisterLibFunc(&assertSleep, ioKit, "IOPMAssertionCreateWithName")
	purego.RegisterLibFunc(&releaseAssertion, ioKit, "IOPMAssertionRelease")
	const utf8 = 0x08000100
	kind := makeString(0, "PreventUserIdleSystemSleep", utf8)
	reason := makeString(0, "Croc GUI has an active transfer", utf8)
	for _, value := range []uintptr{kind, reason} {
		if value != 0 {
			defer releaseString(value)
		}
	}
	if kind == 0 || reason == 0 {
		_ = purego.Dlclose(ioKit)
		return nil, fmt.Errorf("could not create the sleep assertion text")
	}
	var id uint32
	if code := assertSleep(kind, 255, reason, &id); code != 0 {
		_ = purego.Dlclose(ioKit)
		return nil, fmt.Errorf("IOKit refused the sleep assertion (%#x)", uint32(code))
	}
	return func() {
		releaseAssertion(id)
		_ = purego.Dlclose(ioKit)
	}, nil
}
