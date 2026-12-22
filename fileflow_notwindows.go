//go:build !windows

package fileflow

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// isCrossDeviceError reports whether err indicates a rename across filesystems.
func isCrossDeviceError(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}

// isIgnorableSyncErr reports whether an fsync of a directory failed with an
// error special filesystems (or platforms without directory fsync) return
// when they cannot sync a directory: EINVAL, EBADF, ENOTSUP, EROFS, or
// ENOSYS. Such a failure must not fail an otherwise good write.
func isIgnorableSyncErr(err error) bool {
	return errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.EBADF) ||
		errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EROFS) ||
		errors.Is(err, syscall.ENOSYS)
}

// removeTemp removes the temporary file at path, ignoring any error. Unix
// unlink checks the directory's permissions rather than the file's, so a
// read-only mode never blocks removal and is left untouched.
func removeTemp(path string) { _ = os.Remove(path) }

// renameNoReplace renames src to dst, failing with an error satisfying
// errors.Is(err, fs.ErrExist) if dst already exists. It never overwrites dst.
//
// os.Rename on Unix overwrites silently. Where the kernel offers an atomic
// no-replace rename (Linux renameat2, macOS renamex_np) it is used. Otherwise
// this uses link+remove: link fails atomically with EEXIST if dst exists. On
// filesystems without hard link support it reports ErrNoReplaceUnsupported, or
// with the fallback set reserves the name and renames over it.
func renameNoReplace(src, dst string, allowOverwriteFallback bool) error {
	if done, err := renameExclusive(src, dst); done {
		return err
	}
	return renameLink(src, dst, allowOverwriteFallback)
}

// renameLink is renameNoReplace's fallback when no atomic no-replace rename
// is available: link fails with EEXIST if dst exists, then src is removed.
func renameLink(src, dst string, allowOverwriteFallback bool) error {
	err := os.Link(src, dst)
	if err == nil {
		if rmErr := os.Remove(src); rmErr != nil {
			return &ErrFailedRemovingOriginal{Err: rmErr, File: src}
		}
		return nil
	}
	return renameLinkFailure(src, dst, err, allowOverwriteFallback)
}

// renameLinkFailure decides what a failed hard link means for a no-replace
// publish. A taken name, a missing source, or a cross-device pair is returned
// as it is. Where the filesystem has no hard links, the fallback either reports
// ErrNoReplaceUnsupported and changes nothing (off) or reserves the name and
// renames over it (on). Anything else is returned as it is.
func renameLinkFailure(src, dst string, err error, allowOverwriteFallback bool) error {
	if errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrNotExist) || isCrossDeviceError(err) {
		return err
	}
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EMLINK) {
		if !allowOverwriteFallback {
			return fmt.Errorf("%w: %w", ErrNoReplaceUnsupported, err)
		}
		return RenameReserved(src, dst)
	}
	return err
}
