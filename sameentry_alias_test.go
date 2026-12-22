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
	"testing"
)

// TestSameFileAliasPrefix is opt-in: set FILEFLOW_TEST_ALIAS_SRC and
// FILEFLOW_TEST_ALIAS_DST to two prefixes that reach one directory through a
// route that is not a symlink (a bind mount, the data volume prefix of a mount).
// The weak identity evidence is injected, so this runs on a local filesystem
// and needs no share.
//
// It creates two files in the source directory and removes them afterwards.
func TestSameFileAliasPrefix(t *testing.T) {
	srcDir := os.Getenv("FILEFLOW_TEST_ALIAS_SRC")
	dstDir := os.Getenv("FILEFLOW_TEST_ALIAS_DST")
	if srcDir == "" || dstDir == "" {
		t.Skip("FILEFLOW_TEST_ALIAS_SRC and FILEFLOW_TEST_ALIAS_DST not set")
	}
	withSimulatedShare(t)

	// Both spellings, so the destination exists on a filesystem that keeps
	// them as two files as well as on one that treats them as one.
	data := []byte("only copy")
	for _, name := range []string{nfcName, nfdName} {
		p := filepath.Join(srcDir, name)
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(p) })
	}
	src := filepath.Join(srcDir, nfcName)
	dst := filepath.Join(dstDir, nfdName)

	if _, err := Move(src, dst); !errors.Is(err, ErrSameFile) {
		t.Fatalf("Move() error = %v; want %v", err, ErrSameFile)
	}
	assertContents(t, src, data)

	second := filepath.Join(srcDir, "second.txt")
	if err := os.WriteFile(second, data, 0644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(second) })
	if err := RemoveVerified(second, filepath.Join(dstDir, "second.txt")); !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("RemoveVerified() error = %v; want %v", err, ErrContentMismatch)
	}
	assertContents(t, second, data)
}
