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
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

const (
	whenBeforePublishing = "before-publishing"
	whenBeforeDeleting   = "before-deleting"
)

// sourceMutation changes a source file in place while a move is in flight and
// returns the bytes it leaves behind.
type sourceMutation struct {
	name  string
	apply func(t *testing.T, path string) []byte
}

// sourceMutations are the three ways a source can change between the read and
// the delete: more bytes, a same-size rewrite with a new time, and a different
// file at the same name.
var sourceMutations = []sourceMutation{
	{"append", func(t *testing.T, path string) []byte {
		t.Helper()
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(" appended")); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return readFixture(t, path)
	}},
	{"rewrite-same-size-new-time", func(t *testing.T, path string) []byte {
		t.Helper()
		data := readFixture(t, path)
		for i := range data {
			data[i] ^= 0xff
		}
		writeFixture(t, path, data)
		later := time.Now().Add(2 * time.Hour)
		if err := os.Chtimes(path, later, later); err != nil {
			t.Fatal(err)
		}
		return data
	}},
	{"other-file-renamed-onto-source", func(t *testing.T, path string) []byte {
		t.Helper()
		other := path + ".other"
		writeFixture(t, other, []byte("a different file"))
		if err := os.Rename(other, path); err != nil {
			t.Fatal(err)
		}
		return readFixture(t, path)
	}},
}

// sourceOp is an operation that copies a source and then deletes it, reached
// through its unexported single-filesystem entry point so the copy path runs
// on every platform.
type sourceOp struct {
	name string
	// dstExists says dst holds other content before the operation, which
	// Replace overwrites and Move avoids by resolving another name.
	dstExists bool
	run       func(f *Flow, src, dst string) (string, error)
}

func crossDeviceSourceOps() []sourceOp {
	return []sourceOp{
		{"Move", false, func(f *Flow, src, dst string) (string, error) {
			return f.fileMove(context.Background(), src, dst)
		}},
		{"Replace", true, func(f *Flow, src, dst string) (string, error) {
			return f.replaceByCopy(src, dst)
		}},
	}
}

// sourceFixture puts src and, when the operation needs it, dst in separate
// directories and returns both with the source's content.
func sourceFixture(t *testing.T, op sourceOp) (src, dst string, source []byte) {
	t.Helper()
	srcDir, dstDir := t.TempDir(), t.TempDir()
	src = filepath.Join(srcDir, "src.bin")
	dst = filepath.Join(dstDir, "dst.bin")
	source = []byte("source payload")
	writeFixture(t, src, source)
	if op.dstExists {
		writeFixture(t, dst, []byte("old destination"))
	}
	return src, dst, source
}

// assertNoTempFiles fails when a staging file is left in any of dirs.
func assertNoTempFiles(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		temps, err := filepath.Glob(filepath.Join(dir, ".fileflow-*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(temps) != 0 {
			t.Errorf("staging files left in %q: %v", dir, temps)
		}
	}
}

// TestSourceChangeDuringMove changes the source once the copy is staged, and
// again right before the delete. Nothing is published in the first case; in the
// second the destination is committed and the source is kept.
func TestSourceChangeDuringMove(t *testing.T) {
	for _, op := range crossDeviceSourceOps() {
		for _, verify := range []bool{false, true} {
			for _, m := range sourceMutations {
				for _, when := range []string{whenBeforePublishing, whenBeforeDeleting} {
					t.Run(fmt.Sprintf("%s/%s/verify=%v/%s", op.name, m.name, verify, when), func(t *testing.T) {
						if runtime.GOOS == "windows" && when == whenBeforePublishing && m.name == "other-file-renamed-onto-source" {
							t.Skip("Windows cannot rename over the source while the copy still holds it open")
						}
						src, dst, source := sourceFixture(t, op)
						var mutated []byte
						switch when {
						case whenBeforePublishing:
							setHook(t, &testHookAfterStaging, func(path, _ string) { mutated = m.apply(t, path) })
						case whenBeforeDeleting:
							setHook(t, &testHookBeforeRemove, func(path string) { mutated = m.apply(t, path) })
						}
						f := Flow{Verify: verify}
						final, err := op.run(&f, src, dst)
						if mutated == nil {
							t.Fatalf("the %s seam did not run", when)
						}
						if !errors.Is(err, ErrContentMismatch) {
							t.Fatalf("%s = %q, %v; want an error matching ErrContentMismatch", op.name, final, err)
						}
						switch when {
						case whenBeforePublishing:
							if final != "" {
								t.Errorf("%s returned path %q; want no path when nothing was published", op.name, final)
							}
							var moveErr *ErrFailedMovingFile
							if !errors.As(err, &moveErr) {
								t.Errorf("%s error %v is not *ErrFailedMovingFile", op.name, err)
							}
							if op.dstExists {
								assertContents(t, dst, []byte("old destination"))
							} else if _, statErr := os.Lstat(dst); !errors.Is(statErr, fs.ErrNotExist) {
								t.Errorf("destination %q was touched before the copy was published", dst)
							}
						case whenBeforeDeleting:
							if final != dst {
								t.Errorf("%s returned path %q; want the committed destination %q", op.name, final, dst)
							}
							var removeErr *ErrFailedRemovingOriginal
							if !errors.As(err, &removeErr) {
								t.Errorf("%s error %v is not *ErrFailedRemovingOriginal", op.name, err)
							} else if removeErr.File != src {
								t.Errorf("error names %q; want the kept source %q", removeErr.File, src)
							}
							assertContents(t, dst, source)
						}
						assertContents(t, src, mutated)
						assertNoTempFiles(t, filepath.Dir(src), filepath.Dir(dst))
					})
				}
			}
		}
	}
}

// TestSourceUnchangedIsDeleted keeps the happy path honest: with both checks
// in place an unchanged source is still deleted.
func TestSourceUnchangedIsDeleted(t *testing.T) {
	setHook(t, &testHookAfterStaging, func(string, string) {})
	setHook(t, &testHookBeforeRemove, func(string) {})
	for _, op := range crossDeviceSourceOps() {
		t.Run(op.name, func(t *testing.T) {
			src, dst, source := sourceFixture(t, op)
			final, err := op.run(&Flow{}, src, dst)
			if err != nil || final != dst {
				t.Fatalf("%s = %q, %v; want %q, nil", op.name, final, err, dst)
			}
			if _, statErr := os.Stat(src); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("unchanged source still exists: %v", statErr)
			}
			assertContents(t, dst, source)
			assertNoTempFiles(t, filepath.Dir(src), filepath.Dir(dst))
		})
	}
}

// TestIdenticalDestinationChangedSourceKept covers deduplication, which reads
// the source but does not copy it: a changed source is kept and its path is
// returned. MoveCopy is the copy path of a move, Rename and Move the rename.
func TestIdenticalDestinationChangedSourceKept(t *testing.T) {
	cases := []struct {
		name string
		run  func(f *Flow, src, dst string) (string, error)
	}{
		{"Rename", func(f *Flow, src, dst string) (string, error) { return f.Rename(src, dst) }},
		{"Move", func(f *Flow, src, dst string) (string, error) { return f.Move(src, dst) }},
		{"MoveCopy", func(f *Flow, src, dst string) (string, error) {
			return f.fileMove(context.Background(), src, dst)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
			payload := []byte("identical payload")
			writeFixture(t, src, payload)
			writeFixture(t, dst, payload)
			var mutated []byte
			setHook(t, &testHookBeforeRemove, func(path string) {
				mutated = append(readFixture(t, path), []byte(" later")...)
				writeFixture(t, path, mutated)
			})
			final, err := c.run(&Flow{}, src, dst)
			if mutated == nil {
				t.Fatal("the before-deleting seam did not run")
			}
			if !errors.Is(err, ErrContentMismatch) {
				t.Fatalf("%s = %q, %v; want an error matching ErrContentMismatch", c.name, final, err)
			}
			var removeErr *ErrFailedRemovingOriginal
			if !errors.As(err, &removeErr) {
				t.Errorf("%s error %v is not *ErrFailedRemovingOriginal", c.name, err)
			}
			if final != dst {
				t.Errorf("%s returned %q; want %q", c.name, final, dst)
			}
			assertContents(t, src, mutated)
			assertContents(t, dst, payload)
		})
	}
}

// TestIdenticalDestinationUnchangedSourceDeleted is the deduplication happy
// path behind the same seam.
func TestIdenticalDestinationUnchangedSourceDeleted(t *testing.T) {
	setHook(t, &testHookBeforeRemove, func(string) {})
	for _, c := range []struct {
		name string
		run  func(f *Flow, src, dst string) (string, error)
	}{
		{"Rename", func(f *Flow, src, dst string) (string, error) { return f.Rename(src, dst) }},
		{"Move", func(f *Flow, src, dst string) (string, error) { return f.Move(src, dst) }},
		{"MoveCopy", func(f *Flow, src, dst string) (string, error) {
			return f.fileMove(context.Background(), src, dst)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
			payload := []byte("identical payload")
			writeFixture(t, src, payload)
			writeFixture(t, dst, payload)
			final, err := c.run(&Flow{}, src, dst)
			if err != nil || final != dst {
				t.Fatalf("%s = %q, %v; want %q, nil", c.name, final, err, dst)
			}
			if _, statErr := os.Stat(src); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("unchanged source still exists: %v", statErr)
			}
			assertContents(t, dst, payload)
		})
	}
}

// TestSourceWithUnusualTimeMoves makes sure the check compares the times it
// read, not a zero value: a future time and a time before 1970 both move.
func TestSourceWithUnusualTimeMoves(t *testing.T) {
	times := []struct {
		name string
		when time.Time
	}{
		{"future", time.Now().Add(24 * time.Hour)},
		{"before-1970", time.Date(1969, 7, 20, 12, 0, 0, 0, time.UTC)},
	}
	for _, op := range crossDeviceSourceOps() {
		for _, tc := range times {
			t.Run(op.name+"/"+tc.name, func(t *testing.T) {
				src, dst, source := sourceFixture(t, op)
				if err := os.Chtimes(src, tc.when, tc.when); err != nil {
					t.Fatal(err)
				}
				final, err := op.run(&Flow{}, src, dst)
				if err != nil || final != dst {
					t.Fatalf("%s = %q, %v; want %q, nil", op.name, final, err, dst)
				}
				if _, statErr := os.Stat(src); !errors.Is(statErr, fs.ErrNotExist) {
					t.Errorf("source still exists: %v", statErr)
				}
				assertContents(t, dst, source)
			})
		}
	}
}

// TestSourceDisappearsDuringMove covers a source that is gone before the
// publishing check and before the delete. The error matches both
// ErrContentMismatch and fs.ErrNotExist, and nothing is published in the first
// case.
func TestSourceDisappearsDuringMove(t *testing.T) {
	for _, op := range crossDeviceSourceOps() {
		for _, when := range []string{whenBeforePublishing, whenBeforeDeleting} {
			t.Run(op.name+"/"+when, func(t *testing.T) {
				if runtime.GOOS == "windows" && when == whenBeforePublishing {
					t.Skip("Windows cannot delete the source while the copy still holds it open")
				}
				src, dst, _ := sourceFixture(t, op)
				switch when {
				case whenBeforePublishing:
					setHook(t, &testHookAfterStaging, func(path, _ string) { _ = os.Remove(path) })
				case whenBeforeDeleting:
					setHook(t, &testHookBeforeRemove, func(path string) { _ = os.Remove(path) })
				}
				final, err := op.run(&Flow{}, src, dst)
				if !errors.Is(err, ErrContentMismatch) || !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("%s = %q, %v; want an error matching ErrContentMismatch and fs.ErrNotExist", op.name, final, err)
				}
				want := dst
				if when == whenBeforePublishing {
					want = ""
				}
				if final != want {
					t.Errorf("%s returned %q; want %q", op.name, final, want)
				}
				if _, statErr := os.Lstat(src); !errors.Is(statErr, fs.ErrNotExist) {
					t.Errorf("source exists again: %v", statErr)
				}
				assertNoTempFiles(t, filepath.Dir(src), filepath.Dir(dst))
			})
		}
	}
}

// TestMoveIdenticalRemovalFailureReturnsPath covers a committed destination
// whose deduplicated source cannot be removed: Move returns the path, as Rename
// already did.
func TestMoveIdenticalRemovalFailureReturnsPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a directory's read-only attribute does not stop removal of an entry on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions; run as an unprivileged user")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	src, dst := filepath.Join(locked, "src.bin"), filepath.Join(dir, "dst.bin")
	payload := []byte("identical payload")
	writeFixture(t, src, payload)
	writeFixture(t, dst, payload)
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	final, err := Move(src, dst)
	var removeErr *ErrFailedRemovingOriginal
	if final != dst || !errors.As(err, &removeErr) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("Move = %q, %v; want %q and a removal permission error", final, err, dst)
	}
	assertContents(t, src, payload)
	assertContents(t, dst, payload)
}

// TestCopySucceedsWhenSourceChangesDuringCopy keeps Copy out of the guarantee:
// a copy deletes nothing, so it must not fail on a source that grows mid-copy.
func TestCopySucceedsWhenSourceChangesDuringCopy(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
	writeSizedFixture(t, src, 2*copyChunkSize)

	var appended bool
	var appendErr error
	f := Flow{Progress: func(done, total int64) {
		if appended {
			return
		}
		appended = true
		out, err := os.OpenFile(src, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			appendErr = err
			return
		}
		_, appendErr = out.Write([]byte("late"))
		if err := out.Close(); err != nil && appendErr == nil {
			appendErr = err
		}
	}}
	final, err := f.Copy(src, dst)
	if err != nil || final != dst {
		t.Fatalf("Copy = %q, %v; want %q, nil", final, err, dst)
	}
	if !appended {
		t.Fatal("Progress never ran; the source did not change during the copy")
	}
	if appendErr != nil {
		t.Fatalf("appending to the source during the copy: %v", appendErr)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("destination missing after Copy: %v", err)
	}
	if len(readFixture(t, src)) < 2*copyChunkSize {
		t.Errorf("source lost bytes: %d bytes left", len(readFixture(t, src)))
	}
}

// TestSourceChangeAcrossRealFilesystems runs the same table when
// FILEFLOW_SECOND_FS names a directory on another filesystem, so the move and
// replace really take the cross-filesystem path end to end.
func TestSourceChangeAcrossRealFilesystems(t *testing.T) {
	second := os.Getenv("FILEFLOW_SECOND_FS")
	if second == "" {
		t.Skip("set FILEFLOW_SECOND_FS to a directory on another filesystem to run this")
	}
	srcDir, err := os.MkdirTemp(second, "fileflow-source-change-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(srcDir, 0o700)
		_ = os.RemoveAll(srcDir)
	})
	dstDir := t.TempDir()
	if sameInodeFunc(mustStat(t, srcDir), mustStat(t, dstDir)) {
		t.Fatal("FILEFLOW_SECOND_FS is on the same filesystem as the test temporary directory")
	}

	cases := []struct {
		name string
		dst  bool
		run  func(f *Flow, src, dst string) (string, error)
	}{
		{"Move", false, func(f *Flow, src, dst string) (string, error) {
			return f.fileMove(context.Background(), src, dst)
		}},
		{"Replace", true, func(f *Flow, src, dst string) (string, error) { return f.Replace(src, dst) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := filepath.Join(srcDir, "src.bin")
			dst := filepath.Join(dstDir, "dst.bin")
			writeFixture(t, src, []byte("source payload"))
			if c.dst {
				writeFixture(t, dst, []byte("old destination"))
			}
			var mutated []byte
			setHook(t, &testHookBeforeRemove, func(path string) {
				mutated = append(readFixture(t, path), []byte(" later")...)
				writeFixture(t, path, mutated)
			})
			final, err := c.run(&Flow{}, src, dst)
			if mutated == nil {
				t.Fatal("the before-deleting seam did not run")
			}
			var removeErr *ErrFailedRemovingOriginal
			if final != dst || !errors.As(err, &removeErr) || !errors.Is(err, ErrContentMismatch) {
				t.Fatalf("%s = %q, %v; want %q and a removal error matching ErrContentMismatch", c.name, final, err, dst)
			}
			assertContents(t, src, mutated)
			if c.dst {
				assertContents(t, dst, []byte("source payload"))
			} else {
				assertContents(t, dst, []byte("source payload"))
			}
		})
	}
}

func mustStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// TestSourceChangeAcrossRealFilesystemsPublishing changes the source before
// publishing on a real second filesystem: nothing is published.
func TestSourceChangeAcrossRealFilesystemsPublishing(t *testing.T) {
	second := os.Getenv("FILEFLOW_SECOND_FS")
	if second == "" {
		t.Skip("set FILEFLOW_SECOND_FS to a directory on another filesystem to run this")
	}
	srcDir, err := os.MkdirTemp(second, "fileflow-source-change-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(srcDir) })
	dstDir := t.TempDir()
	src := filepath.Join(srcDir, "src.bin")
	dst := filepath.Join(dstDir, "dst.bin")
	writeFixture(t, src, []byte("source payload"))
	var mutated []byte
	setHook(t, &testHookAfterStaging, func(path, _ string) {
		mutated = append(readFixture(t, path), []byte(" later")...)
		writeFixture(t, path, mutated)
	})
	final, err := (&Flow{}).fileMove(context.Background(), src, dst)
	if mutated == nil {
		t.Fatal("the after-staging seam did not run")
	}
	if final != "" || !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("fileMove = %q, %v; want no path and ErrContentMismatch", final, err)
	}
	var moveErr *ErrFailedMovingFile
	if !errors.As(err, &moveErr) {
		t.Errorf("error %v is not *ErrFailedMovingFile", err)
	}
	if _, statErr := os.Lstat(dst); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("destination %q was published", dst)
	}
	assertContents(t, src, mutated)
	assertNoTempFiles(t, srcDir, dstDir)
}

// TestCopyExclusiveKeepsSource keeps the new operation out of the
// guarantee: it never deletes a source, whatever changed.
func TestCopyExclusiveKeepsSource(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
	payload := []byte("source payload")
	writeFixture(t, src, payload)
	if _, err := (&Flow{}).CopyExclusive(context.Background(), src, dst); err != nil {
		t.Fatalf("CopyExclusive() error: %v", err)
	}
	assertContents(t, src, payload)
	if !bytes.Equal(readFixture(t, dst), payload) {
		t.Errorf("destination content differs")
	}
}

// TestMoveOntoUnreadableDestinationUsesConflictName keeps the path-stat size
// check in front of the opens: a destination that cannot be read, of another
// size, still gets a conflict name instead of a permission error.
func TestMoveOntoUnreadableDestinationUsesConflictName(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a read-only attribute does not deny reading a file on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode 000 file")
	}
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
	writeFixture(t, src, []byte("source payload"))
	writeFixture(t, dst, []byte("other"))
	if err := os.Chmod(dst, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dst, 0o600) })

	want := filepath.Join(dir, "dst-1.bin")
	final, err := Move(src, dst)
	if err != nil || final != want {
		t.Fatalf("Move = %q, %v; want %q, nil", final, err, want)
	}
	assertContents(t, final, []byte("source payload"))
	if err := os.Chmod(dst, 0o600); err != nil {
		t.Fatal(err)
	}
	assertContents(t, dst, []byte("other"))
}

// TestMoveKeepsCommittedPathWhenStagingNameRemains covers a published copy whose
// staging name could not be removed (the link and remove publish): the
// destination path is returned, as with any other *ErrFailedRemovingOriginal.
func TestMoveKeepsCommittedPathWhenStagingNameRemains(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
	payload := []byte("source payload")
	writeFixture(t, src, payload)
	setHook(t, &renamePublish, func(string, string, bool) error {
		return &ErrFailedRemovingOriginal{Err: fs.ErrPermission, File: "staged"}
	})
	final, err := (&Flow{}).fileMove(context.Background(), src, dst)
	if final != dst {
		t.Errorf("fileMove returned %q; want the committed %q", final, dst)
	}
	var removeErr *ErrFailedRemovingOriginal
	if !errors.As(err, &removeErr) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("fileMove error = %v; want *ErrFailedRemovingOriginal wrapping fs.ErrPermission", err)
	}
	assertContents(t, src, payload)
}
