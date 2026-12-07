// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fileio

import (
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procCopyFileW = windows.NewLazySystemDLL("kernel32.dll").NewProc("CopyFileW")

// fixLongPath adds the Windows extended-length prefix (\\?\) when path, or its
// resolved absolute form for relative paths, is at least 248 bytes long.
func fixLongPath(path string) string {
	if path == "" || strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) || strings.HasPrefix(path, `\??\`) {
		return path
	}
	if filepath.IsAbs(path) && len(path) < 248 {
		return path
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	abs = filepath.Clean(abs)
	if strings.HasPrefix(abs, `\\?\`) || strings.HasPrefix(abs, `\\.\`) || strings.HasPrefix(abs, `\??\`) {
		return abs
	}
	if len(abs) < 248 {
		if len(path) < 248 {
			return path
		}
		return abs
	}
	if after, ok := strings.CutPrefix(abs, `\\`); ok {
		return `\\?\UNC\` + after
	}
	return `\\?\` + abs
}

// clone implements Clone with CopyFileW, which clones the file on ReFS and
// copies its bytes elsewhere.
func clone(source, destination string) error {
	src, err := windows.UTF16PtrFromString(fixLongPath(source))
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(fixLongPath(destination))
	if err != nil {
		return err
	}
	const failIfExists = 1
	if r, _, err := procCopyFileW.Call(uintptr(unsafe.Pointer(src)), uintptr(unsafe.Pointer(dst)), failIfExists); r == 0 {
		return &os.LinkError{Op: "CopyFileW", Old: source, New: destination, Err: err}
	}
	return nil
}
