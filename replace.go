package fileflow

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
)

// Replace moves the regular file src to exactly dst, atomically replacing an
// existing destination. Unlike Move, Copy, and Rename, it deliberately overwrites
// different content and never selects a suffixed name. It returns dst on success.
//
// Across filesystems it copies into a temporary file in the destination directory
// before publishing, then removes src. If that removal fails, it returns dst and
// an *ErrFailedRemovingOriginal: the replacement has already succeeded.
//
// Source symlinks and non-regular files are rejected with fs.ErrInvalid. A
// destination symlink is replaced, not followed. Paths referring to the same file
// return ErrSameFile. Atomic visibility depends on filesystem rename support;
// Replace does not promise crash durability. Sync and close a staged source before
// calling Replace when its durability matters.
func Replace(src, dst string) (string, error) {
	var f Flow
	return f.Replace(src, dst)
}

// Replace moves src to exactly dst with the semantics of [Replace]. It respects
// DirMode, NoCreateDirs, NoPreserveTimes, Progress, and Verify (across
// filesystems; a mismatch leaves dst and src intact), but does not use
// FindAvailableName.
func (f *Flow) Replace(src, dst string) (string, error) {
	info, err := os.Lstat(src)
	if err != nil {
		return "", &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}
	if !info.Mode().IsRegular() {
		return "", &ErrFailedMovingFile{Err: fs.ErrInvalid, Src: src, Dst: dst}
	}
	if !isFilePath(dst) {
		return "", &ErrFailedMovingFile{Err: fs.ErrInvalid, Src: src, Dst: dst}
	}
	if sameFileReplace(src, dst, info) {
		return "", ErrSameFile
	}
	if err := f.ensureDir(dst); err != nil {
		return "", &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}

	if err := renameReplace(src, dst); err == nil {
		_ = syncDir(filepath.Dir(dst))
		return dst, nil
	} else if !isCrossDeviceError(err) {
		return "", &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}

	// Publish only after copying and syncing the full file on the target volume.
	tmp, _, err := f.copyToTemp(context.Background(), src, filepath.Dir(dst))
	if err != nil {
		return "", &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}
	defer func() { _ = os.Remove(tmp) }() // no-op after a successful publish
	if err := renameReplace(tmp, dst); err != nil {
		return "", &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}
	_ = syncDir(filepath.Dir(dst))
	if err := os.Remove(src); err != nil {
		return dst, &ErrFailedRemovingOriginal{Err: err, File: src}
	}
	return dst, nil
}

// sameFileReplace reports whether src and dst refer to the same file without
// following a symlink at dst. srcInfo is the Lstat of src.
func sameFileReplace(src, dst string, srcInfo os.FileInfo) bool {
	if src == dst {
		return true
	}
	dstInfo, err := os.Lstat(dst)
	if err != nil {
		return false
	}
	return os.SameFile(srcInfo, dstInfo)
}
