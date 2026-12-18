//go:build !unix && !windows

package fileflow

import (
	"io/fs"
	"os"
)

// syncDir fsyncs the directory at dir to ensure a newly created or renamed
// entry is durable on storage. Errors EINVAL, EBADF, ENOTSUP, and EROFS are
// ignored (special filesystems that do not support fsync).
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil && !isIgnorableSyncErr(err) {
		return err
	}
	return nil
}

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
