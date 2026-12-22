//go:build unix

package fileflow

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// isEINTR reports whether err is EINTR, meaning the call was interrupted by a
// signal before it took effect and may be retried.
func isEINTR(err error) bool {
	return errors.Is(err, syscall.EINTR)
}

// lstatDst reports what occupies path, without following a final symlink,
// and whether an existing regular file is the same file as src. It keeps
// the destination's Lstat and compares device and inode with src's stat, so
// an existing regular destination costs no second destination stat. It
// avoids the FileInfo allocation of os.Lstat.
func lstatDst(src, path string) dstEntry {
	var dst unix.Stat_t
	var err error
	for {
		err = unix.Lstat(path, &dst)
		if !isEINTR(err) {
			break
		}
	}
	if err != nil {
		return dstEntry{}
	}
	switch dst.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		return dstEntry{exists: true, symlink: true}
	case unix.S_IFREG:
	default:
		return dstEntry{exists: true}
	}
	var srcStat unix.Stat_t
	for {
		err = unix.Stat(src, &srcStat)
		if !isEINTR(err) {
			break
		}
	}
	if err != nil {
		return dstEntry{exists: true, regular: true}
	}
	return dstEntry{exists: true, regular: true, same: dst.Dev == srcStat.Dev && dst.Ino == srcStat.Ino, size: dst.Size}
}
