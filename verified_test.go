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
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// verifiedFixture writes data to dir/name and returns its path.
func verifiedFixture(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// assertGone fails when path still exists.
func assertGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s still exists (err %v)", path, err)
	}
}

// withVerifiedHooks installs test seams and restores them afterwards.
func withVerifiedHooks(t *testing.T, afterStat, beforeRemove func()) {
	t.Helper()
	testHookAfterVerifyStat = afterStat
	testHookBeforeVerifiedRemove = beforeRemove
	if testHookAfterVerifyStat == nil {
		testHookAfterVerifyStat = func() {}
	}
	if testHookBeforeVerifiedRemove == nil {
		testHookBeforeVerifiedRemove = func() {}
	}
	t.Cleanup(func() {
		testHookAfterVerifyStat = func() {}
		testHookBeforeVerifiedRemove = func() {}
	})
}

func TestRemoveVerified(t *testing.T) {
	dir := t.TempDir()
	data := []byte("original bytes")
	src := verifiedFixture(t, dir, "original", data)
	dst1 := verifiedFixture(t, dir, "copy", data)
	dst2 := verifiedFixture(t, dir, "backup", data)

	if err := RemoveVerified(src, dst1, dst2); err != nil {
		t.Fatalf("RemoveVerified: %v", err)
	}
	assertGone(t, src)
	assertContents(t, dst1, data)
	assertContents(t, dst2, data)
}

func TestRemoveVerifiedNoDests(t *testing.T) {
	dir := t.TempDir()
	src := verifiedFixture(t, dir, "original", []byte("x"))

	err := RemoveVerified(src)
	if !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified with no dests = %v; want ErrContentMismatch", err)
	}
	assertContents(t, src, []byte("x"))
}

func TestRemoveVerifiedSizeMismatch(t *testing.T) {
	dir := t.TempDir()
	src := verifiedFixture(t, dir, "original", []byte("longer"))
	dst := verifiedFixture(t, dir, "copy", []byte("short"))

	if err := RemoveVerified(src, dst); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified = %v; want ErrContentMismatch", err)
	}
	assertContents(t, src, []byte("longer"))
	assertContents(t, dst, []byte("short"))
}

func TestRemoveVerifiedByteMismatch(t *testing.T) {
	dir := t.TempDir()
	src := verifiedFixture(t, dir, "original", []byte("abcdef"))
	dst := verifiedFixture(t, dir, "copy", []byte("abcdeF"))

	if err := RemoveVerified(src, dst); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified = %v; want ErrContentMismatch", err)
	}
	assertContents(t, src, []byte("abcdef"))
}

func TestRemoveVerifiedEmptyFiles(t *testing.T) {
	dir := t.TempDir()
	src := verifiedFixture(t, dir, "original", nil)
	dst := verifiedFixture(t, dir, "copy", nil)

	if err := RemoveVerified(src, dst); err != nil {
		t.Fatalf("RemoveVerified of empty files: %v", err)
	}
	assertGone(t, src)
}

// setLaterModTime moves path's modification time a minute ahead, so that a
// same-size rewrite within one clock tick is still a visible change.
func setLaterModTime(t *testing.T, path string) {
	t.Helper()
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatalf("setting modification time: %v", err)
	}
}

func TestRemoveVerifiedSourceDrift(t *testing.T) {
	dir := t.TempDir()
	src := verifiedFixture(t, dir, "original", []byte("aaaa"))
	dst := verifiedFixture(t, dir, "copy", []byte("aaaa"))

	// Rewrite the source after it was proven, with the same size.
	withVerifiedHooks(t, nil, func() {
		if err := os.WriteFile(src, []byte("bbbb"), 0644); err != nil {
			t.Fatalf("mutating source: %v", err)
		}
		setLaterModTime(t, src)
	})

	if err := RemoveVerified(src, dst); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified after source drift = %v; want ErrContentMismatch", err)
	}
	assertContents(t, src, []byte("bbbb"))
}

func TestRemoveVerifiedDestDrift(t *testing.T) {
	dir := t.TempDir()
	src := verifiedFixture(t, dir, "original", []byte("aaaa"))
	dst := verifiedFixture(t, dir, "copy", []byte("aaaa"))

	withVerifiedHooks(t, nil, func() {
		if err := os.WriteFile(dst, []byte("bbbb"), 0644); err != nil {
			t.Fatalf("mutating destination: %v", err)
		}
		setLaterModTime(t, dst)
	})

	if err := RemoveVerified(src, dst); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified after dest drift = %v; want ErrContentMismatch", err)
	}
	assertContents(t, src, []byte("aaaa"))
}

func TestRemoveVerifiedChangedDuringCompare(t *testing.T) {
	dir := t.TempDir()
	src := verifiedFixture(t, dir, "original", []byte("aaaa"))
	dst := verifiedFixture(t, dir, "copy", []byte("aaaa"))

	// Grow the destination between the size check and the compare.
	withVerifiedHooks(t, func() {
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			t.Fatalf("opening destination: %v", err)
		}
		if _, err := f.Write([]byte("bbbb")); err != nil {
			t.Fatalf("appending: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("closing: %v", err)
		}
	}, nil)

	if err := RemoveVerified(src, dst); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified after mid-compare growth = %v; want ErrContentMismatch", err)
	}
	assertContents(t, src, []byte("aaaa"))
}

func TestRemoveVerifiedRefusesSameFile(t *testing.T) {
	dir := t.TempDir()
	data := []byte("only one copy")
	src := verifiedFixture(t, dir, "original", data)
	link := filepath.Join(dir, "hardlink")
	if err := os.Link(src, link); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}

	if err := RemoveVerified(src, link); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified with a hard link = %v; want ErrContentMismatch", err)
	}
	assertContents(t, src, data)
}

// TestProbeErrorOnDifferentNamesKeepsSource checks that an unreadable file
// identifier never authorizes removing src: entry matching treats the files as
// one, VerifyCopy refuses, and RemoveVerified leaves src in place. Both hard
// links (one file) and separate files (distinct identities unreadable) are
// covered.
func TestProbeErrorOnDifferentNamesKeepsSource(t *testing.T) {
	for _, tt := range []struct {
		name string
		link bool
	}{
		{"hard links", true},
		{"separate files", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			data := []byte("same bytes")
			alpha := verifiedFixture(t, dir, "alpha.txt", data)
			beta := verifiedFixture(t, dir, "beta.txt", data)
			if tt.link {
				if err := os.Remove(beta); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(alpha, beta); err != nil {
					t.Skipf("hard links unsupported: %v", err)
				}
			}
			oldUsable, oldUsableFile := identityUsableFunc, identityUsableFileFunc
			identityUsableFunc = func(string) identityState { return identityStateUnknown }
			identityUsableFileFunc = func(*os.File) (bool, identityState) {
				return true, identityStateUnknown
			}
			t.Cleanup(func() {
				identityUsableFunc, identityUsableFileFunc = oldUsable, oldUsableFile
			})

			infoAlpha, err := os.Stat(alpha)
			if err != nil {
				t.Fatal(err)
			}
			infoBeta, err := os.Stat(beta)
			if err != nil {
				t.Fatal(err)
			}
			if !sameEntryAtUsable(alpha, beta, infoAlpha, infoBeta, identityStateUnknown, identityStateUnknown) {
				t.Error("sameEntryAtUsable on a probe error = false; want true")
			}
			if err := VerifyCopy(alpha, beta); !errors.Is(err, ErrContentMismatch) {
				t.Errorf("VerifyCopy on a probe error = %v; want ErrContentMismatch", err)
			}
			if err := RemoveVerified(alpha, beta); !errors.Is(err, ErrContentMismatch) {
				t.Errorf("RemoveVerified on a probe error = %v; want ErrContentMismatch", err)
			}
			assertContents(t, alpha, data)
			assertContents(t, beta, data)
		})
	}
}

func TestRemoveVerifiedRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	data := []byte("symlinked")
	src := verifiedFixture(t, dir, "original", data)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(src, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	if err := RemoveVerified(src, link); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified with a symlink = %v; want ErrContentMismatch", err)
	}
	assertContents(t, src, data)
}

func TestRemoveVerifiedRefusesSymlinkSource(t *testing.T) {
	dir := t.TempDir()
	data := []byte("symlinked source")
	target := verifiedFixture(t, dir, "target", data)
	src := filepath.Join(dir, "original")
	if err := os.Symlink(target, src); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	dst := verifiedFixture(t, dir, "copy", data)

	if err := RemoveVerified(src, dst); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified with a symlink source = %v; want ErrContentMismatch", err)
	}
	assertContents(t, target, data)
}

func TestRemoveVerifiedRefusesDuplicateDests(t *testing.T) {
	dir := t.TempDir()
	data := []byte("one destination twice")
	src := verifiedFixture(t, dir, "original", data)
	dst := verifiedFixture(t, dir, "copy", data)
	link := filepath.Join(dir, "copy-link")
	if err := os.Link(dst, link); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}

	if err := RemoveVerified(src, dst, link); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified with duplicate dests = %v; want ErrContentMismatch", err)
	}
	assertContents(t, src, data)
}

func TestRemoveVerifiedMissingPaths(t *testing.T) {
	dir := t.TempDir()
	data := []byte("present")
	src := verifiedFixture(t, dir, "original", data)
	dst := verifiedFixture(t, dir, "copy", data)

	if err := RemoveVerified(filepath.Join(dir, "absent"), dst); !errors.Is(err, ErrContentMismatch) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RemoveVerified with a missing source = %v; want ErrContentMismatch and fs.ErrNotExist", err)
	}
	if err := RemoveVerified(src, filepath.Join(dir, "absent")); !errors.Is(err, ErrContentMismatch) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RemoveVerified with a missing destination = %v; want ErrContentMismatch and fs.ErrNotExist", err)
	}
	assertContents(t, src, data)
}

func TestRemoveVerifiedRefusesDirectoryDest(t *testing.T) {
	dir := t.TempDir()
	src := verifiedFixture(t, dir, "original", []byte("x"))
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0755); err != nil {
		t.Fatal(err)
	}

	if err := RemoveVerified(src, sub); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified with a directory dest = %v; want ErrContentMismatch", err)
	}
	assertContents(t, src, []byte("x"))
}

func TestRemoveVerifiedReportsRefusedDelete(t *testing.T) {
	dir := t.TempDir()
	data := []byte("undeletable")
	src := verifiedFixture(t, dir, "original", data)
	dst := verifiedFixture(t, t.TempDir(), "copy", data)

	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0755) })

	err := RemoveVerified(src, dst)
	if err == nil {
		t.Skip("filesystem allowed deleting from a read-only directory")
	}
	if !errors.Is(err, ErrNotRemoved) {
		t.Fatalf("RemoveVerified = %v; want ErrNotRemoved", err)
	}
}

func TestVerifyCopy(t *testing.T) {
	dir := t.TempDir()
	data := []byte("verified bytes")
	src := verifiedFixture(t, dir, "src", data)
	dst := verifiedFixture(t, dir, "dst", data)

	if err := VerifyCopy(src, dst); err != nil {
		t.Fatalf("VerifyCopy: %v", err)
	}

	if err := os.WriteFile(dst, []byte("verified byteS"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := VerifyCopy(src, dst); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("VerifyCopy of different bytes = %v; want ErrContentMismatch", err)
	}
}

// TestCompareBytes covers the sizes around one chunk: equal files match with no
// extra read, and a difference in the last byte or a missing one is an error.
func TestCompareBytes(t *testing.T) {
	for _, tt := range []struct{ size, calls int }{
		{0, 0},
		{1, 1},
		{4096, 1},
		{verifyChunkSize - 1, 1},
		{verifyChunkSize, 1},
		{verifyChunkSize + 1, 2},
		{3 * verifyChunkSize, 3},
	} {
		t.Run(strconv.Itoa(tt.size), func(t *testing.T) {
			data := bytes.Repeat([]byte("0123456789a"), tt.size/11+1)[:tt.size]
			a := &countingReader{r: bytes.NewReader(data)}
			b := &countingReader{r: bytes.NewReader(data)}
			if err := compareBytes(a, b, int64(tt.size)); err != nil {
				t.Fatalf("compareBytes() of equal bytes: %v", err)
			}
			if a.calls != tt.calls || b.calls != tt.calls {
				t.Errorf("read calls = %d and %d; want %d each", a.calls, b.calls, tt.calls)
			}
			if tt.size == 0 {
				return
			}
			other := bytes.Clone(data)
			other[tt.size-1] ^= 0xff
			if err := compareBytes(bytes.NewReader(data), bytes.NewReader(other), int64(tt.size)); !errors.Is(err, ErrContentMismatch) {
				t.Errorf("compareBytes() with a different last byte = %v; want ErrContentMismatch", err)
			}
			if err := compareBytes(bytes.NewReader(data), bytes.NewReader(data[:tt.size-1]), int64(tt.size)); err == nil {
				t.Error("compareBytes() with a short second reader = nil; want an error")
			}
		})
	}
}

func TestVerifyCopyRefusesSameFile(t *testing.T) {
	dir := t.TempDir()
	src := verifiedFixture(t, dir, "src", []byte("same"))
	if err := VerifyCopy(src, src); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("VerifyCopy of one file twice = %v; want ErrContentMismatch", err)
	}
}

func TestVerifyCopyRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	data := []byte("symlink")
	src := verifiedFixture(t, dir, "src", data)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(src, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	if err := VerifyCopy(src, link); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("VerifyCopy through a symlink = %v; want ErrContentMismatch", err)
	}
}

func TestVerifiedPrefix(t *testing.T) {
	dir := t.TempDir()
	data := []byte("0123456789")

	open := func(name string, content []byte) *os.File {
		t.Helper()
		f, err := os.Open(verifiedFixture(t, dir, name, content))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		return f
	}

	src := open("src", data)

	if n, err := VerifiedPrefix(src, open("full", data)); err != nil || n != int64(len(data)) {
		t.Errorf("full-length prefix = %d, %v; want %d, nil", n, err, len(data))
	}
	if n, err := VerifiedPrefix(src, open("partial", data[:4])); err != nil || n != 4 {
		t.Errorf("partial prefix = %d, %v; want 4, nil", n, err)
	}
	if n, err := VerifiedPrefix(src, open("empty", nil)); err != nil || n != 0 {
		t.Errorf("empty prefix = %d, %v; want 0, nil", n, err)
	}
	if _, err := VerifiedPrefix(src, open("wrong", []byte("0123x"))); !errors.Is(err, ErrContentMismatch) {
		t.Errorf("mismatched prefix = %v; want ErrContentMismatch", err)
	}
	if _, err := VerifiedPrefix(src, open("longer", append(append([]byte{}, data...), 'x'))); !errors.Is(err, ErrContentMismatch) {
		t.Errorf("longer destination = %v; want ErrContentMismatch", err)
	}
	if _, err := VerifiedPrefix(src, src); !errors.Is(err, ErrContentMismatch) {
		t.Errorf("same file = %v; want ErrContentMismatch", err)
	}
}

func TestSameSnapshot(t *testing.T) {
	dir := t.TempDir()
	data := []byte("snapshot")
	info, err := os.Stat(verifiedFixture(t, dir, "one", data))
	if err != nil {
		t.Fatal(err)
	}
	if !SameSnapshot(info, info) {
		t.Error("SameSnapshot of one stat = false")
	}

	// Two distinct files, even with equal content and size, are not one
	// snapshot.
	other, err := os.Stat(verifiedFixture(t, dir, "two", data))
	if err != nil {
		t.Fatal(err)
	}
	if SameSnapshot(info, other) {
		t.Error("SameSnapshot treated two files as one")
	}
	if SameSnapshot(nil, info) || SameSnapshot(info, nil) || SameSnapshot(nil, nil) {
		t.Error("SameSnapshot with nil argument returned true")
	}
}

// TestSameSnapshotAtFallsBackOnlyForUnusableIDs covers the two sides of the
// snapshot check: usable identifiers must keep two distinct files of equal size
// and modification time apart, and unusable identifiers must fall back to size
// and time instead of trusting os.SameFile.
func TestSameSnapshotAtFallsBackOnlyForUnusableIDs(t *testing.T) {
	dir := t.TempDir()
	a := verifiedFixture(t, dir, "a", []byte("aaaa"))
	b := verifiedFixture(t, dir, "b", []byte("bbbb"))
	at := time.Unix(1700000000, 0)
	for _, p := range []string{a, b} {
		if err := os.Chtimes(p, at, at); err != nil {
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
	if sameSnapshotAt(true, infoA, infoB) {
		t.Error("sameSnapshotAt with usable identifiers treated two files as one")
	}
	if !sameSnapshotAt(false, infoA, infoB) {
		t.Error("sameSnapshotAt with unusable identifiers did not compare size and time")
	}
}

func TestRemoveVerifiedPostProofRemovalPreservesCause(t *testing.T) {
	dir := t.TempDir()
	src := verifiedFixture(t, dir, "original", []byte("aaaa"))
	dst := verifiedFixture(t, dir, "copy", []byte("aaaa"))

	withVerifiedHooks(t, nil, func() {
		if err := os.Remove(dst); err != nil {
			t.Fatalf("removing destination: %v", err)
		}
	})

	err := RemoveVerified(src, dst)
	if !errors.Is(err, ErrContentMismatch) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("RemoveVerified after post-proof removal = %v; want ErrContentMismatch wrapping fs.ErrNotExist", err)
	}
	assertContents(t, src, []byte("aaaa"))
}

func TestVerifiedPrefixEdgeCases(t *testing.T) {
	dir := t.TempDir()
	srcPath := verifiedFixture(t, dir, "src", []byte("0123456789"))
	dstPath := verifiedFixture(t, dir, "dst", []byte("0123"))

	src, err := os.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Close() }()

	if _, err := VerifiedPrefix(nil, src); !errors.Is(err, ErrContentMismatch) || !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("VerifiedPrefix(nil, src) = %v; want ErrContentMismatch wrapping fs.ErrInvalid", err)
	}
	if _, err := VerifiedPrefix(src, nil); !errors.Is(err, ErrContentMismatch) || !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("VerifiedPrefix(src, nil) = %v; want ErrContentMismatch wrapping fs.ErrInvalid", err)
	}

	// Closed file returns ErrContentMismatch wrapping fs.ErrClosed, except on
	// Windows, where a closed handle reports ERROR_INVALID_HANDLE untranslated.
	closedFile, err := os.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = closedFile.Close()
	closedErr := error(os.ErrClosed)
	if runtime.GOOS == "windows" {
		closedErr = syscall.Errno(6) // ERROR_INVALID_HANDLE
	}
	if _, err := VerifiedPrefix(src, closedFile); !errors.Is(err, ErrContentMismatch) || !errors.Is(err, closedErr) {
		t.Errorf("VerifiedPrefix(src, closed) = %v; want ErrContentMismatch wrapping %v", err, closedErr)
	}

	// Non-regular directory file handle is rejected with ErrContentMismatch.
	dirHandle, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dirHandle.Close() }()
	if _, err := VerifiedPrefix(src, dirHandle); !errors.Is(err, ErrContentMismatch) {
		t.Errorf("VerifiedPrefix(src, dir) = %v; want ErrContentMismatch", err)
	}

	// VerifiedPrefix reads by offset and must not disturb either file's cursor.
	dst, err := os.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dst.Close() }()
	if _, err := src.Seek(3, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := dst.Seek(2, 0); err != nil {
		t.Fatal(err)
	}
	n, err := VerifiedPrefix(src, dst)
	if err != nil || n != 4 {
		t.Fatalf("VerifiedPrefix = %d, %v; want 4, nil", n, err)
	}
	srcOff, err := src.Seek(0, 1)
	if err != nil || srcOff != 3 {
		t.Errorf("src cursor moved to %d (err %v); want 3", srcOff, err)
	}
	dstOff, err := dst.Seek(0, 1)
	if err != nil || dstOff != 2 {
		t.Errorf("dst cursor moved to %d (err %v); want 2", dstOff, err)
	}
}

func TestRemoveVerifiedSourceDriftBetweenProofs(t *testing.T) {
	dir := t.TempDir()
	old := []byte("aaaa")
	src := verifiedFixture(t, dir, "original", old)
	dst1 := verifiedFixture(t, dir, "copy1", old)
	dst2 := verifiedFixture(t, dir, "copy2", []byte("bbbb"))

	// Both proofs pass on their own: dst1 matches the old bytes and dst2 the
	// rewritten ones. Only the guard between proofs keeps src.
	proofs := 0
	original := proveCopyFunc
	proveCopyFunc = func(srcPath, destPath string) (os.FileInfo, os.FileInfo, bool, error) {
		s, d, usable, err := original(srcPath, destPath)
		if err != nil {
			return s, d, usable, err
		}
		if proofs++; proofs == 1 {
			if err := os.WriteFile(src, []byte("bbbb"), 0o644); err != nil {
				t.Fatalf("rewriting source: %v", err)
			}
			// A distinct mtime keeps the drift visible on filesystems with
			// coarse timestamps.
			now := time.Now().Add(time.Minute)
			if err := os.Chtimes(src, now, now); err != nil {
				t.Fatalf("setting source time: %v", err)
			}
		}
		return s, d, usable, err
	}
	t.Cleanup(func() { proveCopyFunc = original })

	if err := RemoveVerified(src, dst1, dst2); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified with source drift between proofs = %v; want ErrContentMismatch", err)
	}
	assertContents(t, src, []byte("bbbb"))
}

// TestRemoveVerifiedOpposite proves two identical files against each other in
// both directions at once: at most one call may delete, and the other keeps its
// source.
func TestRemoveVerifiedOpposite(t *testing.T) {
	bothGone, bothOK := oppositeRounds(t, 8<<20, 50, 0, func(src, dst string) error {
		return RemoveVerified(src, dst)
	})
	if bothGone > 0 {
		t.Fatalf("both copies gone in %d of 50 rounds; both calls returned nil in %d", bothGone, bothOK)
	}
}

// TestMoveByCopyRemoveVerifiedBetweenPublishAndRemove removes the published
// copy with RemoveVerified while the cross-filesystem move still holds its
// source: the move must win, so a copy survives.
func TestMoveByCopyRemoveVerifiedBetweenPublishAndRemove(t *testing.T) {
	testCopyAgainstVerified(t, func(src, dst string) error {
		var f Flow
		r, err := f.moveByCopy(context.Background(), src, dst)
		if err != nil {
			return err
		}
		if r.Path != dst {
			t.Errorf("moveByCopy path = %q; want %q", r.Path, dst)
		}
		return nil
	})
}

// TestReplaceByCopyRemoveVerifiedBetweenPublishAndRemove is the same race on
// Replace's cross-filesystem path.
func TestReplaceByCopyRemoveVerifiedBetweenPublishAndRemove(t *testing.T) {
	testCopyAgainstVerified(t, func(src, dst string) error {
		if _, err := new(Flow).replaceByCopy(src, dst); err != nil {
			return err
		}
		return nil
	})
}

// testCopyAgainstVerified runs copyTo(src, dst) with its removal held, starts
// RemoveVerified(dst, src) during that window, and checks that the copy
// survives.
func testCopyAgainstVerified(t *testing.T, copyTo func(src, dst string) error) {
	t.Helper()
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
	data := raceData(8 << 10)
	writeFixture(t, src, data)

	entered, release := holdRemoval(t, src)
	copied := make(chan error, 1)
	go func() { copied <- copyTo(src, dst) }()
	<-entered

	verified := make(chan error, 1)
	go func() { verified <- RemoveVerified(dst, src) }()
	select {
	case err := <-verified:
		t.Fatalf("RemoveVerified finished while the copy held its removal: %v", err)
	case <-time.After(2 * time.Second):
	}
	close(release)
	if err := <-copied; err != nil {
		t.Fatalf("the copy = %v; want nil", err)
	}
	if err := <-verified; !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified against a deleted destination = %v; want ErrContentMismatch", err)
	}
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the published copy = %q, %v; want %d bytes", got, err, len(data))
	}
	if !gone(src) {
		t.Fatal("the copy did not delete its source")
	}
}

// TestMoveAgainstRemoveVerified moves a and verifies b at the same time: the
// losing call keeps its source because the other proof deleted it.
func TestMoveAgainstRemoveVerified(t *testing.T) {
	dir := t.TempDir()
	data := raceData(8 << 10)
	a, b := filepath.Join(dir, "a.bin"), filepath.Join(dir, "b.bin")
	writeFixture(t, a, data)
	writeFixture(t, b, data)

	entered, release := holdRemoval(t, a)
	first := make(chan error, 1)
	go func() {
		_, err := Move(a, b)
		first <- err
	}()
	<-entered

	verified := make(chan error, 1)
	go func() { verified <- RemoveVerified(b, a) }()
	select {
	case err := <-verified:
		t.Fatalf("RemoveVerified finished while the move held its removal: %v", err)
	case <-time.After(2 * time.Second):
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("Move(a, b) = %v; want nil", err)
	}
	if err := <-verified; !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified against a deleted destination = %v; want ErrContentMismatch", err)
	}
	if got := readFixture(t, b); !bytes.Equal(got, data) {
		t.Fatal("the surviving copy lost bytes")
	}
}
