//go:build windows

package fileflow

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// identityUsable reports whether path's server-reported file identifier was
// read and can tell two files apart, for entry matching. A zero volume serial,
// a zero file index, or an all-ones file index names no file: os.SameFile then
// calls any two files the same, so path-based identity is used instead. An
// open or query error says nothing about the identifier, so it reports
// identityStateUnknown and entry matching treats the files as one rather than
// letting a distinct verdict authorize deleting src. The snapshot check uses
// identityUsableFile instead, where an error trusts os.SameFile because it
// fails closed.
//
// A transient probe error therefore keeps src even on a normal volume holding
// two hard links with different basenames: entry matching calls them one entry
// instead of falling back to their different paths.
func identityUsable(path string) identityState {
	vol, idx, err := fileIdentity(path)
	if err != nil {
		return identityStateUnknown
	}
	if usableFileID(vol, idx) {
		return identityStateUsable
	}
	return identityStateUnusable
}

// identityUsableFile probes f's server-reported file identifier once and
// reports whether it can tell two files apart for snapshot comparisons and the
// entry-matching evidence. On a probe error the snapshot check trusts
// os.SameFile because it fails closed, while entry matching reports unknown so
// callers treat the files as one instead of trusting a distinct verdict.
func identityUsableFile(f *os.File) (snapshot bool, entry identityState) {
	vol, idx, err := handleIdentity(windows.Handle(f.Fd()))
	if err != nil {
		return true, identityStateUnknown
	}
	if usableFileID(vol, idx) {
		return true, identityStateUsable
	}
	return false, identityStateUnusable
}

// identityWeak reports whether the filesystem holding path reports file
// identifiers that cannot be trusted to tell two directory entries apart.
// Unreadable identifiers are unknown, so callers treat the files as one.
func identityWeak(path string) identityState {
	return identityUsable(path)
}

// fileIdentity reads path's volume serial and file index without following a
// final reparse point. err reports that the path could not be opened or
// inspected; a zero or all-ones identifier is returned as data.
func fileIdentity(path string) (vol uint32, idx uint64, err error) {
	pathp, err := windows.UTF16PtrFromString(fixLongPath(path))
	if err != nil {
		return 0, 0, err
	}
	h, err := windows.CreateFile(pathp, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return 0, 0, err
	}
	defer windows.CloseHandle(h)
	return handleIdentity(h)
}

// handleIdentity reads the volume serial and file index of the file the open
// handle names.
func handleIdentity(h windows.Handle) (vol uint32, idx uint64, err error) {
	var d windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &d); err != nil {
		return 0, 0, err
	}
	idx = uint64(d.FileIndexHigh)<<32 | uint64(d.FileIndexLow)
	return d.VolumeSerialNumber, idx, nil
}

// fixLongPath returns path with the extended-length prefix Windows needs to
// open a path over MAX_PATH, as os does for its own file calls. Short absolute
// paths and paths already extended or addressing a device are returned
// unchanged; relative paths are made absolute.
func fixLongPath(path string) string {
	if strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\??\`) {
		return path
	}
	if filepath.IsAbs(path) && len(path) < 248 {
		return path
	}
	if strings.HasPrefix(path, `\\.\`) {
		return path
	}
	abs, err := windows.FullPath(path)
	if err != nil {
		return path
	}
	if len(abs) < 248 {
		return abs
	}
	if strings.HasPrefix(abs, `\\`) {
		return `\\?\UNC\` + abs[2:]
	}
	return `\\?\` + abs
}

// usableFileID reports whether a volume serial and file index can tell two
// files apart. Zero and all-ones are what servers return when they have no
// identifier to give.
func usableFileID(vol uint32, idx uint64) bool {
	return vol != 0 && idx != 0 && idx != ^uint64(0)
}

// weakFromUsable completes path's weak classification from an already-probed
// usable result. On Windows the two are complements, so no second probe is
// needed.
func weakFromUsable(_ string, usable identityState) identityState {
	return usable
}

// settleFileID loads info's file identifier now. Windows os.Lstat defers the
// identifier until os.SameFile first needs it, reopening the path then; a file
// replaced in between would be read back as the new file's identifier. Loading
// it here keeps the identifier that belongs to info.
func settleFileID(info os.FileInfo) {
	if info != nil {
		_ = os.SameFile(info, info)
	}
}

// expandEntryPath returns path's absolute form with any 8.3 short names in it
// expanded to their long names, so a short spelling and a long spelling locate
// one directory entry. It returns an absolute path even when expansion fails.
func expandEntryPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return longPath(abs)
}

// longPath returns path with 8.3 short names expanded and Win32 trailing dots
// and spaces trimmed from its elements, or path cleaned that way when Windows
// cannot expand it.
func longPath(path string) string {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return cleanWin32Names(path)
	}
	buf := make([]uint16, 260)
	for {
		n, err := windows.GetLongPathName(p, &buf[0], uint32(len(buf)))
		if err != nil || n == 0 {
			return cleanWin32Names(path)
		}
		if int(n) < len(buf) {
			return cleanWin32Names(windows.UTF16ToString(buf[:n]))
		}
		buf = make([]uint16, n+1)
	}
}

// cleanWin32Names trims trailing dots and spaces from each element of path, as
// Win32 does when it opens a path. Device paths keep their literal names.
func cleanWin32Names(path string) string {
	if strings.HasPrefix(path, `\\?\`) {
		return path
	}
	parts := strings.Split(path, `\`)
	for i, part := range parts {
		if part == "" || part == "." || part == ".." {
			continue
		}
		parts[i] = strings.TrimRight(part, ". ")
	}
	return strings.Join(parts, `\`)
}

// entryLocations locates src and dst within their own volumes.
func entryLocations(src, dst string) (entryLocation, entryLocation, bool) {
	a, ok := volumeRelative(src)
	if !ok {
		return entryLocation{}, entryLocation{}, false
	}
	b, ok := volumeRelative(dst)
	if !ok {
		return entryLocation{}, entryLocation{}, false
	}
	return a, b, true
}

// volumeRelative returns path's volume and its folded position from that
// volume's root.
func volumeRelative(path string) (entryLocation, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return entryLocation{}, false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return entryLocation{}, false
	}
	resolved = filepath.Clean(longPath(resolved))
	volume := filepath.VolumeName(resolved)
	rel := strings.TrimPrefix(resolved, volume)
	return entryLocation{fs: strings.ToLower(volume), rel: foldRel(rel)}, true
}
