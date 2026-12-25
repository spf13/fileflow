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

package fileflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func digestOf(data []byte) Digest {
	return Digest(sha256.Sum256(data))
}

func TestCopyExclusiveSuccess(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	data := bytes.Repeat([]byte("payload"), 2000)
	writeFixture(t, src, data)
	if err := os.Chmod(src, 0o640); err != nil {
		t.Fatal(err)
	}
	old := time.Unix(1700000000, 0)
	if err := os.Chtimes(src, old, old); err != nil {
		t.Fatal(err)
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}

	var f Flow
	sum, err := f.CopyExclusive(context.Background(), src, dst)
	if err != nil {
		t.Fatalf("CopyExclusive() error: %v", err)
	}
	if got := readFixture(t, dst); !bytes.Equal(got, data) {
		t.Errorf("destination content differs from the source")
	}
	if sum != digestOf(data) {
		t.Errorf("digest = %s; want %s", sum, digestOf(data))
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != srcInfo.Mode().Perm() {
		t.Errorf("destination mode = %v; want %v", info.Mode().Perm(), srcInfo.Mode().Perm())
	}
	if !info.ModTime().Equal(srcInfo.ModTime()) {
		t.Errorf("destination modified = %v; want %v", info.ModTime(), srcInfo.ModTime())
	}
	after, err := os.Stat(src)
	if err != nil {
		t.Fatalf("source removed: %v", err)
	}
	if after.Size() != srcInfo.Size() || !after.ModTime().Equal(srcInfo.ModTime()) {
		t.Errorf("source changed: %v", after)
	}
	if got := dirEntries(t, dir); len(got) != 2 {
		t.Errorf("directory entries = %v; want src and dst", got)
	}
}

func TestCopyExclusiveNoPreserveTimes(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	writeFixture(t, src, []byte("payload"))
	old := time.Unix(1700000000, 0)
	if err := os.Chtimes(src, old, old); err != nil {
		t.Fatal(err)
	}

	f := Flow{NoPreserveTimes: true}
	if _, err := f.CopyExclusive(context.Background(), src, dst); err != nil {
		t.Fatalf("CopyExclusive() error: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.ModTime().Equal(old) {
		t.Errorf("modified time was preserved despite NoPreserveTimes")
	}
}

func TestCopyExclusiveEmptySource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	writeFixture(t, src, nil)

	var f Flow
	sum, err := f.CopyExclusive(context.Background(), src, dst)
	if err != nil {
		t.Fatalf("CopyExclusive() error: %v", err)
	}
	if sum != digestOf(nil) {
		t.Errorf("digest = %s; want the empty digest", sum)
	}
	if info, err := os.Stat(dst); err != nil || info.Size() != 0 {
		t.Errorf("destination = %v, %v; want an empty file", info, err)
	}
}

// TestCopyExclusiveNameTaken covers rule 2: fs.ErrExist means the name is
// taken and nothing was created, and the existing file is untouched.
func TestCopyExclusiveNameTaken(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	writeFixture(t, src, []byte("payload"))
	writeFixture(t, dst, []byte("racer"))

	var f Flow
	sum, err := f.CopyExclusive(context.Background(), src, dst)
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("error = %v; want fs.ErrExist", err)
	}
	var moved *ErrFailedMovingFile
	if !errors.As(err, &moved) {
		t.Errorf("error = %v; want *ErrFailedMovingFile", err)
	}
	if sum != (Digest{}) {
		t.Errorf("digest = %s; want zero", sum)
	}
	if got := readFixture(t, dst); !bytes.Equal(got, []byte("racer")) {
		t.Errorf("racer content = %q; want unchanged", got)
	}
	if got := readFixture(t, src); !bytes.Equal(got, []byte("payload")) {
		t.Errorf("source content = %q; want unchanged", got)
	}
}

// TestCopyExclusiveDirectoryAtDst pins the documented exception: a directory at
// dst matches fs.ErrExist everywhere but on Windows, and is never touched.
func TestCopyExclusiveDirectoryAtDst(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	writeFixture(t, src, []byte("payload"))
	if err := os.Mkdir(dst, 0o755); err != nil {
		t.Fatal(err)
	}

	var f Flow
	_, err := f.CopyExclusive(context.Background(), src, dst)
	if err == nil || errors.Is(err, fs.ErrExist) != (runtime.GOOS != "windows") {
		t.Errorf("error = %v; want fs.ErrExist everywhere but on Windows", err)
	}
	if info, err := os.Lstat(dst); err != nil || !info.IsDir() {
		t.Errorf("destination = %v, %v; want the directory", info, err)
	}
}

// TestCopyExclusiveCancel covers rule 1: cancellation stops between chunks and
// the partial destination is never deleted.
func TestCopyExclusiveCancel(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	data := bytes.Repeat([]byte("x"), 8<<20)
	writeFixture(t, src, data)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var f Flow
	f.Progress = func(done, total int64) {
		if done > 0 {
			cancel()
		}
	}
	_, err := f.CopyExclusive(ctx, src, dst)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v; want context.Canceled", err)
	}
	if errors.Is(err, fs.ErrExist) {
		t.Errorf("a cancelled copy matches fs.ErrExist: %v", err)
	}
	info, statErr := os.Lstat(dst)
	if statErr != nil {
		t.Fatalf("partial destination was deleted: %v", statErr)
	}
	if info.Size() == 0 || info.Size() >= int64(len(data)) {
		t.Errorf("partial destination size = %d; want between 1 and %d", info.Size(), len(data)-1)
	}
	if got := readFixture(t, src); !bytes.Equal(got, data) {
		t.Errorf("source changed")
	}
}

func TestCopyExclusiveCancelBeforeStart(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	writeFixture(t, src, []byte("payload"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var f Flow
	if _, err := f.CopyExclusive(ctx, src, dst); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v; want context.Canceled", err)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("destination created before starting: %v", err)
	}
}

// TestCopyExclusiveVerifyFailures covers rule 4: a destination that does not
// read back as the source's bytes is a failure wrapping ErrDigestMismatch, and
// the destination is neither repaired nor deleted.
func TestCopyExclusiveVerifyFailures(t *testing.T) {
	t.Run("short destination", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.bin")
		dst := filepath.Join(dir, "dst.bin")
		writeFixture(t, src, bytes.Repeat([]byte("payload"), 100))

		setHook(t, &testHookExclusiveBeforeVerify, func(dst string) {
			if err := os.Truncate(dst, 1); err != nil {
				t.Fatal(err)
			}
		})
		var f Flow
		if _, err := f.CopyExclusive(context.Background(), src, dst); !errors.Is(err, ErrDigestMismatch) {
			t.Fatalf("error = %v; want ErrDigestMismatch", err)
		}
		if info, err := os.Lstat(dst); err != nil || info.Size() != 1 {
			t.Errorf("destination = %v, %v; want it left at 1 byte", info, err)
		}
	})

	t.Run("different bytes", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.bin")
		dst := filepath.Join(dir, "dst.bin")
		writeFixture(t, src, bytes.Repeat([]byte("a"), 100))

		setHook(t, &testHookExclusiveBeforeVerify, func(dst string) {
			if err := os.WriteFile(dst, bytes.Repeat([]byte("b"), 100), 0o600); err != nil {
				t.Fatal(err)
			}
		})
		var f Flow
		sum, err := f.CopyExclusive(context.Background(), src, dst)
		if !errors.Is(err, ErrDigestMismatch) {
			t.Fatalf("error = %v; want ErrDigestMismatch", err)
		}
		if sum != (Digest{}) {
			t.Errorf("digest = %s with a mismatch; want the zero Digest", sum)
		}
		if errors.Is(err, fs.ErrExist) {
			t.Errorf("a verification failure matches fs.ErrExist: %v", err)
		}
	})

	t.Run("missing destination is not recreated", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows refuses to remove the destination while CopyExclusive holds it open")
		}
		dir := t.TempDir()
		src := filepath.Join(dir, "src.bin")
		dst := filepath.Join(dir, "dst.bin")
		writeFixture(t, src, []byte("payload"))

		setHook(t, &testHookExclusiveBeforeVerify, func(dst string) {
			if err := os.Remove(dst); err != nil {
				t.Fatal(err)
			}
		})
		var f Flow
		if _, err := f.CopyExclusive(context.Background(), src, dst); err == nil {
			t.Fatal("CopyExclusive() succeeded with a missing destination")
		}
		if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("destination was recreated: %v", err)
		}
	})
}

// TestCopyExclusiveSourceChanged covers the source-unchanged check.
func TestCopyExclusiveSourceChanged(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	data := []byte("original")
	writeFixture(t, src, data)

	// The copy is complete and closed; changing the source now must be
	// noticed before the copy is reported as good.
	setHook(t, &testHookExclusiveBeforeVerify, func(string) {
		if err := os.WriteFile(src, append(append([]byte(nil), data...), "more"...), 0o644); err != nil {
			t.Error(err)
		}
	})
	var f Flow
	sum, err := f.CopyExclusive(context.Background(), src, dst)
	if err == nil {
		t.Fatal("CopyExclusive() succeeded after the source changed")
	}
	// The copy read back and matched, but it is not known to be the source any
	// more: an error never carries a digest.
	if sum != (Digest{}) {
		t.Errorf("digest = %s with a changed source; want the zero Digest", sum)
	}
	if errors.Is(err, fs.ErrExist) {
		t.Errorf("a changed source matches fs.ErrExist: %v", err)
	}
	if got := readFixture(t, dst); !bytes.Equal(got, data) {
		t.Errorf("destination content = %q; want the bytes read from the source", got)
	}
}

func TestCopyExclusiveNoCreateDirs(t *testing.T) {
	t.Run("missing folder with NoCreateDirs", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.bin")
		dst := filepath.Join(dir, "missing", "dst.bin")
		writeFixture(t, src, []byte("payload"))

		f := Flow{NoCreateDirs: true}
		_, err := f.CopyExclusive(context.Background(), src, dst)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("error = %v; want fs.ErrNotExist", err)
		}
		if errors.Is(err, fs.ErrExist) {
			t.Errorf("a missing folder matches fs.ErrExist: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("folder was created despite NoCreateDirs: %v", err)
		}
	})

	t.Run("missing folder is created", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.bin")
		dst := filepath.Join(dir, "missing", "dst.bin")
		writeFixture(t, src, []byte("payload"))

		var f Flow
		if _, err := f.CopyExclusive(context.Background(), src, dst); err != nil {
			t.Fatalf("CopyExclusive() error: %v", err)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("destination content = %q; want %q", got, "payload")
		}
	})
}

// TestCopyExclusiveRejects covers the same source and destination checks as
// Copy.
func TestCopyExclusiveRejects(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "src.bin")
	writeFixture(t, src, []byte("payload"))

	var f Flow
	if _, err := f.CopyExclusive(context.Background(), sub, filepath.Join(dir, "dst.bin")); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("directory source error = %v; want fs.ErrInvalid", err)
	}
	if _, err := f.CopyExclusive(context.Background(), src, filepath.Join(dir, "dir")+string(os.PathSeparator)); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("separator destination error = %v; want fs.ErrInvalid", err)
	}
}

// TestCopyExclusiveSameFileByUnicodeName covers rule 5: when the destination
// name resolves to the source entry (the same file in another Unicode
// normalization form), the destination exists, so the create refuses it.
func TestCopyExclusiveSameFileByUnicodeName(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "caf\u00e9.txt")
	dst := filepath.Join(dir, "cafe\u0301.txt")
	writeFixture(t, src, []byte("payload"))
	if _, err := os.Stat(dst); err != nil {
		t.Skip("filesystem distinguishes Unicode normalization forms")
	}

	var f Flow
	_, err := f.CopyExclusive(context.Background(), src, dst)
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("error = %v; want fs.ErrExist", err)
	}
	if got := readFixture(t, src); !bytes.Equal(got, []byte("payload")) {
		t.Errorf("source content = %q; want unchanged", got)
	}
}

type countingReader struct {
	r     io.Reader
	max   int
	calls int
}

func (c *countingReader) Read(p []byte) (int, error) {
	c.calls++
	if len(p) > c.max {
		c.max = len(p)
	}
	return c.r.Read(p)
}

type countingWriter struct {
	max  int
	done int64
}

func (w *countingWriter) Write(p []byte) (int, error) {
	if len(p) > w.max {
		w.max = len(p)
	}
	w.done += int64(len(p))
	return len(p), nil
}

// TestCopyChunkedRequestSize proves the copy loop reads and writes in
// copyChunkSize requests, for the same reason.
func TestCopyChunkedRequestSize(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 3*copyChunkSize+123)
	cr := &countingReader{r: bytes.NewReader(data)}
	cw := &countingWriter{}

	var progressCalls int
	n, err := copyChunked(context.Background(), cw, cr, int64(len(data)), func(done, total int64) {
		progressCalls++
		if total != int64(len(data)) {
			t.Errorf("progress total = %d; want %d", total, len(data))
		}
	})
	if err != nil {
		t.Fatalf("copyChunked() error: %v", err)
	}
	if n != int64(len(data)) || cw.done != int64(len(data)) {
		t.Errorf("copied = %d, written = %d; want %d", n, cw.done, len(data))
	}
	if cr.max != copyChunkSize {
		t.Errorf("largest read = %d bytes; want %d", cr.max, copyChunkSize)
	}
	if cw.max != copyChunkSize {
		t.Errorf("largest write = %d bytes; want %d", cw.max, copyChunkSize)
	}
	if progressCalls != 4 {
		t.Errorf("progress calls = %d; want 4", progressCalls)
	}
}

// TestCopyChunkedReadCalls pins the number of reads. The size passed in only
// chooses the buffer: a true size costs no extra read, an unknown one (0 or
// less) keeps full chunks, and one that is too small costs one short read before
// full chunks start.
func TestCopyChunkedReadCalls(t *testing.T) {
	const chunk = copyChunkSize
	tests := []struct {
		name        string
		size, total int64
		calls       int
	}{
		{"empty", 0, 0, 1},
		{"1 byte", 1, 1, 2},
		{"4 KiB", 4096, 4096, 2},
		{"chunk minus 1", chunk - 1, chunk - 1, 2},
		{"one chunk", chunk, chunk, 2},
		{"chunk plus 1", chunk + 1, chunk + 1, 3},
		{"3 MiB", 3 * chunk, 3 * chunk, 4},
		{"size reported as 0", 3 * chunk, 0, 4},
		{"negative size", 3 * chunk, -1, 4},
		{"grew from 4 KiB", 3 * chunk, 4096, 5},
		{"grew by 1 byte", 4097, 4096, 2},
		{"shrank to 4 KiB", 4096, 3 * chunk, 2},
		{"shrank to 1 byte", 1, 4096, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := bytes.Repeat([]byte("0123456789a"), int(tt.size)/11+1)[:tt.size]
			cr := &countingReader{r: bytes.NewReader(data)}
			var got bytes.Buffer
			n, err := copyChunked(context.Background(), &got, cr, tt.total, nil)
			if err != nil || n != tt.size {
				t.Fatalf("copyChunked() = %d, %v; want %d, nil", n, err, tt.size)
			}
			if !bytes.Equal(got.Bytes(), data) {
				t.Error("copied bytes differ from the source")
			}
			if cr.calls != tt.calls {
				t.Errorf("read calls = %d; want %d", cr.calls, tt.calls)
			}
		})
	}
}

// TestCopyExclusiveSourceResized changes the source's size after its first
// chunk was read: the copy must fail and leave both files in place.
func TestCopyExclusiveSourceResized(t *testing.T) {
	for _, tt := range []struct {
		name     string
		from, to int64
	}{
		{"small file grows", 4096, 3 * copyChunkSize},
		{"large file shrinks", 3 * copyChunkSize, 4096},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.bin")
			dst := filepath.Join(dir, "dst.bin")
			writeSizedFixture(t, src, int(tt.from))

			resized := false
			f := Flow{Progress: func(_, _ int64) {
				if resized {
					return
				}
				resized = true
				if err := os.Truncate(src, tt.to); err != nil {
					t.Fatal(err)
				}
			}}
			sum, err := f.CopyExclusive(context.Background(), src, dst)
			if !errors.Is(err, ErrDigestMismatch) || sum != (Digest{}) {
				t.Fatalf("CopyExclusive() = %v, %v; want the zero Digest, ErrDigestMismatch", sum, err)
			}
			for _, path := range []string{src, dst} {
				if _, err := os.Lstat(path); err != nil {
					t.Errorf("file is gone: %v", err)
				}
			}
		})
	}
}

// TestCopyExclusiveFolderCreation covers the folder-creation path of rule 5:
// nothing that happens at the parent may be reported as a taken destination
// name, and a destination name that appears between the two creates is.
func TestCopyExclusiveFolderCreation(t *testing.T) {
	t.Run("dangling symlink at the parent", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.bin")
		writeFixture(t, src, []byte("payload"))
		parent := filepath.Join(dir, "parent")
		if err := os.Symlink(filepath.Join(dir, "absent"), parent); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		var f Flow
		err := func() error {
			_, err := f.CopyExclusive(context.Background(), src, filepath.Join(parent, "dst.bin"))
			return err
		}()
		if err == nil {
			t.Fatal("CopyExclusive() succeeded through a dangling symlink")
		}
		if errors.Is(err, fs.ErrExist) {
			t.Errorf("a dangling parent symlink matches fs.ErrExist: %v", err)
		}
	})

	t.Run("file at the parent", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.bin")
		writeFixture(t, src, []byte("payload"))
		parent := filepath.Join(dir, "parent")
		writeFixture(t, parent, []byte("not a folder"))

		var f Flow
		err := func() error {
			_, err := f.CopyExclusive(context.Background(), src, filepath.Join(parent, "dst.bin"))
			return err
		}()
		if err == nil {
			t.Fatal("CopyExclusive() succeeded through a file parent")
		}
		if errors.Is(err, fs.ErrExist) {
			t.Errorf("a file at the parent matches fs.ErrExist: %v", err)
		}
	})

	t.Run("parent replaced between the creates", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.bin")
		writeFixture(t, src, []byte("payload"))
		parent := filepath.Join(dir, "parent")

		setHook(t, &testHookExclusiveBeforeMakeDir, func(string) {
			if err := os.Symlink(filepath.Join(dir, "absent"), parent); err != nil {
				t.Fatal(err)
			}
		})
		var f Flow
		err := func() error {
			_, err := f.CopyExclusive(context.Background(), src, filepath.Join(parent, "dst.bin"))
			return err
		}()
		if err == nil {
			t.Fatal("CopyExclusive() succeeded through a replaced parent")
		}
		if errors.Is(err, fs.ErrExist) {
			t.Errorf("a parent replaced by a symlink matches fs.ErrExist: %v", err)
		}
	})

	t.Run("parent file appears between the creates", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.bin")
		writeFixture(t, src, []byte("payload"))
		parent := filepath.Join(dir, "parent")

		setHook(t, &testHookExclusiveBeforeMakeDir, func(string) {
			writeFixture(t, parent, []byte("not a folder"))
		})
		var f Flow
		err := func() error {
			_, err := f.CopyExclusive(context.Background(), src, filepath.Join(parent, "dst.bin"))
			return err
		}()
		if err == nil {
			t.Fatal("CopyExclusive() succeeded through a parent file")
		}
		if errors.Is(err, fs.ErrExist) {
			t.Errorf("a parent file matches fs.ErrExist: %v", err)
		}
	})

	t.Run("destination name appears between the creates", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.bin")
		dst := filepath.Join(dir, "parent", "dst.bin")
		writeFixture(t, src, []byte("payload"))

		setHook(t, &testHookExclusiveBeforeMakeDir, func(string) {
			if err := os.Mkdir(filepath.Dir(dst), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, dst, []byte("racer"))
		})
		var f Flow
		_, err := f.CopyExclusive(context.Background(), src, dst)
		if !errors.Is(err, fs.ErrExist) {
			t.Fatalf("error = %v; want fs.ErrExist", err)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("racer")) {
			t.Errorf("racer content = %q; want unchanged", got)
		}
	})
}

// TestCopyExclusiveReadBackBeforeMode covers the mode order: the read-back runs
// while dst still has its create mode, and the source's mode (and modified time)
// are in place at the end.
func TestCopyExclusiveReadBackBeforeMode(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	data := bytes.Repeat([]byte("payload"), 100)
	writeFixture(t, src, data)
	if err := os.Chmod(src, 0o640); err != nil {
		t.Fatal(err)
	}
	old := time.Unix(1700000000, 0)
	if err := os.Chtimes(src, old, old); err != nil {
		t.Fatal(err)
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}

	var atReadBack os.FileMode
	setHook(t, &testHookExclusiveBeforeVerify, func(path string) {
		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Fatalf("destination missing at read-back: %v", statErr)
		}
		atReadBack = info.Mode().Perm()
		f, openErr := os.Open(path)
		if openErr != nil {
			t.Fatalf("destination is not readable at read-back: %v", openErr)
		}
		_ = f.Close()
	})

	var f Flow
	if _, err := f.CopyExclusive(context.Background(), src, dst); err != nil {
		t.Fatalf("CopyExclusive() error: %v", err)
	}
	// Windows reports only the read-only attribute, not permission bits.
	if runtime.GOOS != "windows" && atReadBack != 0o600 {
		t.Errorf("destination mode at read-back = %o; want 600", atReadBack)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != srcInfo.Mode().Perm() {
		t.Errorf("destination mode = %v; want %v", info.Mode().Perm(), srcInfo.Mode().Perm())
	}
	if !info.ModTime().Equal(srcInfo.ModTime()) {
		t.Errorf("destination modified = %v; want %v", info.ModTime(), srcInfo.ModTime())
	}
}

// TestCopyExclusiveReadOnlySource covers a source the caller can read but that
// denies writing: the copy must succeed and end with the source's mode.
func TestCopyExclusiveReadOnlySource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	data := []byte("read-only source")
	writeFixture(t, src, data)
	if err := os.Chmod(src, 0o400); err != nil {
		t.Fatal(err)
	}
	old := time.Unix(1700000000, 0)
	if err := os.Chtimes(src, old, old); err != nil {
		t.Fatal(err)
	}
	srcInfo, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}

	var f Flow
	if _, err := f.CopyExclusive(context.Background(), src, dst); err != nil {
		t.Fatalf("CopyExclusive() error: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != srcInfo.Mode().Perm() {
		t.Errorf("destination mode = %v; want %v", info.Mode().Perm(), srcInfo.Mode().Perm())
	}
	if !info.ModTime().Equal(srcInfo.ModTime()) {
		t.Errorf("destination modified = %v; want %v", info.ModTime(), srcInfo.ModTime())
	}
	if got := readFixture(t, dst); !bytes.Equal(got, data) {
		t.Errorf("destination content = %q; want %q", got, data)
	}
}

// TestCopyExclusiveReadBackHonoursContext cancels in the read-back seam: the
// copy must report the cancellation and leave dst in place.
func TestCopyExclusiveReadBackHonoursContext(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	writeFixture(t, src, bytes.Repeat([]byte("payload"), 100))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setHook(t, &testHookExclusiveBeforeVerify, func(string) { cancel() })

	var f Flow
	_, err := f.CopyExclusive(ctx, src, dst)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("CopyExclusive() error = %v; want context.Canceled", err)
	}
	if _, statErr := os.Lstat(dst); statErr != nil {
		t.Errorf("destination was removed after cancellation: %v", statErr)
	}
}

// TestCopyExclusiveReadBackRequestSize observes the read-back through
// CopyExclusive: it must read in copyChunkSize requests, not the 32 KiB an
// *os.File's WriteTo would use.
func TestCopyExclusiveReadBackRequestSize(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	data := bytes.Repeat([]byte("x"), 3*copyChunkSize+123)
	writeFixture(t, src, data)

	cr := &countingReader{}
	setHook(t, &testHookExclusiveReadBack, func(r io.Reader) io.Reader {
		cr.r = r
		return cr
	})

	var f Flow
	sum, err := f.CopyExclusive(context.Background(), src, dst)
	if err != nil {
		t.Fatalf("CopyExclusive() error: %v", err)
	}
	if cr.max != copyChunkSize {
		t.Errorf("largest read-back request = %d bytes; want %d", cr.max, copyChunkSize)
	}
	if sum != digestOf(data) {
		t.Errorf("digest = %s; want %s", sum, digestOf(data))
	}
}

// TestMovePathWhenOriginalNotRemoved covers a committed destination whose
// source could not be removed: Move, MoveContext and MoveResult must all
// return the final path alongside the error.
func TestMovePathWhenOriginalNotRemoved(t *testing.T) {
	for _, op := range []string{"Move", "MoveContext", "MoveResult"} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.bin")
			dst := filepath.Join(dir, "dst.bin")
			writeFixture(t, src, []byte("payload"))

			setHook(t, &renamePublish, func(src, dst string, _ bool) error {
				return &ErrFailedRemovingOriginal{Err: syscall.EACCES, File: src}
			})

			var final string
			var result Result
			var err error
			switch op {
			case "Move":
				final, err = Move(src, dst)
			case "MoveContext":
				final, err = MoveContext(context.Background(), src, dst)
			case "MoveResult":
				result, err = (&Flow{}).MoveResult(context.Background(), src, dst)
				final = result.Path
			}
			var rmErr *ErrFailedRemovingOriginal
			if !errors.As(err, &rmErr) {
				t.Fatalf("%s() error = %v; want *ErrFailedRemovingOriginal", op, err)
			}
			if final != dst {
				t.Errorf("%s() path = %q; want %q", op, final, dst)
			}
			if op == "MoveResult" && result.Digest != (Digest{}) {
				t.Errorf("MoveResult() digest = %s; want zero", result.Digest)
			}
		})
	}
}

// TestMoveResultEmptyPathForOtherErrors covers the other side: only a committed
// destination carries a path, so every other failure returns an empty Result.
func TestMoveResultEmptyPathForOtherErrors(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	writeFixture(t, src, []byte("payload"))
	dst := filepath.Join(dir, "dst.bin")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	setHook(t, &renamePublish, func(src, dst string, _ bool) error {
		return ErrRenameUncertain
	})

	cases := []struct {
		name string
		call func() (Result, error)
	}{
		{"context cancelled", func() (Result, error) {
			return (&Flow{}).MoveResult(ctx, src, dst)
		}},
		{"missing source", func() (Result, error) {
			return (&Flow{}).MoveResult(context.Background(), filepath.Join(dir, "missing.bin"), dst)
		}},
		{"same file", func() (Result, error) {
			return (&Flow{}).MoveResult(context.Background(), src, src)
		}},
		{"uncertain", func() (Result, error) {
			return (&Flow{}).MoveResult(context.Background(), src, dst)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := tc.call()
			if err == nil {
				t.Fatal("MoveResult() succeeded; want an error")
			}
			if result != (Result{}) {
				t.Errorf("MoveResult() = %+v; want an empty Result", result)
			}
		})
	}
}
