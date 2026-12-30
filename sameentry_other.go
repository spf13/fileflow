//go:build !darwin && !linux && !windows

package fileflow

import "os"

// identityUsable reports whether path's file identifiers can be trusted. This
// build takes device and inode numbers at face value.
func identityUsable(string) identityState {
	return identityStateUsable
}

// identityUsableFile probes f's file identifiers for snapshot and entry
// matching. This build takes device and inode numbers at face value.
func identityUsableFile(*os.File) (bool, identityState) {
	return true, identityStateUsable
}

// settleFileID has nothing to do off Windows: the identifier already belongs
// to the stat.
func settleFileID(os.FileInfo) {}

// identityWeak reports whether the filesystem holding path reports device and
// inode numbers that cannot be trusted to tell two directory entries apart. No
// platform in this build was observed to alias two names of one file, so
// identity evidence is taken at face value.
func identityWeak(string) identityState {
	return identityStateUsable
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

// entryLocations locates src and dst within their own filesystems. This build
// has no filesystem root to measure a position from, so the paths are not
// located and callers keep the source.
func entryLocations(string, string) (entryLocation, entryLocation, bool) {
	return entryLocation{}, entryLocation{}, false
}
