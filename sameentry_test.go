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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// One file name in composed (NFC) and decomposed (NFD) form. A share whose
// client derives inode numbers from names opens one file for both.
const (
	nfcName = "caf\u00e9.txt"
	nfdName = "cafe\u0301.txt"
)

// withSimulatedShare makes the identity evidence behave like a network share
// that reports a different inode number for each spelling of one name, without
// needing a share to run on. The filesystem's stats are replaced only where the
// package decides whether two paths are one entry; the files themselves are
// real.
func withSimulatedShare(t *testing.T) {
	t.Helper()
	oldWeak, oldSame, oldLstat, oldUsable, oldUsableFile, oldWeakFrom := identityWeakFunc, sameInodeFunc, lstatDstFunc, identityUsableFunc, identityUsableFileFunc, weakFromUsableFunc
	identityWeakFunc = func(string) identityState { return identityStateUnusable }
	identityUsableFunc = func(string) identityState { return identityStateUnusable }
	identityUsableFileFunc = func(*os.File) (bool, identityState) { return false, identityStateUnusable }
	weakFromUsableFunc = func(string, identityState) identityState { return identityStateUnusable }
	sameInodeFunc = func(os.FileInfo, os.FileInfo) bool { return false }
	lstatDstFunc = func(_, dst string) dstEntry {
		info, err := os.Lstat(dst)
		if err != nil {
			return dstEntry{}
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return dstEntry{exists: true, symlink: true}
		}
		if !info.Mode().IsRegular() {
			return dstEntry{exists: true}
		}
		// Different inode numbers for two names of one file.
		return dstEntry{exists: true, regular: true}
	}
	t.Cleanup(func() {
		identityWeakFunc, sameInodeFunc, lstatDstFunc, identityUsableFunc, identityUsableFileFunc, weakFromUsableFunc = oldWeak, oldSame, oldLstat, oldUsable, oldUsableFile, oldWeakFrom
	})
}

// writeBoth writes data to both spellings of one name in dir. On a
// normalization-insensitive filesystem that is one file; on a sensitive one it
// is two files with the same bytes, which is what a share's inode evidence
// cannot tell apart.
func writeBoth(t *testing.T, dir string, data []byte) {
	t.Helper()
	for _, name := range []string{nfcName, nfdName} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
}

// withWeakIdentity sets only the filesystem classification, for tests that
// take their inode evidence from the real filesystem.
func withWeakIdentity(t *testing.T, weak bool) {
	t.Helper()
	old, oldFrom := identityWeakFunc, weakFromUsableFunc
	state := identityStateUsable
	if weak {
		state = identityStateUnusable
	}
	identityWeakFunc = func(string) identityState { return state }
	weakFromUsableFunc = func(string, identityState) identityState { return state }
	t.Cleanup(func() { identityWeakFunc, weakFromUsableFunc = old, oldFrom })
}

func TestSameEntry(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain.txt")
	if err := os.WriteFile(plain, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other.txt")
	if err := os.WriteFile(other, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	// On a normalization-insensitive filesystem both spellings are one entry;
	// on a sensitive one they are two files, and the folded comparison is what
	// this test exercises either way.
	composed := filepath.Join(dir, nfcName)
	decomposed := filepath.Join(dir, nfdName)
	for _, p := range []string{composed, decomposed} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	folderA := filepath.Join(dir, "caf\u00e9")
	folderB := filepath.Join(dir, "cafe\u0301")
	for _, d := range []string{folderA, folderB} {
		if err := os.Mkdir(d, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
			t.Fatal(err)
		}
	}
	inA := filepath.Join(folderA, "x.txt")
	inB := filepath.Join(folderB, "x.txt")
	for _, p := range []string{inA, inB} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name      string
		src, dst  string
		inodeSame bool
		weak      bool
		want      bool
	}{
		{"inode evidence says one file", plain, other, true, false, true},
		{"reliable inodes, different files", plain, other, false, false, false},
		{"reliable inodes, folded names", composed, decomposed, false, false, false},
		{"weak inodes, NFC and NFD name", composed, decomposed, false, true, true},
		{"weak inodes, case only", composed, filepath.Join(dir, "CAF\u00c9.TXT"), false, true, true},
		{"weak inodes, NFC and NFD parent", inA, inB, false, true, true},
		{"weak inodes, different names", plain, other, false, true, false},
		{"weak inodes, unresolvable parent", plain, filepath.Join(dir, "missing", "plain.txt"), false, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withWeakIdentity(t, tt.weak)
			if got := sameEntry(tt.src, tt.dst, tt.inodeSame); got != tt.want {
				t.Errorf("sameEntry(%q, %q, %v) = %v; want %v", tt.src, tt.dst, tt.inodeSame, got, tt.want)
			}
		})
	}
}

func TestEntryLocationsSymlinkedParent(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(real, nfcName), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	viaReal, viaLink, ok := entryLocations(filepath.Join(real, nfcName), filepath.Join(link, nfcName))
	if !ok {
		t.Fatal("entryLocations could not locate the paths")
	}
	if viaReal != viaLink {
		t.Errorf("entryLocations through a symlinked parent = %+v; want %+v", viaLink, viaReal)
	}
}

// withAliasLocations models a second prefix to one directory, as a bind mount
// or a volume firmlink creates: every path reports the location of the entry it
// really reaches, so two prefixes of one file locate to one place.
func withAliasLocations(t *testing.T) {
	t.Helper()
	old := entryLocationsFunc
	entryLocationsFunc = func(src, dst string) (entryLocation, entryLocation, bool) {
		rel := foldRel(filepath.Base(src))
		loc := entryLocation{fs: "alias", rel: rel}
		return loc, loc, true
	}
	t.Cleanup(func() { entryLocationsFunc = old })
}

// probeEntryMatchAtStates stubs the identity seams for the two named files a
// and b in a temp dir and returns their stats.
func probeEntryMatchAtStates(t *testing.T, sameInode bool, state identityState) (a, b string, infoA, infoB os.FileInfo) {
	t.Helper()
	dir := t.TempDir()
	a = filepath.Join(dir, "a.txt")
	b = filepath.Join(dir, "b.txt")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	if infoA, err = os.Stat(a); err != nil {
		t.Fatal(err)
	}
	if infoB, err = os.Stat(b); err != nil {
		t.Fatal(err)
	}
	oldSame, oldUsable := sameInodeFunc, identityUsableFunc
	sameInodeFunc = func(os.FileInfo, os.FileInfo) bool { return sameInode }
	identityUsableFunc = func(string) identityState { return state }
	t.Cleanup(func() { sameInodeFunc, identityUsableFunc = oldSame, oldUsable })
	return a, b, infoA, infoB
}

// TestProbeEntryMatchAtUnknownDiffBasename guards fail-closed matching: a
// probe error must treat two different names as one entry, matching
// sameEntryAtUsable instead of authorizing removal of source.
func TestProbeEntryMatchAtUnknownDiffBasename(t *testing.T) {
	a, b, infoA, infoB := probeEntryMatchAtStates(t, false, identityStateUnknown)
	if m := entryMatchAt(a, b, infoA, infoB); !m.same {
		t.Errorf("entryMatchAt on unknown identity = %+v; want same", m)
	}
	if !sameEntryAtUsable(a, b, infoA, infoB, identityStateUnknown, identityStateUnknown) {
		t.Fatal("sameEntryAtUsable on unknown identity = false; want true")
	}
}

// TestEntryMatchAtUsableDistinctInodes pins that readable identifiers still
// tell two differently named files apart.
func TestEntryMatchAtUsableDistinctInodes(t *testing.T) {
	a, b, infoA, infoB := probeEntryMatchAtStates(t, false, identityStateUsable)
	if m := entryMatchAt(a, b, infoA, infoB); m.same {
		t.Errorf("entryMatchAt on usable distinct inodes = %+v; want different", m)
	}
}

// TestEntryMatchAtNilStats pins that missing stats keep the entryMatchOf path.
func TestEntryMatchAtNilStats(t *testing.T) {
	a, b, infoA, infoB := probeEntryMatchAtStates(t, true, identityStateUnknown)
	if got, want := entryMatchAt(a, b, nil, infoB), entryMatchOf(a, b, false); got != want {
		t.Errorf("entryMatchAt with nil src stats = %+v; want entryMatchOf %+v", got, want)
	}
	if got, want := entryMatchAt(a, b, infoA, nil), entryMatchOf(a, b, false); got != want {
		t.Errorf("entryMatchAt with nil dst stats = %+v; want entryMatchOf %+v", got, want)
	}
}

// TestEntryMatchIdentityFallback pins that entry matching only authorizes a
// distinct verdict from a successfully read usable identifier: when the probe
// fails, matching cross-mount positions still mark one entry.
func TestEntryMatchIdentityFallback(t *testing.T) {
	dir := t.TempDir()
	one := filepath.Join(dir, "one")
	two := filepath.Join(dir, "two")
	for _, d := range []string{one, two} {
		if err := os.Mkdir(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	src := filepath.Join(one, "foo.xmp")
	dst := filepath.Join(two, "FOO.XMP")
	for _, p := range []string{src, dst} {
		if err := os.WriteFile(p, []byte("only copy"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	infoSrc, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	infoDst, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}

	oldWeak, oldSame, oldUsable, oldUsableFile, oldWeakFrom, oldLoc :=
		identityWeakFunc, sameInodeFunc, identityUsableFunc, identityUsableFileFunc,
		weakFromUsableFunc, entryLocationsFunc
	t.Cleanup(func() {
		identityWeakFunc, sameInodeFunc, identityUsableFunc, identityUsableFileFunc,
			weakFromUsableFunc, entryLocationsFunc =
			oldWeak, oldSame, oldUsable, oldUsableFile, oldWeakFrom, oldLoc
	})
	identityWeakFunc = func(string) identityState { return identityStateUnusable }
	sameInodeFunc = func(os.FileInfo, os.FileInfo) bool { return false }
	identityUsableFunc = func(string) identityState { return identityStateUnusable }
	identityUsableFileFunc = func(*os.File) (bool, identityState) { return false, identityStateUnusable }
	weakFromUsableFunc = func(_ string, usable identityState) identityState { return usable }
	entryLocationsFunc = func(string, string) (entryLocation, entryLocation, bool) {
		return entryLocation{fs: "y:", rel: "album/foo.xmp"},
			entryLocation{fs: `\\server\share`, rel: "album/foo.xmp"}, true
	}

	if m := entryMatchAt(src, dst, infoSrc, infoDst); !m.same || !m.cross {
		t.Errorf("entryMatchAt on unreadable identifiers = %+v; want same cross", m)
	}
	if !sameEntryAt(src, dst, infoSrc, infoDst) {
		t.Error("sameEntryAt on unreadable identifiers = false; want true")
	}
	if !sameEntryAtUsable(src, dst, infoSrc, infoDst, identityStateUnusable, identityStateUnusable) {
		t.Error("sameEntryAtUsable on unusable identifiers = false; want true")
	}
	if sameEntryAtUsable(src, dst, infoSrc, infoDst, identityStateUsable, identityStateUsable) {
		t.Error("sameEntryAtUsable with usable identifiers called two distinct files one entry")
	}
}

func TestSameEntryAliasPrefix(t *testing.T) {
	// Two prefixes that are not symlinks reach one entry: a bind mount on
	// Linux, the data volume prefix on macOS. The evidence is injected so the
	// decision runs on every platform.
	dir := t.TempDir()
	one := filepath.Join(dir, "one")
	two := filepath.Join(dir, "two")
	for _, d := range []string{one, two} {
		if err := os.Mkdir(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	writeBoth(t, one, []byte("only copy"))
	writeBoth(t, two, []byte("only copy"))
	withWeakIdentity(t, true)
	withAliasLocations(t)

	if !sameEntry(filepath.Join(one, nfcName), filepath.Join(two, nfdName), false) {
		t.Error("sameEntry through an alias prefix = false; want true")
	}
}

func TestMoveSameFileAliasPrefix(t *testing.T) {
	withSimulatedShare(t)
	withAliasLocations(t)
	dir := t.TempDir()
	one := filepath.Join(dir, "one")
	two := filepath.Join(dir, "two")
	for _, d := range []string{one, two} {
		if err := os.Mkdir(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	data := []byte("only copy")
	writeBoth(t, one, data)
	writeBoth(t, two, data)
	src := filepath.Join(one, nfcName)

	if _, err := Move(src, filepath.Join(two, nfdName)); !errors.Is(err, ErrSameFile) {
		t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
	}
	assertContents(t, src, data)
}

func TestMoveSameNameDifferentFolders(t *testing.T) {
	// Two files with the same name in different folders are a real duplicate,
	// on a share too: different positions in the filesystem.
	withSimulatedShare(t)
	dir := t.TempDir()
	one := filepath.Join(dir, "one")
	two := filepath.Join(dir, "two")
	for _, d := range []string{one, two} {
		if err := os.Mkdir(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	data := []byte("duplicate")
	src := filepath.Join(one, "report.txt")
	dst := filepath.Join(two, "report.txt")
	for _, p := range []string{src, dst} {
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	final, err := Move(src, dst)
	if err != nil {
		t.Fatalf("Move() error = %v; want nil", err)
	}
	if final != dst {
		t.Errorf("Move() = %q; want %q", final, dst)
	}
	assertGone(t, src)
	assertContents(t, dst, data)
}

func TestMoveSameFileShareSpelling(t *testing.T) {
	withSimulatedShare(t)
	dir := t.TempDir()
	data := []byte("only copy")
	src := filepath.Join(dir, nfcName)
	writeBoth(t, dir, data)
	dst := filepath.Join(dir, nfdName)

	final, err := Move(src, dst)
	if !errors.Is(err, ErrSameFile) {
		t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
	}
	if final != "" {
		t.Errorf("Move() = %q; want empty path", final)
	}
	assertContents(t, src, data)
}

func TestRenameSameFileShareSpelling(t *testing.T) {
	withSimulatedShare(t)
	dir := t.TempDir()
	data := []byte("only copy")
	src := filepath.Join(dir, nfcName)
	writeBoth(t, dir, data)

	if _, err := Rename(src, filepath.Join(dir, nfdName)); !errors.Is(err, ErrSameFile) {
		t.Fatalf("Rename() error = %v; want %v", err, ErrSameFile)
	}
	assertContents(t, src, data)
}

func TestCopySameFileShareSpelling(t *testing.T) {
	withSimulatedShare(t)
	dir := t.TempDir()
	data := []byte("only copy")
	src := filepath.Join(dir, nfcName)
	writeBoth(t, dir, data)

	final, err := Copy(src, filepath.Join(dir, nfdName))
	if !errors.Is(err, ErrSameFile) {
		t.Fatalf("Copy() error = %v; want %v", err, ErrSameFile)
	}
	if final != "" {
		t.Errorf("Copy() = %q; want empty path", final)
	}
	assertContents(t, src, data)
}

func TestMoveSameFileShareSpellingInParent(t *testing.T) {
	withSimulatedShare(t)
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "caf\u00e9")
	dstDir := filepath.Join(dir, "cafe\u0301")
	for _, d := range []string{srcDir, dstDir} {
		if err := os.Mkdir(d, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
			t.Fatal(err)
		}
	}
	data := []byte("only copy")
	src := filepath.Join(srcDir, "x.txt")
	for _, d := range []string{srcDir, dstDir} {
		if err := os.WriteFile(filepath.Join(d, "x.txt"), data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := Move(src, filepath.Join(dstDir, "x.txt")); !errors.Is(err, ErrSameFile) {
		t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
	}
	assertContents(t, src, data)
}

func TestMoveSameFileSymlinkedParentShare(t *testing.T) {
	withSimulatedShare(t)
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	data := []byte("only copy")
	src := filepath.Join(real, nfcName)
	for _, p := range []string{filepath.Join(real, nfcName), filepath.Join(link, nfdName)} {
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := Move(src, filepath.Join(link, nfdName)); !errors.Is(err, ErrSameFile) {
		t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
	}
	assertContents(t, src, data)
}

// TestProbeErrorResolvesSymlinkTarget checks that an unknown identity still
// resolves symlinks before matching: a link pointing at src is one file, so
// Move refuses instead of renaming src and leaving the link dangling.
func TestProbeErrorResolvesSymlinkTarget(t *testing.T) {
	dir := t.TempDir()
	data := []byte("only copy")
	src := filepath.Join(dir, "src.txt")
	if err := os.WriteFile(src, data, 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(src, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	oldWeak, oldUsable := identityWeakFunc, identityUsableFunc
	identityWeakFunc = func(string) identityState { return identityStateUnknown }
	identityUsableFunc = func(string) identityState { return identityStateUnknown }
	t.Cleanup(func() { identityWeakFunc, identityUsableFunc = oldWeak, oldUsable })

	if !sameFile(src, link) {
		t.Error("sameFile(src, symlink to src) with unknown identity = false; want true")
	}
	if _, err := Move(src, link); !errors.Is(err, ErrSameFile) {
		t.Fatalf("Move(src, symlink to src) error = %v; want %v", err, ErrSameFile)
	}
	assertContents(t, src, data)
}

func TestRemoveVerifiedSameFileShareSpelling(t *testing.T) {
	withSimulatedShare(t)
	dir := t.TempDir()
	data := []byte("only copy")
	src := filepath.Join(dir, nfcName)
	writeBoth(t, dir, data)

	err := RemoveVerified(src, filepath.Join(dir, nfdName))
	if !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified() error = %v; want %v", err, ErrContentMismatch)
	}
	assertContents(t, src, data)
}

func TestReplaceSameFileShareSpelling(t *testing.T) {
	withSimulatedShare(t)
	dir := t.TempDir()
	data := []byte("only copy")
	src := filepath.Join(dir, nfcName)
	writeBoth(t, dir, data)

	if _, err := Replace(src, filepath.Join(dir, nfdName)); !errors.Is(err, ErrSameFile) {
		t.Fatalf("Replace() error = %v; want %v", err, ErrSameFile)
	}
	assertContents(t, src, data)
}

func TestMoveDuplicateDifferentNamesOnShare(t *testing.T) {
	// Real duplicates with clearly different names must still deduplicate and
	// drop the source on a share, even though its inode evidence is weak.
	withSimulatedShare(t)
	dir := t.TempDir()
	data := []byte("duplicate")
	src := filepath.Join(dir, "a.txt")
	dst := filepath.Join(dir, "b.txt")
	for _, p := range []string{src, dst} {
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	final, err := Move(src, dst)
	if err != nil {
		t.Fatalf("Move() error = %v; want nil", err)
	}
	if final != dst {
		t.Errorf("Move() = %q; want %q", final, dst)
	}
	assertGone(t, src)
	assertContents(t, dst, data)
}

// TestFoldName pins the name comparison: Unicode full case folding plus
// normalization form, as one local filesystem and a share may treat those
// spellings as one name.
func TestFoldName(t *testing.T) {
	same := [][2]string{
		{"straße.txt", "STRASSE.txt"}, // sharp s / SS
		{"ẞ.txt", "ß.txt"},            // capital sharp s / sharp s
		{"ς.txt", "σ.txt"},            // final sigma / sigma
		{"µ.txt", "μ.txt"},            // micro sign / greek mu
		{"ϐ.txt", "β.txt"},            // beta symbol / beta
		{"İ.txt", "i\u0307.txt"},      // dotted capital i / i and combining dot
		{"ﬁ.txt", "fi.txt"},           // fi ligature / fi
		{"\u212a.txt", "k.txt"},       // kelvin sign / k
		{"ſ.txt", "s.txt"},            // long s / s
	}
	for _, pair := range same {
		if got, want := foldName(pair[0]), foldName(pair[1]); got != want {
			t.Errorf("foldName(%q) = %q, foldName(%q) = %q; want equal", pair[0], got, pair[1], want)
		}
		if !namesFold(pair[0], pair[1]) {
			t.Errorf("namesFold(%q, %q) = false; want true", pair[0], pair[1])
		}
	}
	// Dotless i is a different letter.
	if foldName("ı.txt") == foldName("i.txt") {
		t.Error("foldName folded dotless i to i")
	}
	if namesFold("ı.txt", "i.txt") {
		t.Error("namesFold folded dotless i to i")
	}
}

func TestFoldNameConcurrent(t *testing.T) {
	inputs := []string{
		"straße.txt", "STRASSE.txt", "ς.txt", "Σ.txt", "İ.txt", "i\u0307.txt",
		"ﬁ.txt", "fi.txt", "ı.txt", "i.txt", "plain.txt",
	}
	want := make([]string, len(inputs))
	for i, s := range inputs {
		want[i] = foldName(s)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				for i, s := range inputs {
					if got := foldName(s); got != want[i] {
						t.Errorf("foldName(%q) = %q; want %q", s, got, want[i])
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

func TestMoveNameFoldingKeepsSource(t *testing.T) {
	tests := []struct {
		name, src, dst string
	}{
		{"sharp s", "straße.txt", "STRASSE.txt"},
		{"final sigma", "ς.txt", "Σ.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withSimulatedShare(t)
			dir := t.TempDir()
			data := []byte("only copy")
			src := filepath.Join(dir, tt.src)
			dst := filepath.Join(dir, tt.dst)
			for _, p := range []string{src, dst} {
				if err := os.WriteFile(p, data, 0644); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := Move(src, dst); !errors.Is(err, ErrSameFile) {
				t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
			}
			assertContents(t, src, data)
		})
	}
}

func TestRemoveVerifiedNameFoldingKeepsSource(t *testing.T) {
	tests := []struct {
		name, src, dst string
	}{
		{"sharp s", "straße.txt", "STRASSE.txt"},
		{"final sigma", "ς.txt", "Σ.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withSimulatedShare(t)
			dir := t.TempDir()
			data := []byte("only copy")
			src := filepath.Join(dir, tt.src)
			dst := filepath.Join(dir, tt.dst)
			for _, p := range []string{src, dst} {
				if err := os.WriteFile(p, data, 0644); err != nil {
					t.Fatal(err)
				}
			}
			if err := RemoveVerified(src, dst); !errors.Is(err, ErrContentMismatch) {
				t.Fatalf("RemoveVerified() error = %v; want %v", err, ErrContentMismatch)
			}
			assertContents(t, src, data)
		})
	}
}

func TestVerifiedPrefixSymlinkOnWeakFilesystem(t *testing.T) {
	dir := t.TempDir()
	data := []byte("only copy")
	src := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(src, data, 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(src, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// Weak evidence: the same file opened through the link reports another
	// inode, so only the resolved name can show they are one file.
	oldWeak, oldSame, oldUsable, oldWeakFrom := identityWeakFunc, sameInodeFunc, identityUsableFunc, weakFromUsableFunc
	identityWeakFunc = func(string) identityState { return identityStateUnusable }
	identityUsableFunc = func(string) identityState { return identityStateUnusable }
	weakFromUsableFunc = func(string, identityState) identityState { return identityStateUnusable }
	sameInodeFunc = func(os.FileInfo, os.FileInfo) bool { return false }
	t.Cleanup(func() {
		identityWeakFunc, sameInodeFunc, identityUsableFunc, weakFromUsableFunc = oldWeak, oldSame, oldUsable, oldWeakFrom
	})

	srcFile, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcFile.Close() }()
	destFile, err := os.Open(link)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = destFile.Close() }()

	if _, err := VerifiedPrefix(srcFile, destFile); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("VerifiedPrefix() error = %v; want %v", err, ErrContentMismatch)
	}
}

func TestTwoMountPositions(t *testing.T) {
	// entryMatchOf over positions reported by two mounts of one tree.
	tests := []struct {
		name                string
		srcFS, srcPos       string
		dstFS, dstPos       string
		weakSrc, weakDst    bool
		wantSame, wantCross bool
	}{
		{"same root", "A", "photos/a.jpg", "B", "photos/a.jpg", true, true, true, true},
		{"subfolder", "A", "photos/a.jpg", "B", "a.jpg", true, true, true, true},
		{"subfolder reversed", "A", "a.jpg", "B", "photos/a.jpg", true, true, true, true},
		{"prefix is not a suffix", "A", "xa.jpg", "B", "a.jpg", true, true, false, false},
		{"different folders", "A", "one/a.jpg", "B", "two/a.jpg", true, true, false, false},
		{"same position, one side weak", "A", "a.jpg", "B", "a.jpg", true, false, false, false},
		{"both local", "A", "a.jpg", "B", "a.jpg", false, false, false, false},
		{"same device", "A", "a.jpg", "A", "a.jpg", true, true, true, false},
	}
	root, locate := mountFixture(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := mountFile(t, root, tt.srcFS, tt.srcPos, []byte("x"))
			dst := mountFile(t, root, tt.dstFS, tt.dstPos, []byte("x"))
			withLocations(t, func(p string) bool {
				if p == src {
					return tt.weakSrc
				}
				return tt.weakDst
			}, locate)

			m := entryMatchOf(src, dst, false)
			if m.same != tt.wantSame || m.cross != tt.wantCross {
				t.Errorf("entryMatchOf() = %+v; want same=%v cross=%v", m, tt.wantSame, tt.wantCross)
			}
		})
	}
}
