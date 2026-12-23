// Copyright © 2024 The FileFlow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build darwin

package fileflow

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// shareOldTime is the modification time a fixture starts at, so a writer can
// put the very same time back and leave the stat unchanged.
var shareOldTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.Local)

// shareBytes returns the fixture and the changed bytes: same size, one byte
// different in the middle.
func shareBytes() (old, fresh []byte) {
	old = bytes.Repeat([]byte("old bytes "), 6554)[:65536]
	fresh = bytes.Clone(old)
	fresh[len(fresh)/2] = 'X'
	return old, fresh
}

// shareOp is one call that deletes its source after reading it. dst gives the
// content the destination needs for the call to reach its delete: none for
// Move, other bytes for Replace, and the source's own bytes so that Rename and
// RemoveVerified have a copy to prove.
type shareOp struct {
	name string
	dst  func(old []byte) []byte
	run  func(src, dst string) error
}

var shareOps = []shareOp{
	{"Move", func([]byte) []byte { return nil }, func(src, dst string) error {
		_, err := (&Flow{}).Move(src, dst)
		return err
	}},
	{"Replace", func([]byte) []byte { return []byte("something else") }, func(src, dst string) error {
		_, err := (&Flow{}).Replace(src, dst)
		return err
	}},
	{"Rename", func(old []byte) []byte { return old }, func(src, dst string) error {
		_, err := (&Flow{}).Rename(src, dst)
		return err
	}},
	{"RemoveVerified", func(old []byte) []byte { return old }, func(src, dst string) error {
		return RemoveVerified(src, dst)
	}},
}

// shareRow makes one row's fixture: a source with the old bytes and the old
// time, and the destination content that row needs.
func shareRow(t *testing.T, root, otherRoot, name string, op shareOp, old []byte) (src, mounted, dst string) {
	t.Helper()
	src = filepath.Join(root, name)
	mounted = filepath.Join(otherRoot, name)
	dst = filepath.Join(t.TempDir(), "copy")
	if err := os.WriteFile(src, old, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(src, shareOldTime, shareOldTime); err != nil {
		t.Fatal(err)
	}
	if content := op.dst(old); content != nil {
		if err := os.WriteFile(dst, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return src, mounted, dst
}

// shareRoots makes a folder on the share and returns it with the same folder
// seen through the second mount.
func shareRoots(t *testing.T) (root, otherRoot string) {
	t.Helper()
	share := os.Getenv("FILEFLOW_TEST_SHARE")
	second := os.Getenv("FILEFLOW_TEST_SHARE_2")
	if share == "" || second == "" {
		t.Skip("FILEFLOW_TEST_SHARE and FILEFLOW_TEST_SHARE_2 not set")
	}
	root, err := os.MkdirTemp(share, "fileflow-cache-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Logf("removing share fixtures: %v", err)
		}
	})
	otherRoot = filepath.Join(second, filepath.Base(root))
	if info, err := os.Stat(otherRoot); err != nil || !info.IsDir() {
		t.Fatalf("%s is not the same folder as %s: %v, %v", second, share, info, err)
	}
	return root, otherRoot
}

// TestShareSaveBeforeDeleteKept is opt-in: set FILEFLOW_TEST_SHARE to a folder
// on a network share and FILEFLOW_TEST_SHARE_2 to a second mount of that same
// folder. It saves the source through the second mount in the last moment
// before the delete, once every byte was compared and the handles are closed,
// and requires each call to keep the saved source. It skips everywhere else.
func TestShareSaveBeforeDeleteKept(t *testing.T) {
	root, otherRoot := shareRoots(t)
	old, fresh := shareBytes()

	for _, op := range shareOps {
		t.Run(op.name, func(t *testing.T) {
			src, mounted, dst := shareRow(t, root, otherRoot, "save-"+op.name, op, old)
			save := func() {
				// A save closes the file it writes, so the delete must fail on
				// the proof, not on the file being busy.
				if err := os.WriteFile(mounted, fresh, 0o644); err != nil {
					t.Errorf("saving through the other mount: %v", err)
				}
			}
			oldRemove, oldVerified := testHookBeforeRemove, testHookBeforeVerifiedRemove
			t.Cleanup(func() {
				testHookBeforeRemove, testHookBeforeVerifiedRemove = oldRemove, oldVerified
			})
			testHookBeforeRemove = func(string) { save() }
			testHookBeforeVerifiedRemove = save

			if err := op.run(src, dst); !errors.Is(err, ErrContentMismatch) {
				t.Errorf("%s error = %v; want %v: the save landed before the delete", op.name, err, ErrContentMismatch)
			}
			if _, err := os.Lstat(src); err != nil {
				t.Fatalf("%s removed the saved source: %v", op.name, err)
			}
			assertContents(t, dst, old)
		})
	}
}

// TestShareOldBytesInMemory is opt-in the same way. An application reads the
// source once, for example to hash it, and that fills this machine's memory
// with the old bytes; the file then changes on the server, same size,
// old time put back. No call may remove the only name of the new bytes: each
// one either keeps the source or leaves the new bytes in the destination.
func TestShareOldBytesInMemory(t *testing.T) {
	root, otherRoot := shareRoots(t)
	old, fresh := shareBytes()

	for _, op := range shareOps {
		t.Run(op.name, func(t *testing.T) {
			for attempt := range 5 {
				src, mounted, dst := shareRow(t, root, otherRoot,
					fmt.Sprintf("old-%s-%d", op.name, attempt), op, old)
				if _, err := os.ReadFile(src); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(mounted, fresh, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(mounted, shareOldTime, shareOldTime); err != nil {
					t.Fatal(err)
				}
				// The change must be on the share before this proves
				// anything. Reading it through the other mount does not
				// disturb this one's memory.
				if got, err := os.ReadFile(mounted); err != nil || !bytes.Equal(got, fresh) {
					t.Fatalf("the other mount does not hold the new bytes: %v", err)
				}
				// The point of the test: this mount still answers with the old
				// bytes.
				if got, err := os.ReadFile(src); err == nil && bytes.Equal(got, fresh) {
					t.Logf("attempt %d: this mount already serves the new bytes", attempt)
					continue
				}

				_ = op.run(src, dst)
				if _, err := os.Lstat(src); err == nil {
					// Kept. Read the server's copy through the other mount,
					// because this one may still serve the old pages.
					if got, err := os.ReadFile(mounted); err != nil || !bytes.Equal(got, fresh) {
						t.Fatalf("the kept source does not hold the new bytes on the server: %v", err)
					}
					return
				}
				if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, fresh) {
					t.Fatalf("%s removed the source while the destination holds the old bytes (%v)", op.name, err)
				}
				return
			}
			t.Skip("this mount never held the old bytes while the file changed; nothing to catch here")
		})
	}
}
