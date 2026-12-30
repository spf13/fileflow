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
	"strings"
	"testing"
)

// mountFixture models shares mounted at two places: a path under the returned
// root has the mount's name as its first element and the position on that share
// as the rest, so two mounts that expose different roots of one tree produce
// positions where one ends with the other.
func mountFixture(t *testing.T) (string, func(string) (entryLocation, bool)) {
	t.Helper()
	root := t.TempDir()
	locate := func(path string) (entryLocation, bool) {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return entryLocation{}, false
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) < 2 {
			return entryLocation{}, false
		}
		return entryLocation{fs: parts[0], rel: foldRel(filepath.Join(parts[1:]...))}, true
	}
	return root, locate
}

// mountTableFixture models the same two mounts as mountFixture, but builds each
// position the way mountRelative does on Linux and Windows: the mount table's
// root field, "/" here for a mount of the export's own root, joined with the
// position below the mount point.
func mountTableFixture(t *testing.T) (string, func(string) (entryLocation, bool)) {
	t.Helper()
	root, locate := mountFixture(t)
	return root, func(path string) (entryLocation, bool) {
		loc, ok := locate(path)
		if ok {
			loc.rel = mountTablePosition("/", "/"+loc.rel)
		}
		return loc, ok
	}
}

// withLocations replaces the location evidence and the weak classification, so
// tests can model two mounts of one share without mounting anything.
func withLocations(t *testing.T, weak func(string) bool, locate func(string) (entryLocation, bool)) {
	t.Helper()
	oldLoc, oldWeak, oldWeakFrom := entryLocationsFunc, identityWeakFunc, weakFromUsableFunc
	entryLocationsFunc = func(src, dst string) (entryLocation, entryLocation, bool) {
		a, okA := locate(src)
		b, okB := locate(dst)
		return a, b, okA && okB
	}
	identityWeakFunc = func(path string) identityState {
		if weak(path) {
			return identityStateUnusable
		}
		return identityStateUsable
	}
	weakFromUsableFunc = func(path string, _ identityState) identityState {
		if weak(path) {
			return identityStateUnusable
		}
		return identityStateUsable
	}
	t.Cleanup(func() {
		entryLocationsFunc, identityWeakFunc, weakFromUsableFunc = oldLoc, oldWeak, oldWeakFrom
	})
}

// mountFile writes data at root/mount/pos and returns the path.
func mountFile(t *testing.T, root, mount, pos string, data []byte) string {
	t.Helper()
	path := filepath.Join(root, mount, filepath.FromSlash(pos))
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// bothWeak classifies every path as a weak filesystem.
func bothWeak(string) bool { return true }

func TestMoveTwoMountsKeepsSource(t *testing.T) {
	data := []byte("only copy")
	tests := []struct {
		name           string
		srcPos, dstPos string
	}{
		{"same root", "photos/a.jpg", "photos/a.jpg"},
		{"subfolder", "photos/a.jpg", "a.jpg"},
		{"nfc and nfd", "photos/caf\u00e9.txt", "cafe\u0301.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, locate := mountFixture(t)
			withLocations(t, bothWeak, locate)
			src := mountFile(t, root, "A", tt.srcPos, data)
			dst := mountFile(t, root, "B", tt.dstPos, data)

			if _, err := Move(src, dst); !errors.Is(err, ErrSameFile) {
				t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
			}
			assertContents(t, src, data)
		})
	}
}

func TestRenameTwoMountsKeepsSource(t *testing.T) {
	root, locate := mountFixture(t)
	withLocations(t, bothWeak, locate)
	data := []byte("only copy")
	src := mountFile(t, root, "A", "photos/a.jpg", data)
	dst := mountFile(t, root, "B", "a.jpg", data)

	if _, err := Rename(src, dst); !errors.Is(err, ErrSameFile) {
		t.Fatalf("Rename() error = %v; want %v", err, ErrSameFile)
	}
	assertContents(t, src, data)
}

func TestReplaceTwoMountsKeepsIdenticalSource(t *testing.T) {
	root, locate := mountFixture(t)
	withLocations(t, bothWeak, locate)
	data := []byte("only copy")
	src := mountFile(t, root, "A", "photos/a.jpg", data)
	dst := mountFile(t, root, "B", "a.jpg", data)

	if _, err := Replace(src, dst); !errors.Is(err, ErrSameFile) {
		t.Fatalf("Replace() error = %v; want %v", err, ErrSameFile)
	}
	assertContents(t, src, data)
}

func TestRemoveVerifiedTwoMountsKeepsSource(t *testing.T) {
	root, locate := mountFixture(t)
	withLocations(t, bothWeak, locate)
	data := []byte("only copy")
	src := mountFile(t, root, "A", "photos/a.jpg", data)
	dst := mountFile(t, root, "B", "a.jpg", data)

	if err := RemoveVerified(src, dst); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified() error = %v; want %v", err, ErrContentMismatch)
	}
	assertContents(t, src, data)
}

// TestTwoMountsMountTableKeepsSource runs Move, Rename, and RemoveVerified with
// positions in the mount table's form, as Linux and Windows build them: one
// share exported at its root and at its photos folder, so "photos/a.jpg" through
// one mount and "a.jpg" through the other name one file.
func TestTwoMountsMountTableKeepsSource(t *testing.T) {
	tests := []struct {
		name string
		run  func(src, dst string) error
		want error
	}{
		{"Move", func(src, dst string) error { _, err := Move(src, dst); return err }, ErrSameFile},
		{"Rename", func(src, dst string) error { _, err := Rename(src, dst); return err }, ErrSameFile},
		{"RemoveVerified", func(src, dst string) error { return RemoveVerified(src, dst) }, ErrContentMismatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, locate := mountTableFixture(t)
			withLocations(t, bothWeak, locate)
			data := []byte("only copy")
			src := mountFile(t, root, "A", "photos/a.jpg", data)
			dst := mountFile(t, root, "B", "a.jpg", data)

			if err := tt.run(src, dst); !errors.Is(err, tt.want) {
				t.Errorf("%s() error = %v; want %v", tt.name, err, tt.want)
			}
			assertContents(t, src, data)
		})
	}
}

func TestMoveDifferentFoldersTwoMountsDedups(t *testing.T) {
	root, locate := mountFixture(t)
	withLocations(t, bothWeak, locate)
	data := []byte("duplicate")
	src := mountFile(t, root, "A", "one/report.txt", data)
	dst := mountFile(t, root, "B", "two/report.txt", data)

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

func TestMoveLocalToShareSamePositionDedups(t *testing.T) {
	// Only one side weak: the devices stay different, so a duplicate at the
	// same relative path on a share is still a duplicate.
	root, locate := mountFixture(t)
	withLocations(t, func(p string) bool { return strings.Contains(p, "share") }, locate)
	data := []byte("duplicate")
	src := mountFile(t, root, "local", "a.txt", data)
	dst := mountFile(t, root, "share", "a.txt", data)

	if _, err := Move(src, dst); err != nil {
		t.Fatalf("Move() error = %v; want nil", err)
	}
	assertGone(t, src)
	assertContents(t, dst, data)
}

func TestReplaceTwoMountsDifferentBytes(t *testing.T) {
	tests := []struct {
		name     string
		src, dst []byte
	}{
		{"different sizes", []byte("new content"), []byte("old")},
		{"same size", []byte("aaa"), []byte("bbb")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, locate := mountFixture(t)
			withLocations(t, bothWeak, locate)
			src := mountFile(t, root, "A", "photos/deck", tt.src)
			dst := mountFile(t, root, "B", "deck", tt.dst)

			final, err := Replace(src, dst)
			if err != nil || final != dst {
				t.Fatalf("Replace() = %q, %v; want %q, nil", final, err, dst)
			}
			assertGone(t, src)
			assertContents(t, dst, tt.src)
		})
	}
}

func TestRemoveVerifiedTwoDestinationsTwoMounts(t *testing.T) {
	root, locate := mountFixture(t)
	withLocations(t, bothWeak, locate)
	data := []byte("original bytes")
	src := mountFile(t, root, "A", "src/original.bin", data)
	dst1 := mountFile(t, root, "A", "copy/original.bin", data)
	dst2 := mountFile(t, root, "B", "copy/original.bin", data)

	if err := RemoveVerified(src, dst1, dst2); err != nil {
		t.Fatalf("RemoveVerified() error = %v; want nil", err)
	}
	assertGone(t, src)
	assertContents(t, dst1, data)
	assertContents(t, dst2, data)
}

func TestReplaceSymlinkToSourceOnWeakFilesystem(t *testing.T) {
	dir := t.TempDir()
	// The real location function, so the link's leaf is resolved the way a
	// share client resolves it; only the weak classification is injected.
	oldWeak, oldWeakFrom := identityWeakFunc, weakFromUsableFunc
	identityWeakFunc = func(string) identityState { return identityStateUnusable }
	weakFromUsableFunc = func(string, identityState) identityState { return identityStateUnusable }
	t.Cleanup(func() { identityWeakFunc, weakFromUsableFunc = oldWeak, oldWeakFrom })
	data := []byte("only copy")
	src := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(src, data, 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(src, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	// Replace replaces the link: the link is its own entry, never the file.
	final, err := Replace(src, link)
	if err != nil || final != link {
		t.Fatalf("Replace() = %q, %v; want %q, nil", final, err, link)
	}
	info, err := os.Lstat(link)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("destination is not a regular file after Replace: %v, %v", info, err)
	}
	assertContents(t, link, data)
	if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("source still exists after Replace: %v", err)
	}

	// Move, Rename, and RemoveVerified still protect the source.
	src2 := filepath.Join(dir, "second.txt")
	if err := os.WriteFile(src2, data, 0644); err != nil {
		t.Fatal(err)
	}
	link2 := filepath.Join(dir, "second-link.txt")
	if err := os.Symlink(src2, link2); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := Move(src2, link2); !errors.Is(err, ErrSameFile) {
		t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
	}
	if _, err := Rename(src2, link2); !errors.Is(err, ErrSameFile) {
		t.Fatalf("Rename() error = %v; want %v", err, ErrSameFile)
	}
	if err := RemoveVerified(src2, link2); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified() error = %v; want %v", err, ErrContentMismatch)
	}
	assertContents(t, src2, data)
}
