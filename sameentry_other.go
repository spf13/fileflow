//go:build !darwin && !linux && !windows

package fileflow

// identityWeak reports whether the filesystem holding path reports device and
// inode numbers that cannot be trusted to tell two directory entries apart. No
// platform in this build was observed to alias two names of one file, so
// identity evidence is taken at face value.
func identityWeak(string) bool {
	return false
}

// entryLocations locates src and dst within their own filesystems. This build
// has no filesystem root to measure a position from, so the paths are not
// located and callers keep the source.
func entryLocations(string, string) (entryLocation, entryLocation, bool) {
	return entryLocation{}, entryLocation{}, false
}
