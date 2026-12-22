//go:build windows

package fileflow

import (
	"path/filepath"
	"strings"
)

// identityWeak reports whether the filesystem holding path reports file
// identifiers that cannot be trusted to tell two directory entries apart.
// Windows file indexes come from the server and identify a file across name
// spellings, so identity evidence is taken at face value here.
func identityWeak(string) bool {
	return false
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
	resolved = filepath.Clean(resolved)
	volume := filepath.VolumeName(resolved)
	rel := strings.TrimPrefix(resolved, volume)
	return entryLocation{fs: strings.ToLower(volume), rel: foldRel(rel)}, true
}
