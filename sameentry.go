/*
Copyright © 2024 The FileFlow Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package fileflow

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Test seams: the identity evidence the package acts on, replaceable so tests
// can simulate a filesystem whose inode numbers differ for two spellings of one
// file, and two prefixes that reach one directory.
var (
	lstatDstFunc           = lstatDst
	sameInodeFunc          = os.SameFile
	identityWeakFunc       = identityWeak
	identityUsableFunc     = identityUsable
	identityUsableFileFunc = identityUsableFile
	weakFromUsableFunc     = weakFromUsable
	entryLocationsFunc     = entryLocations
)

// entryLocation identifies a directory entry by its filesystem and its folded
// position from that filesystem's root, so one entry reached through two
// prefixes (a bind mount, a volume firmlink, a mount reached by two paths) has
// one location.
type entryLocation struct {
	fs  string // filesystem or volume identity
	rel string // folded path from that filesystem's root
}

// foldCaser folds case for name comparison. cases.Fold is documented as
// stateless and safe for concurrent use.
var foldCaser = cases.Fold()

// entryMatch is how two paths relate as directory entries.
type entryMatch struct {
	// same reports that one entry holds the content both paths name, so
	// removing one removes the other.
	same bool
	// cross reports that same rests only on one folded position being a suffix
	// of the other across two weak filesystems: two mounts of one share, where
	// one may expose a subfolder of the other. The positions match, but the
	// bytes have not been compared here.
	cross bool
}

// sameInodeAt reports whether a and b are one entry by the filesystem's own
// file identifiers, used when those identifiers can tell files apart. Some
// servers report a zero volume serial, a zero file index, or an all-ones file
// index for every file; os.SameFile then calls any two files the same, so its
// answer is not evidence. Callers pass false to entryMatchOf in that case and
// the path comparison decides.
func sameInodeAt(pathA, pathB string, a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	return identityUsableFunc(pathA) && identityUsableFunc(pathB) && sameInodeFunc(a, b)
}

// sameEntry reports whether src and dst must be treated as one directory entry,
// so that removing one would remove the content the other names.
func sameEntry(src, dst string, inodeSame bool) bool {
	return entryMatchOf(src, dst, inodeSame).same
}

// entryMatchAt decides how src and dst relate using their stats, probing a
// path's identity only when the comparison needs it.
func entryMatchAt(src, dst string, a, b os.FileInfo) entryMatch {
	if a == nil || b == nil {
		return entryMatchOf(src, dst, false)
	}
	src, dst, namesMatch := locateEntryNames(src, dst)
	if sameInodeFunc(a, b) {
		srcUsable := identityUsableFunc(src)
		dstUsable := identityUsableFunc(dst)
		if srcUsable && dstUsable {
			return entryMatch{same: true}
		}
		return entryMatchWeak(src, dst, namesMatch, srcUsable, dstUsable)
	}
	if !namesMatch {
		return entryMatch{}
	}
	dstUsable := identityUsableFunc(dst)
	if !weakFromUsableFunc(dst, dstUsable) {
		return entryMatch{}
	}
	return entryMatchLocations(src, dst, func() bool {
		return weakFromUsableFunc(src, identityUsableFunc(src))
	})
}

// entryMatchUsable decides how src and dst relate using their stats and
// whether each file's identifiers can tell two files apart. src and dst have
// already been through locateEntryNames.
func entryMatchUsable(src, dst string, namesMatch bool, a, b os.FileInfo, srcUsable, dstUsable bool) entryMatch {
	if srcUsable && dstUsable && sameInodeFunc(a, b) {
		return entryMatch{same: true}
	}
	return entryMatchWeak(src, dst, namesMatch, srcUsable, dstUsable)
}

// entryMatchWeak decides how src and dst relate when their identifiers are not
// both usable, using already-probed usability.
func entryMatchWeak(src, dst string, namesMatch, srcUsable, dstUsable bool) entryMatch {
	if !namesMatch {
		return entryMatch{}
	}
	if !weakFromUsableFunc(dst, dstUsable) {
		return entryMatch{}
	}
	return entryMatchLocations(src, dst, func() bool {
		return weakFromUsableFunc(src, srcUsable)
	})
}

// sameEntryAt reports whether src and dst must be treated as one directory
// entry, using their stats and probing each path's identity once.
func sameEntryAt(src, dst string, a, b os.FileInfo) bool {
	return entryMatchAt(src, dst, a, b).same
}

// sameEntryAtUsable reports whether src and dst must be treated as one
// directory entry using their stats and identity usability already read from
// their open handles.
func sameEntryAtUsable(src, dst string, a, b os.FileInfo, srcUsable, dstUsable bool) bool {
	if a == nil || b == nil {
		return entryMatchOf(src, dst, false).same
	}
	src, dst, namesMatch := locateEntryNames(src, dst)
	return entryMatchUsable(src, dst, namesMatch, a, b, srcUsable, dstUsable).same
}

// entryMatchOf decides how src and dst relate. inodeSame is the filesystem's own
// answer, from a device and inode comparison.
//
// That answer is only worth as much as the filesystem's inode numbers. Some
// network filesystems derive them from names, so one file reached by two
// spellings of its name reports two inode numbers and os.SameFile is false.
// Where identityWeak says so, each path is located within its own filesystem
// instead: its device, and its position from that filesystem's root with every
// element folded for case and Unicode normalization form. Equal positions are
// one entry, even through prefixes that are not symlinks.
//
// Two mounts of one share report two devices, so their positions are compared
// instead: one position ending with the other, element by element, is one file
// seen through mounts that expose different roots of the same tree. That only
// holds when both sides are weak filesystems; a local disk and a share stay
// different, so a duplicate at the same relative path across them still
// deduplicates. A path that cannot be located is not shown to be different, so
// the caller keeps the source.
func entryMatchOf(src, dst string, inodeSame bool) entryMatch {
	if inodeSame {
		return entryMatch{same: true}
	}
	src, dst, ok := locateEntryNames(src, dst)
	if !ok {
		return entryMatch{}
	}
	if !identityWeakFunc(dst) {
		// One side weak or both local: devices are taken at face value.
		return entryMatch{}
	}
	return entryMatchLocations(src, dst, func() bool {
		return identityWeakFunc(src)
	})
}

// locateEntryNames reports whether src and dst name one directory entry by
// their last element, expanding Win32 alias spellings when needed.
func locateEntryNames(src, dst string) (string, string, bool) {
	baseSrc, baseDst := filepath.Base(src), filepath.Base(dst)
	if !namesFold(baseSrc, baseDst) {
		if nameNeedsExpansion(baseSrc) || nameNeedsExpansion(baseDst) {
			src, dst = expandEntryPath(src), expandEntryPath(dst)
			baseSrc, baseDst = filepath.Base(src), filepath.Base(dst)
		}
		if !namesFold(baseSrc, baseDst) {
			return src, dst, false
		}
	}
	return src, dst, true
}

// entryMatchLocations compares the positions of two paths whose names fold.
func entryMatchLocations(src, dst string, srcWeak func() bool) entryMatch {
	a, b, ok := entryLocationsFunc(src, dst)
	if !ok {
		return entryMatch{same: true}
	}
	if a.fs == b.fs {
		return entryMatch{same: a.rel == b.rel}
	}
	if !srcWeak() {
		return entryMatch{}
	}
	if positionSuffix(a.rel, b.rel) || positionSuffix(b.rel, a.rel) {
		return entryMatch{same: true, cross: true}
	}
	return entryMatch{}
}

// nameNeedsExpansion reports whether a directory entry name may be an alias
// that only filesystem-specific expansion resolves: a Win32 8.3 short name, or
// a name with trailing dots or spaces that Win32 strips.
func nameNeedsExpansion(name string) bool {
	return strings.ContainsRune(name, '~') || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ")
}

// namesFold reports whether two directory entry names fold to one name: equal
// after case folding and Unicode normalization form. Equal names and ASCII
// pairs cost no allocation.
func namesFold(a, b string) bool {
	if a == b || strings.EqualFold(a, b) {
		return true
	}
	if isASCII(a) && isASCII(b) {
		return false
	}
	return foldName(a) == foldName(b)
}

// foldName returns name composed, case folded, and composed again, the
// comparison used for one directory entry's name. Unicode case folding covers
// pairs that simple case mapping does not, such as ß and SS.
func foldName(name string) string {
	return norm.NFC.String(foldCaser.String(norm.NFC.String(name)))
}

// resolvedName returns path with symlinks resolved when it is on a weak
// filesystem, whose inode numbers cannot show a link from its target, and path
// unchanged otherwise. It reports false when a weak-filesystem path cannot be
// resolved.
func resolvedName(path string) (string, bool) {
	if !identityWeakFunc(path) {
		return path, true
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", false
	}
	return resolved, true
}

// isASCII reports whether s holds only ASCII bytes.
func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// positionSuffix reports whether short is an element-wise suffix of long, both
// folded positions within a filesystem: "photos/a.jpg" ends with "a.jpg", and
// "xa.jpg" does not.
func positionSuffix(long, short string) bool {
	if short == "" {
		return false
	}
	return long == short || strings.HasSuffix(long, "/"+short)
}

// foldRel returns rel with every element folded for case and Unicode
// normalization form. The result is a position relative to a filesystem's
// root, so a leading separator is dropped: Linux joins the mount table's root
// with the path below the mount point ("/photos/a.jpg"), Windows trims the
// volume name and keeps the separator after it ("\photos\a.jpg"), and macOS
// builds a relative path ("photos/a.jpg"), so all three reach positionSuffix
// in one form.
func foldRel(rel string) string {
	elems := strings.Split(strings.TrimLeft(rel, string(filepath.Separator)), string(filepath.Separator))
	for i, elem := range elems {
		elems[i] = foldName(elem)
	}
	return strings.Join(elems, "/")
}
