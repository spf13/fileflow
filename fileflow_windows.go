//go:build windows

package fileflow

import (
	"errors"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// errNotSameDevice is Windows' ERROR_NOT_SAME_DEVICE (0x11), returned by
// MoveFile when src and dst are on different volumes.
const errNotSameDevice = syscall.Errno(0x11)

// isCrossDeviceError reports whether err indicates a rename across filesystems.
func isCrossDeviceError(err error) bool {
	return errors.Is(err, syscall.EXDEV) || errors.Is(err, errNotSameDevice)
}

func syncDir(dir string) error { return nil }

// lstatDst reports what occupies path, without following a final symlink,
// and whether an existing regular file is the same file as src. A symlink is
// resolved by the caller, which compares it only when it matters.
func lstatDst(src, path string) dstEntry {
	info, err := os.Lstat(path)
	if err != nil {
		return dstEntry{}
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return dstEntry{exists: true, symlink: true}
	}
	if !info.Mode().IsRegular() {
		return dstEntry{exists: true}
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		return dstEntry{exists: true, regular: true}
	}
	return dstEntry{exists: true, regular: true, same: os.SameFile(srcInfo, info)}
}

// renameNoReplace renames src to dst, failing with an error satisfying
// errors.Is(err, fs.ErrExist) if dst already exists. It never overwrites dst.
//
// It calls MoveFileEx with no flags: without MOVEFILE_REPLACE_EXISTING the
// call fails if dst exists, and without MOVEFILE_COPY_ALLOWED it fails with
// ERROR_NOT_SAME_DEVICE across volumes, which callers detect via
// isCrossDeviceError.
func renameNoReplace(src, dst string, allowOverwriteFallback bool) error {
	_ = allowOverwriteFallback
	linkErr := func(err error) error {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}

	from, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return linkErr(err)
	}
	to, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return linkErr(err)
	}

	// No flags: no replace, no cross-volume copy.
	if err := windows.MoveFileEx(from, to, 0); err != nil {
		return linkErr(err)
	}
	return nil
}
