//go:build !unix

package fileflow

import (
	"io/fs"
	"os"
)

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
	return dstEntry{exists: true, regular: true, same: sameEntryAt(src, path, srcInfo, info), size: info.Size()}
}
