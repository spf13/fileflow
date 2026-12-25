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
// before publishing, then removes src. If that removal fails, or src changed
// after it was read, it returns dst and an *ErrFailedRemovingOriginal: the
// replacement has already succeeded. src is checked before the copy is
// published and again before it is deleted, as [Move] describes.
//
// Source symlinks and non-regular files are rejected with fs.ErrInvalid. A
// destination symlink is replaced, not followed. Paths referring to the same file
// return ErrSameFile. On a weak filesystem (a network share) a destination at
// the same relative position on another share counts as the same file only when
// its bytes match too, so a different file at that position is replaced rather
// than refused. Atomic visibility depends on filesystem rename support;
// Replace does not promise crash durability. Sync and close a staged source before
// calling Replace when its durability matters.
//
// On Windows, a refused replace is retried for up to about two seconds, because
// the file may only be in use. Missing permission looks the same, so it also
// takes that long to fail.
//
// A copy carries content, permission mode and, where the filesystem allows,
// modification and access times. Nothing else is copied: extended attributes,
// ACLs, ownership, creation time and alternate data streams are lost when Move
// or Replace crosses filesystems.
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
	if match := sameFileReplace(src, dst, info); match.same {
		if !match.cross {
			return "", ErrSameFile
		}
		// The same position on two weak filesystems is only one file when the
		// bytes match as well; otherwise Replace has a different file to
		// overwrite, at the same relative path on another share.
		identical, _, _, err := compare(context.Background(), src, dst, nil)
		if err != nil {
			return "", &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
		}
		if identical {
			return "", ErrSameFile
		}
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

	return f.replaceByCopy(src, dst)
}

// replaceByCopy is the cross-filesystem path of Replace: it stages a synced
// copy of src in dst's directory, publishes it over dst, and removes src once
// it is shown to still be the file that was read. src is claimed from just
// before the publish until it is removed, so an opposite call in this process
// cannot delete the published copy in between. Unexported so tests can exercise
// it without a second filesystem.
func (f *Flow) replaceByCopy(src, dst string) (string, error) {
	var unlock func()
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	tmp, _, sourceInfo, err := f.copyToTemp(context.Background(), src, filepath.Dir(dst), func(info os.FileInfo) error {
		if err := requireSamePath(src, info); err != nil {
			return err
		}
		u, err := lockRemove(context.Background(), []string{src}, []os.FileInfo{info})
		unlock = u
		return err
	})
	if err != nil {
		// The staging file is already gone: copyToTemp removes it.
		return "", &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}
	defer removeTemp(tmp) // no-op after a successful publish
	if err := renameReplace(tmp, dst); err != nil {
		return "", &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}
	_ = syncDir(filepath.Dir(dst))
	if err := removeSource(src, sourceInfo); err != nil {
		return dst, err
	}
	return dst, nil
}

// sameFileReplace reports how dst relates to src for Replace. srcInfo is the
// Lstat of src.
//
// A symlink at dst is its own directory entry, located by its parent folder and
// its own name, never by the file it points at: replacing the link removes the
// link, not the source, so it is never the same entry as the regular source
// file it may point to. Replace replaces it, as it always has.
func sameFileReplace(src, dst string, srcInfo os.FileInfo) entryMatch {
	if src == dst {
		return entryMatch{same: true}
	}
	dstInfo, err := os.Lstat(dst)
	if err != nil {
		return entryMatch{}
	}
	if dstInfo.Mode()&fs.ModeSymlink != 0 {
		return entryMatch{}
	}
	return entryMatchOf(src, dst, sameInodeFunc(srcInfo, dstInfo))
}
