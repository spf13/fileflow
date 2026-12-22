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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestShareSameFileKeepsSource is opt-in: set FILEFLOW_TEST_SHARE to a
// directory on a network share whose client reports a different inode number
// for the composed and decomposed spellings of one name. It skips everywhere
// else, and skips a share that identifies the two spellings as one file.
//
// It creates its fixtures in a fresh directory under the share and removes them
// afterwards. Nothing outside that directory is touched.
func TestShareSameFileKeepsSource(t *testing.T) {
	share := os.Getenv("FILEFLOW_TEST_SHARE")
	if share == "" {
		t.Skip("FILEFLOW_TEST_SHARE not set")
	}
	root, err := os.MkdirTemp(share, "fileflow-share-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Logf("removing share fixtures: %v", err)
		}
	})

	// Precondition: one file, two spellings, two inode numbers.
	probe := filepath.Join(root, "probe")
	if err := os.Mkdir(probe, 0755); err != nil {
		t.Fatal(err)
	}
	probeFile := filepath.Join(probe, nfcName)
	if err := os.WriteFile(probeFile, []byte("probe"), 0644); err != nil {
		t.Fatal(err)
	}
	composed, err := os.Lstat(probeFile)
	if err != nil {
		t.Fatal(err)
	}
	decomposed, err := os.Lstat(filepath.Join(probe, nfdName))
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(composed, decomposed) {
		t.Skipf("%s identifies the two spellings as one file; nothing to test", share)
	}
	if err := os.RemoveAll(probe); err != nil {
		t.Fatal(err)
	}

	// The data volume prefix reaches the same mounts by a path that is not a
	// symlink, so a Mac can test an alias prefix against the real share.
	aliasRoot := ""
	if strings.HasPrefix(root, "/Volumes/") {
		candidate := "/System/Volumes/Data" + root
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			aliasRoot = candidate
		}
	}

	data := []byte("only copy")
	fixture := func(name string) string {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	assertOneEntry := func(t *testing.T, dir string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("%s holds %d entries; want 1", dir, len(entries))
		}
	}
	write := func(t *testing.T, path string) {
		t.Helper()
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("Move", func(t *testing.T) {
		dir := fixture("move")
		src := filepath.Join(dir, nfcName)
		write(t, src)
		if _, err := Move(src, filepath.Join(dir, nfdName)); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, src, data)
		assertOneEntry(t, dir)
	})

	t.Run("Rename", func(t *testing.T) {
		dir := fixture("rename")
		src := filepath.Join(dir, nfcName)
		write(t, src)
		if _, err := Rename(src, filepath.Join(dir, nfdName)); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Rename() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, src, data)
		assertOneEntry(t, dir)
	})

	t.Run("MoveInParent", func(t *testing.T) {
		dir := fixture("parent")
		nested := filepath.Join(dir, "caf\u00e9")
		if err := os.Mkdir(nested, 0755); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(nested, "x.txt")
		write(t, src)
		if _, err := Move(src, filepath.Join(dir, "cafe\u0301", "x.txt")); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, src, data)
	})

	t.Run("RemoveVerified", func(t *testing.T) {
		dir := fixture("removeverified")
		src := filepath.Join(dir, nfcName)
		write(t, src)
		if err := RemoveVerified(src, filepath.Join(dir, nfdName)); !errors.Is(err, ErrContentMismatch) {
			t.Fatalf("RemoveVerified() error = %v; want %v", err, ErrContentMismatch)
		}
		assertContents(t, src, data)
		assertOneEntry(t, dir)
	})

	t.Run("SymlinkedParent", func(t *testing.T) {
		dir := fixture("symlink")
		real := filepath.Join(dir, "real")
		if err := os.Mkdir(real, 0755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link")
		if err := os.Symlink(real, link); err != nil {
			t.Skipf("symlinks unavailable on the share: %v", err)
		}
		src := filepath.Join(real, nfcName)
		write(t, src)
		if _, err := Move(src, filepath.Join(link, nfdName)); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, src, data)
	})

	t.Run("SecondPath", func(t *testing.T) {
		// The same share reached by another path must still be one entry.
		dir := fixture("secondpath")
		alias := dir + "-alias"
		if err := os.Symlink(dir, alias); err != nil {
			t.Skipf("symlinks unavailable on the share: %v", err)
		}
		src := filepath.Join(dir, nfcName)
		write(t, src)
		if _, err := Move(src, filepath.Join(alias, nfdName)); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, src, data)
	})

	t.Run("CaseOnly", func(t *testing.T) {
		dir := fixture("case")
		src := filepath.Join(dir, "Alpha.txt")
		write(t, src)
		if _, err := Move(src, filepath.Join(dir, "ALPHA.TXT")); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, src, data)
	})

	t.Run("AliasPrefix", func(t *testing.T) {
		if aliasRoot == "" {
			t.Skip("no non-symlink prefix to this share on this system")
		}
		dir := fixture("alias")
		src := filepath.Join(dir, nfcName)
		write(t, src)
		if _, err := Move(src, filepath.Join(aliasRoot, "alias", nfdName)); !errors.Is(err, ErrSameFile) {
			t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
		}
		assertContents(t, src, data)
		assertOneEntry(t, dir)
	})

	t.Run("SameNameDifferentFolders", func(t *testing.T) {
		dir := fixture("samename")
		one := filepath.Join(dir, "one")
		two := filepath.Join(dir, "two")
		for _, d := range []string{one, two} {
			if err := os.Mkdir(d, 0755); err != nil {
				t.Fatal(err)
			}
		}
		src := filepath.Join(one, "report.txt")
		dst := filepath.Join(two, "report.txt")
		if aliasRoot != "" {
			dst = filepath.Join(aliasRoot, "samename", "two", "report.txt")
		}
		write(t, src)
		write(t, dst)
		final, err := Move(src, dst)
		if err != nil {
			t.Fatalf("Move() error = %v; want nil", err)
		}
		if final != dst {
			t.Errorf("Move() = %q; want %q", final, dst)
		}
		assertGone(t, src)
		assertContents(t, dst, data)
	})

	t.Run("DuplicateDifferentNames", func(t *testing.T) {
		dir := fixture("duplicate")
		src := filepath.Join(dir, "a.txt")
		dst := filepath.Join(dir, "b.txt")
		write(t, src)
		write(t, dst)
		final, err := Move(src, dst)
		if err != nil {
			t.Fatalf("Move() error = %v; want nil", err)
		}
		if final != dst {
			t.Errorf("Move() = %q; want %q", final, dst)
		}
		assertGone(t, src)
		assertContents(t, dst, data)
	})

	// Re-read from the client after the share has had time to settle: the
	// source must still be there and hold its bytes.
	time.Sleep(2 * time.Second)
	for _, row := range []struct{ dir, name string }{
		{"move", nfcName},
		{"rename", nfcName},
		{"parent", filepath.Join("caf\u00e9", "x.txt")},
		{"removeverified", nfcName},
		{"symlink", filepath.Join("real", nfcName)},
		{"secondpath", nfcName},
		{"case", "Alpha.txt"},
		{"alias", nfcName},
	} {
		assertContents(t, filepath.Join(root, row.dir, row.name), data)
	}
}
