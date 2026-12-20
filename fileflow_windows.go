//go:build windows

package fileflow

import (
	"errors"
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

// removeTemp removes the temporary file at path. Windows cannot delete a file
// whose mode made it read-only, so a failed removal clears that attribute and
// retries once. A symlink is left alone: the retry would follow it and modify
// the target instead of the link.
func removeTemp(path string) {
	err := os.Remove(path)
	if err == nil || os.IsNotExist(err) {
		return
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	_ = os.Chmod(path, 0o600)
	_ = os.Remove(path)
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
