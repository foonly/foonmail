package main

/*
#include <stdlib.h>
*/
import "C"

import "unsafe"

// Gio (v0.10.3) asks EGL for swap interval 0 on Wayland before its context
// is current, so the request fails and Mesa keeps the default of 1. Then
// eglSwapBuffers waits for a frame callback, which Hyprland doesn't send to
// a window on a hidden workspace. When Hyprland resized the hidden window
// (another window opened or closed beside it), Gio drew a frame, the swap
// never returned, and the window stopped answering until it was shown again.
//
// The build uses the noopengl tag, so Gio draws with Vulkan, which doesn't
// wait. This guards the EGL path too, for builds without the tag:
// vblank_mode=0 tells Mesa never to wait in eglSwapBuffers, which is what
// Gio meant to ask for; Gio paces frames with its own frame callbacks.
//
// It goes into the C environment only, where Mesa reads it. Go's os/exec
// uses the copy of the environment Go took at startup, so programs foonmail
// starts (the browser, the editor) don't inherit it. A vblank_mode the user
// set is kept.
//
// Gio's main branch sets the swap interval after MakeCurrent. Once a release
// newer than v0.10.3 has that fix, upgrade and remove this file and its test
// (see README).
func init() {
	name, val := C.CString("vblank_mode"), C.CString("0")
	C.setenv(name, val, 0)
	C.free(unsafe.Pointer(name))
	C.free(unsafe.Pointer(val))
}

// cVblankMode reports vblank_mode as C code such as Mesa sees it.
func cVblankMode() (string, bool) {
	name := C.CString("vblank_mode")
	defer C.free(unsafe.Pointer(name))
	v := C.getenv(name)
	if v == nil {
		return "", false
	}
	return C.GoString(v), true
}
