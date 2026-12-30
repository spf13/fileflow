//go:build darwin

package fileflow

import (
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// identityUsable reports whether path's file identifiers can be trusted. Darwin
// device and inode numbers are used as they are.
func identityUsable(string) identityState {
	return identityStateUsable
}

// identityUsableFile probes f's file identifiers for snapshot and entry
// matching. Darwin device and inode numbers are used as they are.
func identityUsableFile(*os.File) (bool, identityState) {
	return true, identityStateUsable
}

// settleFileID has nothing to do off Windows: the identifier already belongs
// to the stat.
func settleFileID(os.FileInfo) {}

// identityWeak reports whether the filesystem holding path reports device and
// inode numbers that cannot be trusted to tell two directory entries apart.
// An SMB client derives inode numbers from names, so one file reached through
// an NFC and an NFD spelling of its name gets two inode numbers and
// os.SameFile reports false. Only filesystem types known to live on a local
// device are trusted; everything else, including a type this list has never
// seen, is treated as remote.
func identityWeak(path string) identityState {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		// Unknown filesystem: prefer keeping a source over deleting it.
		return identityStateUnknown
	}
	switch cString(st.Fstypename[:]) {
	case "apfs", "hfs", "exfat", "msdos", "devfs":
		return identityStateUsable
	}
	return identityStateUnusable
}

// weakFromUsable completes path's weak classification off Windows, where
// identityWeak is independent of the inode numbers.
func weakFromUsable(path string, _ identityState) identityState {
	return identityWeakFunc(path)
}

// expandEntryPath resolves no aliases off Windows; path is returned as given.
func expandEntryPath(path string) string {
	return path
}

// entryLocations locates src and dst within their own filesystems.
func entryLocations(src, dst string) (entryLocation, entryLocation, bool) {
	a, ok := mountRelative(src)
	if !ok {
		return entryLocation{}, entryLocation{}, false
	}
	b, ok := mountRelative(dst)
	if !ok {
		return entryLocation{}, entryLocation{}, false
	}
	return a, b, true
}

// mountRelative returns path's device and its folded position from the root of
// that device. The mount holding path is named by statfs, and path is walked up
// while every parent belongs to that same mount, so the position is the same
// whether the mount was reached by its own mount point or through the data
// volume or another prefix.
func mountRelative(path string) (entryLocation, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return entryLocation{}, false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return entryLocation{}, false
	}
	resolved = filepath.Clean(resolved)

	mountAt := func(p string) (string, bool) {
		var st unix.Statfs_t
		if err := unix.Statfs(p, &st); err != nil {
			return "", false
		}
		return cString(st.Mntonname[:]), true
	}
	mount, ok := mountAt(resolved)
	if !ok {
		return entryLocation{}, false
	}
	root := resolved
	for {
		parent := filepath.Dir(root)
		if parent == root {
			break
		}
		parentMount, ok := mountAt(parent)
		if !ok {
			// Without the parent's mount the root cannot be found, so the
			// position is not shown and the caller keeps the source.
			return entryLocation{}, false
		}
		if parentMount != mount {
			break
		}
		root = parent
	}

	var st unix.Stat_t
	if err := unix.Stat(root, &st); err != nil {
		return entryLocation{}, false
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return entryLocation{}, false
	}
	return entryLocation{fs: strconv.FormatUint(uint64(st.Dev), 10), rel: foldRel(rel)}, true
}

// cString converts a NUL-terminated name field from Statfs_t to a string.
func cString(b []byte) string {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		if c == 0 {
			break
		}
		out = append(out, c)
	}
	return string(out)
}
