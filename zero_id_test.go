package fileflow

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// withZeroIDShare simulates an SMB server that reports file index 0 (or an
// all-ones index, or volume serial 0) for every file: os.SameFile calls any two
// files the same, and no file identifier is usable. Path-based identity decides
// instead, as it does on a real share.
func withZeroIDShare(t *testing.T) {
	t.Helper()
	oldWeak, oldSame, oldLstat, oldUsable, oldUsableFile := identityWeakFunc, sameInodeFunc, lstatDstFunc, identityUsableFunc, identityUsableFileFunc
	identityWeakFunc = func(string) identityState { return identityStateUnusable }
	sameInodeFunc = func(os.FileInfo, os.FileInfo) bool { return true }
	identityUsableFunc = func(string) identityState { return identityStateUnusable }
	identityUsableFileFunc = func(*os.File) (bool, identityState) { return false, identityStateUnusable }
	lstatDstFunc = func(src, dst string) dstEntry {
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
		srcInfo, err := os.Stat(src)
		if err != nil {
			return dstEntry{exists: true, regular: true}
		}
		return dstEntry{exists: true, regular: true, same: sameInodeAt(src, dst, srcInfo, info), size: info.Size()}
	}
	t.Cleanup(func() {
		identityWeakFunc, sameInodeFunc, lstatDstFunc, identityUsableFunc, identityUsableFileFunc = oldWeak, oldSame, oldLstat, oldUsable, oldUsableFile
	})
}

// withFoldedLocations installs entryLocationsFunc that strips prefix from each
// path and folds the rest, as a share that treats every case spelling as one
// directory entry and never looks the files up.
func withFoldedLocations(t *testing.T, prefix, vol string) {
	t.Helper()
	old := entryLocationsFunc
	locate := func(path string) entryLocation {
		rel, err := filepath.Rel(prefix, path)
		if err != nil {
			rel = path
		}
		return entryLocation{fs: vol, rel: foldRel(rel)}
	}
	entryLocationsFunc = func(src, dst string) (entryLocation, entryLocation, bool) {
		return locate(src), locate(dst), true
	}
	t.Cleanup(func() { entryLocationsFunc = old })
}

// withTwoVolumeLocations installs entryLocationsFunc that reports src on volA
// and dst on volB, each at the folded position below prefix, as the same share
// reached through a mapped drive and a UNC path.
func withTwoVolumeLocations(t *testing.T, prefix string) {
	t.Helper()
	old := entryLocationsFunc
	entryLocationsFunc = func(src, dst string) (entryLocation, entryLocation, bool) {
		rel := func(path string) string {
			r, err := filepath.Rel(prefix, path)
			if err != nil {
				return foldRel(path)
			}
			return foldRel(r)
		}
		return entryLocation{fs: "y:", rel: rel(src)}, entryLocation{fs: `\\server\share`, rel: rel(dst)}, true
	}
	t.Cleanup(func() { entryLocationsFunc = old })
}

func TestZeroIDInodeEvidenceIgnored(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "b.txt")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	infoA, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	infoB, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}

	oldSame, oldUsable := sameInodeFunc, identityUsableFunc
	sameInodeFunc = func(os.FileInfo, os.FileInfo) bool { return true }
	identityUsableFunc = func(string) identityState { return identityStateUnusable }
	t.Cleanup(func() { sameInodeFunc, identityUsableFunc = oldSame, oldUsable })

	if sameInodeAt(a, a, infoA, nil) {
		t.Error("sameInodeAt with a nil stat = true")
	}
	if sameInodeAt(a, b, infoA, infoB) {
		t.Error("sameInodeAt trusted file identifiers the server reports as unusable")
	}
	identityUsableFunc = func(string) identityState { return identityStateUsable }
	if !sameInodeAt(a, b, infoA, infoB) {
		t.Error("sameInodeAt ignored usable file identifiers")
	}
}

func TestZeroIDEntryMatchPaths(t *testing.T) {
	dir := t.TempDir()
	withWeakIdentity(t, true)
	oldUsable := identityUsableFunc
	identityUsableFunc = func(string) identityState { return identityStateUnusable }
	t.Cleanup(func() { identityUsableFunc = oldUsable })

	t.Run("case folded", func(t *testing.T) {
		withFoldedLocations(t, dir, "share")
		src := filepath.Join(dir, "album", "foo.xmp")
		dst := filepath.Join(dir, "album", "FOO.XMP")
		m := entryMatchOf(src, dst, false)
		if !m.same || m.cross {
			t.Errorf("entryMatchOf(%q, %q) = %+v; want same", src, dst, m)
		}
	})
	t.Run("different names", func(t *testing.T) {
		withFoldedLocations(t, dir, "share")
		src := filepath.Join(dir, "album", "foo.xmp")
		dst := filepath.Join(dir, "album", "bar.xmp")
		if entryMatchOf(src, dst, false).same {
			t.Errorf("entryMatchOf(%q, %q) called different files one entry", src, dst)
		}
	})
	t.Run("same base different folders", func(t *testing.T) {
		withFoldedLocations(t, dir, "share")
		src := filepath.Join(dir, "one", "report.txt")
		dst := filepath.Join(dir, "two", "report.txt")
		if entryMatchOf(src, dst, false).same {
			t.Errorf("entryMatchOf(%q, %q) called different files one entry", src, dst)
		}
	})
	t.Run("mapped drive and UNC alias", func(t *testing.T) {
		withTwoVolumeLocations(t, dir)
		src := filepath.Join(dir, "album", "foo.xmp")
		dst := filepath.Join(dir, "album", "foo.xmp")
		m := entryMatchOf(src, dst, false)
		if !m.same || !m.cross {
			t.Errorf("entryMatchOf(%q, %q) = %+v; want same cross", src, dst, m)
		}
	})
	t.Run("mapped drive and UNC subfolder", func(t *testing.T) {
		withTwoVolumeLocations(t, dir)
		src := filepath.Join(dir, "photos", "a.jpg")
		dst := filepath.Join(dir, "a.jpg")
		m := entryMatchOf(src, dst, false)
		if !m.same || !m.cross {
			t.Errorf("entryMatchOf(%q, %q) = %+v; want same cross", src, dst, m)
		}
	})
}

func TestZeroIDReplace(t *testing.T) {
	withZeroIDShare(t)
	dir := t.TempDir()

	t.Run("existing destination replaced", func(t *testing.T) {
		src := filepath.Join(dir, ".fileflow-new")
		dst := filepath.Join(dir, "a02.xmp")
		if err := os.WriteFile(src, []byte("new sidecar"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("old sidecar"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Replace(src, dst); err != nil {
			t.Fatalf("Replace() error = %v; want success", err)
		}
		assertContents(t, dst, []byte("new sidecar"))
		assertGone(t, src)
	})
	t.Run("missing destination created", func(t *testing.T) {
		src := filepath.Join(dir, ".fileflow-new2")
		dst := filepath.Join(dir, "a03.xmp")
		if err := os.WriteFile(src, []byte("sidecar"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Replace(src, dst); err != nil {
			t.Fatalf("Replace() error = %v; want success", err)
		}
		assertContents(t, dst, []byte("sidecar"))
		assertGone(t, src)
	})
	t.Run("same path", func(t *testing.T) {
		path := filepath.Join(dir, "same.xmp")
		if err := os.WriteFile(path, []byte("only copy"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Replace(path, path); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Replace() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, path, []byte("only copy"))
	})
	t.Run("case-different spelling of same file", func(t *testing.T) {
		src := filepath.Join(dir, "One", "foo.xmp")
		dst := filepath.Join(dir, "One", "FOO.XMP")
		if err := os.MkdirAll(filepath.Dir(src), 0755); err != nil {
			t.Fatal(err)
		}
		withFoldedLocations(t, dir, "share")
		if err := os.WriteFile(src, []byte("only copy"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("only copy"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Replace(src, dst); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Replace() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, src, []byte("only copy"))
		assertContents(t, dst, []byte("only copy"))
	})
}

func TestZeroIDMove(t *testing.T) {
	withZeroIDShare(t)
	dir := t.TempDir()

	t.Run("missing destination", func(t *testing.T) {
		src := filepath.Join(dir, "m1.txt")
		dst := filepath.Join(dir, "m1-dst.txt")
		if err := os.WriteFile(src, []byte("payload"), 0644); err != nil {
			t.Fatal(err)
		}
		final, err := Move(src, dst)
		if err != nil {
			t.Fatalf("Move() error = %v; want success", err)
		}
		if final != dst {
			t.Errorf("Move() = %q; want %q", final, dst)
		}
		assertContents(t, dst, []byte("payload"))
		assertGone(t, src)
	})
	t.Run("existing different bytes", func(t *testing.T) {
		src := filepath.Join(dir, "m2.txt")
		dst := filepath.Join(dir, "m2-dst.txt")
		if err := os.WriteFile(src, []byte("source"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("destination"), 0644); err != nil {
			t.Fatal(err)
		}
		final, err := Move(src, dst)
		if err != nil {
			t.Fatalf("Move() error = %v; want success", err)
		}
		if final == dst {
			t.Fatalf("Move() = %q; want an available name beside %q", final, dst)
		}
		assertContents(t, dst, []byte("destination"))
		assertContents(t, final, []byte("source"))
		assertGone(t, src)
	})
	t.Run("existing identical bytes", func(t *testing.T) {
		src := filepath.Join(dir, "m3.txt")
		dst := filepath.Join(dir, "m3-dst.txt")
		for _, p := range []string{src, dst} {
			if err := os.WriteFile(p, []byte("same"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		final, err := Move(src, dst)
		if err != nil {
			t.Fatalf("Move() error = %v; want success", err)
		}
		if final != dst {
			t.Errorf("Move() = %q; want %q", final, dst)
		}
		assertContents(t, dst, []byte("same"))
		assertGone(t, src)
	})
	t.Run("same path", func(t *testing.T) {
		path := filepath.Join(dir, "m4.txt")
		if err := os.WriteFile(path, []byte("only copy"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Move(path, path); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, path, []byte("only copy"))
	})
	t.Run("case-different spelling of same file", func(t *testing.T) {
		one := filepath.Join(dir, "M5")
		two := filepath.Join(dir, "m5")
		src := filepath.Join(one, "foo.xmp")
		dst := filepath.Join(two, "FOO.XMP")
		for _, d := range []string{one, two} {
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatal(err)
			}
		}
		withFoldedLocations(t, dir, "share")
		for _, p := range []string{src, dst} {
			if err := os.WriteFile(p, []byte("only copy"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := Move(src, dst); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, src, []byte("only copy"))
		assertContents(t, dst, []byte("only copy"))
	})
}

func TestZeroIDRenameAndCopy(t *testing.T) {
	withZeroIDShare(t)
	dir := t.TempDir()

	t.Run("Rename existing different bytes", func(t *testing.T) {
		src := filepath.Join(dir, "r1.txt")
		dst := filepath.Join(dir, "r1-dst.txt")
		if err := os.WriteFile(src, []byte("source"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("destination"), 0644); err != nil {
			t.Fatal(err)
		}
		final, err := Rename(src, dst)
		if err != nil {
			t.Fatalf("Rename() error = %v; want success", err)
		}
		if final == dst {
			t.Fatalf("Rename() = %q; want an available name beside %q", final, dst)
		}
		assertContents(t, dst, []byte("destination"))
		assertContents(t, final, []byte("source"))
		assertGone(t, src)
	})
	t.Run("Rename identical bytes", func(t *testing.T) {
		src := filepath.Join(dir, "r2.txt")
		dst := filepath.Join(dir, "r2-dst.txt")
		for _, p := range []string{src, dst} {
			if err := os.WriteFile(p, []byte("same"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		final, err := Rename(src, dst)
		if err != nil {
			t.Fatalf("Rename() error = %v; want success", err)
		}
		if final != dst {
			t.Errorf("Rename() = %q; want %q", final, dst)
		}
		assertContents(t, dst, []byte("same"))
		assertGone(t, src)
	})
	t.Run("Copy existing different bytes", func(t *testing.T) {
		src := filepath.Join(dir, "c1.txt")
		dst := filepath.Join(dir, "c1-dst.txt")
		if err := os.WriteFile(src, []byte("source"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("destination"), 0644); err != nil {
			t.Fatal(err)
		}
		final, err := Copy(src, dst)
		if err != nil {
			t.Fatalf("Copy() error = %v; want success", err)
		}
		if final == dst {
			t.Fatalf("Copy() = %q; want an available name beside %q", final, dst)
		}
		assertContents(t, dst, []byte("destination"))
		assertContents(t, final, []byte("source"))
		assertContents(t, src, []byte("source"))
	})
	t.Run("Copy same path", func(t *testing.T) {
		path := filepath.Join(dir, "c2.txt")
		if err := os.WriteFile(path, []byte("only copy"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := Copy(path, path); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Copy() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, path, []byte("only copy"))
	})
}

func TestZeroIDVerifyAndRemove(t *testing.T) {
	withZeroIDShare(t)
	dir := t.TempDir()

	t.Run("VerifyCopy different identical files", func(t *testing.T) {
		src := filepath.Join(dir, "v1-src.bin")
		dst := filepath.Join(dir, "v1-dst.bin")
		for _, p := range []string{src, dst} {
			if err := os.WriteFile(p, []byte("payload"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if err := VerifyCopy(src, dst); err != nil {
			t.Fatalf("VerifyCopy() error = %v; want nil", err)
		}
	})
	t.Run("VerifyCopy same path", func(t *testing.T) {
		path := filepath.Join(dir, "v2.bin")
		if err := os.WriteFile(path, []byte("payload"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := VerifyCopy(path, path); !errors.Is(err, ErrContentMismatch) {
			t.Fatalf("VerifyCopy() error = %v; want %v", err, ErrContentMismatch)
		}
	})
	t.Run("RemoveVerified different identical files", func(t *testing.T) {
		src := filepath.Join(dir, "rv1-src.bin")
		dst := filepath.Join(dir, "rv1-dst.bin")
		for _, p := range []string{src, dst} {
			if err := os.WriteFile(p, []byte("payload"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if err := RemoveVerified(src, dst); err != nil {
			t.Fatalf("RemoveVerified() error = %v; want nil", err)
		}
		assertGone(t, src)
		assertContents(t, dst, []byte("payload"))
	})
	t.Run("RemoveVerified same path", func(t *testing.T) {
		path := filepath.Join(dir, "rv2.bin")
		if err := os.WriteFile(path, []byte("only copy"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := RemoveVerified(path, path); !errors.Is(err, ErrContentMismatch) {
			t.Fatalf("RemoveVerified() error = %v; want %v", err, ErrContentMismatch)
		}
		assertContents(t, path, []byte("only copy"))
	})
	t.Run("RemoveVerified case-different spelling", func(t *testing.T) {
		one := filepath.Join(dir, "rv3")
		two := filepath.Join(dir, "RV3")
		for _, d := range []string{one, two} {
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatal(err)
			}
		}
		src := filepath.Join(one, "foo.xmp")
		dst := filepath.Join(two, "FOO.XMP")
		withFoldedLocations(t, dir, "share")
		for _, p := range []string{src, dst} {
			if err := os.WriteFile(p, []byte("only copy"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if err := RemoveVerified(src, dst); !errors.Is(err, ErrContentMismatch) {
			t.Fatalf("RemoveVerified() error = %v; want %v", err, ErrContentMismatch)
		}
		assertContents(t, src, []byte("only copy"))
		assertContents(t, dst, []byte("only copy"))
	})
	t.Run("RemoveVerified two destinations one entry", func(t *testing.T) {
		one := filepath.Join(dir, "rv4")
		two := filepath.Join(dir, "RV4")
		for _, d := range []string{one, two} {
			if err := os.MkdirAll(d, 0755); err != nil {
				t.Fatal(err)
			}
		}
		src := filepath.Join(dir, "rv4-src.bin")
		dst1 := filepath.Join(one, "copy.bin")
		dst2 := filepath.Join(two, "COPY.BIN")
		withFoldedLocations(t, dir, "share")
		for _, p := range []string{src, dst1, dst2} {
			if err := os.WriteFile(p, []byte("payload"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if err := RemoveVerified(src, dst1, dst2); !errors.Is(err, ErrContentMismatch) {
			t.Fatalf("RemoveVerified() error = %v; want %v", err, ErrContentMismatch)
		}
		assertContents(t, src, []byte("payload"))
	})
}

func TestZeroIDVerifiedPrefix(t *testing.T) {
	withZeroIDShare(t)
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.bin")
	if err := os.WriteFile(srcPath, []byte("0123456789"), 0644); err != nil {
		t.Fatal(err)
	}
	srcFile, err := os.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcFile.Close() }()

	t.Run("same file", func(t *testing.T) {
		second, err := os.Open(srcPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = second.Close() }()
		if _, err := VerifiedPrefix(srcFile, second); !errors.Is(err, ErrContentMismatch) {
			t.Fatalf("VerifiedPrefix() error = %v; want %v", err, ErrContentMismatch)
		}
	})
	t.Run("different prefix file", func(t *testing.T) {
		prefixPath := filepath.Join(dir, "prefix.bin")
		if err := os.WriteFile(prefixPath, []byte("0123"), 0644); err != nil {
			t.Fatal(err)
		}
		prefix, err := os.Open(prefixPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = prefix.Close() }()
		n, err := VerifiedPrefix(srcFile, prefix)
		if err != nil || n != 4 {
			t.Fatalf("VerifiedPrefix() = %d, %v; want 4, nil", n, err)
		}
	})
	t.Run("symlink to same file", func(t *testing.T) {
		linkPath := filepath.Join(dir, "link.bin")
		if err := os.Symlink(srcPath, linkPath); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		link, err := os.Open(linkPath)
		if err != nil {
			t.Skipf("symlink target cannot be traversed on this host: %v", err)
		}
		defer func() { _ = link.Close() }()
		if _, err := VerifiedPrefix(srcFile, link); !errors.Is(err, ErrContentMismatch) {
			t.Fatalf("VerifiedPrefix() error = %v; want %v", err, ErrContentMismatch)
		}
	})
}

func TestZeroIDSameSnapshot(t *testing.T) {
	withZeroIDShare(t)
	dir := t.TempDir()
	one := filepath.Join(dir, "one.bin")
	two := filepath.Join(dir, "two.bin")
	for _, p := range []string{one, two} {
		if err := os.WriteFile(p, []byte("snapshot"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	infoOne, err := os.Stat(one)
	if err != nil {
		t.Fatal(err)
	}
	infoTwo, err := os.Stat(two)
	if err != nil {
		t.Fatal(err)
	}
	if !sameSnapshotAt(false, infoOne, infoOne) {
		t.Error("sameSnapshotAt of one path = false")
	}
	if sameSnapshotAt(false, nil, infoOne) || sameSnapshotAt(false, infoOne, nil) {
		t.Error("sameSnapshotAt with nil argument returned true")
	}
	earlier := infoOne.ModTime().Add(-time.Hour)
	if err := os.Chtimes(one, earlier, earlier); err != nil {
		t.Fatal(err)
	}
	infoOne, err = os.Stat(one)
	if err != nil {
		t.Fatal(err)
	}
	if sameSnapshotAt(false, infoOne, infoTwo) {
		t.Error("sameSnapshotAt treated files with different modification times as one")
	}
}

func TestZeroIDRemoveGuardConflicts(t *testing.T) {
	withZeroIDShare(t)
	dir := t.TempDir()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	claim := func(path, base string) *removeClaim {
		return &removeClaim{
			infos:  []os.FileInfo{info},
			bases:  []string{base},
			weak:   []bool{true},
			usable: []bool{false},
		}
	}
	a := claim(filepath.Join(dir, "a.txt"), "a.txt")
	b := claim(filepath.Join(dir, "b.txt"), "b.txt")
	if a.conflicts(b) {
		t.Error("claims on different names conflicted under unusable file identifiers")
	}
	alias := claim(filepath.Join(dir, "sub", "A.TXT"), "A.TXT")
	if !a.conflicts(alias) {
		t.Error("claims on one folded name did not conflict on a weak filesystem")
	}
}

func TestRemoveClaimProbesIdentityBeforeLock(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "b.txt")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	infoA, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	infoB, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}

	oldWeak, oldUsable, oldSame := identityWeakFunc, identityUsableFunc, sameInodeFunc
	t.Cleanup(func() {
		identityWeakFunc, identityUsableFunc, sameInodeFunc = oldWeak, oldUsable, oldSame
	})
	identityWeakFunc = func(string) identityState { return identityStateUsable }
	probes := 0
	identityUsableFunc = func(string) identityState {
		probes++
		if !removeClaimsMu.TryLock() {
			t.Error("identityUsableFunc called while removeClaimsMu is held")
			return identityStateUnknown
		}
		removeClaimsMu.Unlock()
		return identityStateUsable
	}
	sameInodeFunc = func(os.FileInfo, os.FileInfo) bool { return true }

	unlock, err := lockRemove(context.Background(), []string{a}, []os.FileInfo{infoA})
	if err != nil {
		t.Fatalf("lockRemove() error = %v", err)
	}
	defer unlock()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := lockRemove(canceled, []string{b}, []os.FileInfo{infoB}); !errors.Is(err, context.Canceled) {
		t.Fatalf("lockRemove(conflicting, canceled) error = %v; want %v", err, context.Canceled)
	}
	if probes != 2 {
		t.Errorf("identityUsableFunc probes = %d; want 2 (one per claim, before the mutex)", probes)
	}

	identityUsableFunc = func(string) identityState {
		t.Error("conflicts called identityUsableFunc under removeClaimsMu")
		return identityStateUsable
	}
	claim := func(info os.FileInfo, base string, usable bool) *removeClaim {
		return &removeClaim{
			infos:  []os.FileInfo{info},
			bases:  []string{base},
			weak:   []bool{false},
			usable: []bool{usable},
		}
	}
	if !claim(infoA, "a.txt", true).conflicts(claim(infoB, "b.txt", true)) {
		t.Error("claims with usable identifiers did not conflict on the same inode")
	}

	sameInodeFunc = func(os.FileInfo, os.FileInfo) bool {
		t.Error("conflicts called sameInodeFunc for unusable identifiers")
		return true
	}
	if claim(infoA, "a.txt", false).conflicts(claim(infoB, "b.txt", false)) {
		t.Error("claims with unusable identifiers conflicted on inode")
	}
}

// TestRemoveClaimUnknownIdentityConflictsOnInode checks that a probe error
// still serializes two claims on one file: unknown identity keeps comparing
// the settled inode evidence for conflicts.
func TestRemoveClaimUnknownIdentityConflictsOnInode(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "b.txt")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	infoA, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	infoB, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}

	oldWeak, oldUsable, oldSame := identityWeakFunc, identityUsableFunc, sameInodeFunc
	t.Cleanup(func() {
		identityWeakFunc, identityUsableFunc, sameInodeFunc = oldWeak, oldUsable, oldSame
	})
	identityWeakFunc = func(string) identityState { return identityStateUnknown }
	identityUsableFunc = func(string) identityState { return identityStateUnknown }
	sameInodeFunc = func(os.FileInfo, os.FileInfo) bool { return true }

	unlock, err := lockRemove(context.Background(), []string{a}, []os.FileInfo{infoA})
	if err != nil {
		t.Fatalf("lockRemove() error = %v", err)
	}
	defer unlock()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := lockRemove(canceled, []string{b}, []os.FileInfo{infoB}); !errors.Is(err, context.Canceled) {
		t.Fatalf("lockRemove(conflicting, canceled) error = %v; want %v", err, context.Canceled)
	}
}
