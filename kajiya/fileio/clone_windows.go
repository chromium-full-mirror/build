// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package fileio

import (
	"fmt"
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

// fileSupportsBlockRefcounting is the file system flag of volumes that can
// clone files, such as ReFS.
const fileSupportsBlockRefcounting = 0x08000000

// minCloningBuild is the first Windows build whose CopyFileW clones files on
// its own (Windows 11 24H2 and Windows Server 2025).
const minCloningBuild = 26100

// checkClones implements CheckClones.
func checkClones(dir string) error {
	if build := windows.RtlGetVersion().BuildNumber; build < minCloningBuild {
		return fmt.Errorf("cloning files needs Windows build %d or later, whose CopyFileW clones files, but this is build %d", minCloningBuild, build)
	}

	p, err := windows.UTF16PtrFromString(fixLongPath(dir))
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return fmt.Errorf("failed to open %s: %w", dir, err)
	}
	defer windows.CloseHandle(h)
	var flags uint32
	fsName := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumeInformationByHandle(h, nil, 0, nil, nil, &flags, &fsName[0], uint32(len(fsName))); err != nil {
		return fmt.Errorf("failed to query the volume of %s: %w", dir, err)
	}
	if flags&fileSupportsBlockRefcounting == 0 {
		return fmt.Errorf("%s is on %s, which can't clone files; use a Dev Drive or another ReFS volume", dir, windows.UTF16ToString(fsName))
	}
	return nil
}
