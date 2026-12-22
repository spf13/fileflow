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
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type shortReader struct {
	r   io.Reader
	max int
}

func (r shortReader) Read(p []byte) (int, error) {
	if len(p) > r.max {
		p = p[:r.max]
	}
	return r.r.Read(p)
}

func TestIsCrossDeviceError(t *testing.T) {
	exdevLink := &os.LinkError{Op: "rename", Err: syscall.EXDEV}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"exdev link error", exdevLink, true},
		{"wrapped in ErrFailedMovingFile", &ErrFailedMovingFile{Err: exdevLink, Src: "a", Dst: "b"}, true},
		{"wrapped with fmt.Errorf", fmt.Errorf("moving: %w", exdevLink), true},
		{"other error", errors.New("other"), false},
		{"not exist", os.ErrNotExist, false},
	}

	for _, tt := range tests {
		if got := isCrossDeviceError(tt.err); got != tt.want {
			t.Errorf("isCrossDeviceError(%v) = %v; want %v", tt.err, got, tt.want)
		}
	}

	if runtime.GOOS == "windows" {
		notSameDevice := &os.LinkError{Op: "rename", Err: syscall.Errno(0x11)}
		if got := isCrossDeviceError(notSameDevice); !got {
			t.Errorf("isCrossDeviceError(ERROR_NOT_SAME_DEVICE) = %v; want true", got)
		}
	}
}

func TestRenameNoReplace(t *testing.T) {
	testRenameNoReplace(t, renameNoReplace)
}

// testRenameNoReplace checks the no-replace contract of a rename
// implementation.
func testRenameNoReplace(t *testing.T, renameNoReplace func(src, dst string, allowOverwriteFallback bool) error) {
	tempDir := t.TempDir()

	t.Run("moves when destination is free", func(t *testing.T) {
		src := filepath.Join(tempDir, "free-src.txt")
		dst := filepath.Join(tempDir, "free-dst.txt")
		content := []byte("payload")
		if err := os.WriteFile(src, content, 0644); err != nil {
			t.Fatal(err)
		}

		if err := renameNoReplace(src, dst, false); err != nil {
			t.Fatalf("renameNoReplace() error: %v", err)
		}
		if Exists(src) {
			t.Error("source still exists after renameNoReplace()")
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, content) {
			t.Errorf("destination content = %q; want %q", got, content)
		}
	})

	t.Run("refuses to overwrite existing destination", func(t *testing.T) {
		src := filepath.Join(tempDir, "busy-src.txt")
		dst := filepath.Join(tempDir, "busy-dst.txt")
		srcContent := []byte("new content")
		dstContent := []byte("precious existing content")
		if err := os.WriteFile(src, srcContent, 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, dstContent, 0644); err != nil {
			t.Fatal(err)
		}

		err := renameNoReplace(src, dst, false)
		if !errors.Is(err, fs.ErrExist) {
			t.Fatalf("renameNoReplace() error = %v; want fs.ErrExist", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, dstContent) {
			t.Errorf("destination was clobbered: content = %q; want %q", got, dstContent)
		}
		if !Exists(src) {
			t.Error("source was removed despite failed renameNoReplace()")
		}
	})
}

// TestRenameNeverOverwritesUnderRace simulates a racing writer by configuring
// a namer that always returns a path that is already occupied. Rename must
// refuse to overwrite it, retry, and eventually give up with
// ErrMaxAttemptsReached — never clobbering the occupied file.
func TestRenameNeverOverwritesUnderRace(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "src.txt")
	dst := filepath.Join(tempDir, "dst.txt")
	occupied := filepath.Join(tempDir, "occupied.txt")
	occupiedContent := []byte("racer's data, do not clobber")

	if err := os.WriteFile(src, []byte("source"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("existing dst"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(occupied, occupiedContent, 0644); err != nil {
		t.Fatal(err)
	}

	f := Flow{FindAvailableName: func(string) (string, error) { return occupied, nil }}
	_, err := f.Rename(src, dst)
	if !errors.Is(err, ErrMaxAttemptsReached) {
		t.Fatalf("Rename() error = %v; want ErrMaxAttemptsReached", err)
	}

	got, err := os.ReadFile(occupied)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, occupiedContent) {
		t.Errorf("occupied file was clobbered: content = %q; want %q", got, occupiedContent)
	}
	if !Exists(src) {
		t.Error("source file was lost")
	}
}

// TestCopyNeverOverwritesUnderRace is the Copy analogue of the race test:
// the namer keeps steering the copy onto an occupied path, and Copy must
// refuse, retry, give up — and leave no temp files behind.
func TestCopyNeverOverwritesUnderRace(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "src.txt")
	dst := filepath.Join(tempDir, "dst.txt")
	occupied := filepath.Join(tempDir, "occupied.txt")
	occupiedContent := []byte("racer's data, do not clobber")

	if err := os.WriteFile(src, []byte("source"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("existing dst"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(occupied, occupiedContent, 0644); err != nil {
		t.Fatal(err)
	}

	f := Flow{FindAvailableName: func(string) (string, error) { return occupied, nil }}
	_, err := f.Copy(src, dst)
	if !errors.Is(err, ErrMaxAttemptsReached) {
		t.Fatalf("Copy() error = %v; want ErrMaxAttemptsReached", err)
	}

	got, err := os.ReadFile(occupied)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, occupiedContent) {
		t.Errorf("occupied file was clobbered: content = %q; want %q", got, occupiedContent)
	}

	entries, err := os.ReadDir(tempDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if len(e.Name()) >= 9 && e.Name()[:9] == ".fileflow" {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

func TestFileMove(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()

	src := filepath.Join(srcDir, "source.txt")
	dst := filepath.Join(dstDir, "dest.txt")
	content := []byte("Hello World")

	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}

	var f Flow
	final, err := f.fileMove(context.Background(), src, dst)
	if err != nil {
		t.Fatalf("fileMove() error: %v", err)
	}

	if final != dst {
		t.Errorf("fileMove() = %v; want %v", final, dst)
	}

	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source file still exists after fileMove")
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("reading destination file error: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("destination content = %q; want %q", got, content)
	}
}

func TestFileMoveIdenticalRemovesSrc(t *testing.T) {
	tempDir := t.TempDir()

	src := filepath.Join(tempDir, "source.txt")
	dst := filepath.Join(tempDir, "dest.txt")
	content := []byte("Hello World")

	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, content, 0644); err != nil {
		t.Fatal(err)
	}

	var f Flow
	final, err := f.fileMove(context.Background(), src, dst)
	if err != nil {
		t.Fatalf("fileMove() error: %v", err)
	}

	if final != dst {
		t.Errorf("fileMove() = %v; want %v", final, dst)
	}

	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source file still exists after fileMove of identical file")
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("reading destination file error: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("destination content = %q; want %q", got, content)
	}

	if Exists(filepath.Join(tempDir, "dest-1.txt")) {
		t.Errorf("fileMove() created a -1 file for an identical destination")
	}
}

func TestFileMoveConflict(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "source.txt")
	dst := filepath.Join(tempDir, "dest.txt")
	srcContent := []byte("source content")
	dstContent := []byte("destination content")

	if err := os.WriteFile(src, srcContent, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, dstContent, 0644); err != nil {
		t.Fatal(err)
	}

	var f Flow
	final, err := f.fileMove(context.Background(), src, dst)
	if err != nil {
		t.Fatalf("fileMove() error: %v", err)
	}
	want := filepath.Join(tempDir, "dest-1.txt")
	if final != want {
		t.Errorf("fileMove() = %v; want %v", final, want)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source still exists after fileMove(): %v", err)
	}

	got, err := os.ReadFile(final)
	if err != nil {
		t.Fatalf("reading fileMove() destination: %v", err)
	}
	if !bytes.Equal(got, srcContent) {
		t.Errorf("fileMove() destination content = %q; want %q", got, srcContent)
	}
	original, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("reading original destination after fileMove(): %v", err)
	}
	if !bytes.Equal(original, dstContent) {
		t.Errorf("original destination content after fileMove() = %q; want %q", original, dstContent)
	}
}

func TestMoveSameFileError(t *testing.T) {
	tempDir := t.TempDir()
	path := filepath.Join(tempDir, "a.txt")
	content := []byte("do not lose me")

	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatal(err)
	}
	final, err := Move(path, path)
	if !errors.Is(err, ErrSameFile) {
		t.Errorf("Move() error = %v; want %v", err, ErrSameFile)
	}
	if final != "" {
		t.Errorf("Move() = %q; want empty string", final)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("file missing after Move() onto itself: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("file content after Move() onto itself = %q; want %q", got, content)
	}
}

func TestRenameSameFileError(t *testing.T) {
	tempDir := t.TempDir()
	path := filepath.Join(tempDir, "a.txt")
	content := []byte("do not lose me")

	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatal(err)
	}
	final, err := Rename(path, path)
	if !errors.Is(err, ErrSameFile) {
		t.Errorf("Rename() error = %v; want %v", err, ErrSameFile)
	}
	if final != "" {
		t.Errorf("Rename() = %q; want empty string", final)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("file missing after Rename() onto itself: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("file content after Rename() onto itself = %q; want %q", got, content)
	}
}

func TestMoveSameFileDifferentPath(t *testing.T) {
	// Moving a file onto itself via a differently-spelled path must not
	// destroy the file. E.g. "dir/./a.txt" -> "dir/a.txt".
	tempDir := t.TempDir()

	dst := filepath.Join(tempDir, "a.txt")
	// Same file, different spelling. Built by hand so filepath.Join can't clean it.
	src := tempDir + string(os.PathSeparator) + "." + string(os.PathSeparator) + "a.txt"
	if src == dst {
		t.Fatal("test bug: paths are spelled identically")
	}

	content := []byte("do not lose me")
	if err := os.WriteFile(dst, content, 0644); err != nil {
		t.Fatal(err)
	}

	final, err := Move(src, dst)
	if !errors.Is(err, ErrSameFile) {
		t.Errorf("Move() error = %v; want %v", err, ErrSameFile)
	}
	if final != "" {
		t.Errorf("Move() = %q; want empty string", final)
	}

	// The file must still exist with its content intact.
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("file destroyed by Move onto itself: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("file content = %q; want %q", got, content)
	}
}

func TestRenameSameFileDifferentPath(t *testing.T) {
	tempDir := t.TempDir()

	dst := filepath.Join(tempDir, "a.txt")
	src := tempDir + string(os.PathSeparator) + "." + string(os.PathSeparator) + "a.txt"
	if src == dst {
		t.Fatal("test bug: paths are spelled identically")
	}

	content := []byte("do not lose me")
	if err := os.WriteFile(dst, content, 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := Rename(src, dst); err != nil && !errors.Is(err, ErrSameFile) {
		t.Fatalf("Rename() unexpected error: %v", err)
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("file destroyed by Rename onto itself: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("file content = %q; want %q", got, content)
	}
}

func TestIdenticalFiles(t *testing.T) {
	// Set up test files
	tempDir := t.TempDir()
	file1 := filepath.Join(tempDir, "test_file1.txt")
	file2 := filepath.Join(tempDir, "test_file2.txt")
	file3 := filepath.Join(tempDir, "test_file3.txt")

	content := []byte("Hello World")
	diffContent := []byte("Hello World!")

	// Create test files
	if err := os.WriteFile(file1, content, 0644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file2, content, 0644); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file3, diffContent, 0644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		fileA, fileB string
		expected     bool
	}{
		{file1, file2, true},
		{file1, file3, false},
		{file2, file3, false},
	}

	for _, tt := range tests {
		result, err := Equal(tt.fileA, tt.fileB)
		if err != nil {
			t.Errorf("IdenticalFiles(%q, %q) error: %v", tt.fileA, tt.fileB, err)
			continue
		}
		if result != tt.expected {
			t.Errorf("IdenticalFiles(%q, %q) = %v; want %v", tt.fileA, tt.fileB, result, tt.expected)
		}
	}
}

func TestReadersEqualShortReads(t *testing.T) {
	data := bytes.Repeat([]byte("fileflow short read test data\n"), 256)
	different := append([]byte(nil), data...)
	different[len(different)-1] ^= 0xff

	tests := []struct {
		name string
		r1   io.Reader
		r2   io.Reader
		hint int64
		want bool
	}{
		{
			name: "identical with one-byte reads",
			r1:   shortReader{r: bytes.NewReader(data), max: 1},
			r2:   bytes.NewReader(data),
			want: true,
		},
		{
			name: "identical with seven-byte reads",
			r1:   bytes.NewReader(data),
			r2:   shortReader{r: bytes.NewReader(data), max: 7},
			want: true,
		},
		{
			name: "different final byte",
			r1:   shortReader{r: bytes.NewReader(data), max: 7},
			r2:   bytes.NewReader(different),
			want: false,
		},
		{
			name: "one stream is a prefix",
			r1:   shortReader{r: bytes.NewReader(data[:len(data)-1]), max: 1},
			r2:   bytes.NewReader(data),
			want: false,
		},
		{
			name: "empty streams",
			r1:   bytes.NewReader(nil),
			r2:   bytes.NewReader(nil),
			want: true,
		},
		{
			name: "identical with an exact size hint",
			r1:   shortReader{r: bytes.NewReader(data), max: 7},
			r2:   bytes.NewReader(data),
			hint: int64(len(data)),
			want: true,
		},
		{
			name: "different final byte with an exact size hint",
			r1:   bytes.NewReader(data),
			r2:   shortReader{r: bytes.NewReader(different), max: 3},
			hint: int64(len(data)),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readersEqual(tt.r1, tt.r2, tt.hint)
			if err != nil {
				t.Fatalf("readersEqual() error: %v", err)
			}
			if got != tt.want {
				t.Errorf("readersEqual() = %v; want %v", got, tt.want)
			}
		})
	}
}

func TestEqualLargeFiles(t *testing.T) {
	tempDir := t.TempDir()
	file1 := filepath.Join(tempDir, "file1.bin")
	file2 := filepath.Join(tempDir, "file2.bin")

	data := make([]byte, 100*1024)
	for i := range data {
		data[i] = byte(i % 251)
	}

	if err := os.WriteFile(file1, data, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file2, data, 0644); err != nil {
		t.Fatal(err)
	}

	equal, err := Equal(file1, file2)
	if err != nil {
		t.Fatalf("Equal() error: %v", err)
	}
	if !equal {
		t.Error("Equal() = false for identical large files; want true")
	}

	different := append([]byte(nil), data...)
	different[len(different)-1] ^= 0xff
	if err := os.WriteFile(file2, different, 0644); err != nil {
		t.Fatal(err)
	}

	equal, err = Equal(file1, file2)
	if err != nil {
		t.Fatalf("Equal() error: %v", err)
	}
	if equal {
		t.Error("Equal() = true for large files differing in final byte; want false")
	}
}

// TestEqualSameInode covers the fast path for two paths that resolve to one
// file: the same path twice, a hard link, and a symlink.
func TestEqualSameInode(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.bin")
	data := bytes.Repeat([]byte("same inode\n"), 1000)
	if err := os.WriteFile(a, data, 0644); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(dir, "hard.bin")
	if err := os.Link(a, hard); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}
	sym := filepath.Join(dir, "sym.bin")
	if err := os.Symlink(a, sym); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	cases := []struct{ name, x, y string }{
		{"same path", a, a},
		{"hard link", a, hard},
		{"symlink", sym, a},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Equal(c.x, c.y)
			if err != nil {
				t.Fatalf("Equal() error: %v", err)
			}
			if !got {
				t.Error("Equal() = false for one file reached by two paths; want true")
			}
		})
	}

	// A separate file with different content is still reported as different,
	// whether it matches in size or not.
	sameSize := append([]byte(nil), data...)
	sameSize[0] ^= 0xff
	other := filepath.Join(dir, "other.bin")
	if err := os.WriteFile(other, sameSize, 0644); err != nil {
		t.Fatal(err)
	}
	if got, err := Equal(a, other); err != nil || got {
		t.Errorf("Equal() = %v, %v for differing content; want false, nil", got, err)
	}
	if got, err := Equal(a, filepath.Join(dir, "missing.bin")); err == nil || got {
		t.Errorf("Equal() = %v, %v for a missing file; want false, error", got, err)
	}

	// The fast path only applies to regular files: a directory passed twice
	// keeps the error the read path reports for it.
	if got, err := Equal(dir, dir); err == nil || got {
		t.Errorf("Equal() = %v, %v for a directory compared with itself; want false, error", got, err)
	}
}

// TestEqualEmptyFiles covers the zero-byte comparison.
func TestEqualEmptyFiles(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.bin")
	b := filepath.Join(dir, "b.bin")
	for _, p := range []string{a, b} {
		if err := os.WriteFile(p, nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := Equal(a, b); err != nil || !got {
		t.Errorf("Equal() = %v, %v for two empty files; want true, nil", got, err)
	}
	if err := os.WriteFile(a, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if got, err := Equal(a, b); err != nil || got {
		t.Errorf("Equal() = %v, %v for one empty file; want false, nil", got, err)
	}
}

// TestEqualConcurrent exercises the shared comparison buffers from many
// goroutines at once; run with -race.
func TestEqualConcurrent(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.bin")
	same := filepath.Join(dir, "same.bin")
	diff := filepath.Join(dir, "diff.bin")
	data := make([]byte, 3*equalChunk+7)
	for i := range data {
		data[i] = byte(i % 251)
	}
	if err := os.WriteFile(a, data, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(same, data, 0644); err != nil {
		t.Fatal(err)
	}
	other := append([]byte(nil), data...)
	other[len(other)-1] ^= 0xff
	if err := os.WriteFile(diff, other, 0644); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 16; j++ {
				if got, err := Equal(a, same); err != nil || !got {
					t.Errorf("Equal(a, same) = %v, %v; want true, nil", got, err)
				}
				if got, err := Equal(a, diff); err != nil || got {
					t.Errorf("Equal(a, diff) = %v, %v; want false, nil", got, err)
				}
			}
		}()
	}
	wg.Wait()
}

func TestCopy(t *testing.T) {
	// Create a temporary directory for test files
	tempDir := t.TempDir()

	srcPath := filepath.Join(tempDir, "source.txt")
	dstPath := filepath.Join(tempDir, "dest.txt")
	content := []byte("Hello World")

	if err := os.WriteFile(srcPath, content, 0644); err != nil {
		t.Fatal(err)
	}

	final, err := Copy(srcPath, dstPath)
	if err != nil {
		t.Fatalf("Copy() error: %v", err)
	}

	if final != dstPath {
		t.Errorf("Copy() = %v; want %v", final, dstPath)
	}

	dstContent, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("Reading destination file error: %v", err)
	}

	if !bytes.Equal(content, dstContent) {
		t.Errorf("Destination file content = %s; want %s", dstContent, content)
	}
}

func TestCopyPreservesMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("mode bits are not faithfully represented on %s", runtime.GOOS)
	}

	for _, mode := range []os.FileMode{0600, 0444} {
		t.Run(mode.String(), func(t *testing.T) {
			tempDir := t.TempDir()
			srcPath := filepath.Join(tempDir, "source.txt")
			dstPath := filepath.Join(tempDir, "dest.txt")

			if err := os.WriteFile(srcPath, []byte("Hello World"), mode); err != nil {
				t.Fatal(err)
			}
			if _, err := Copy(srcPath, dstPath); err != nil {
				t.Fatalf("Copy() error: %v", err)
			}

			info, err := os.Stat(dstPath)
			if err != nil {
				t.Fatalf("stat destination: %v", err)
			}
			if got := info.Mode().Perm(); got != mode {
				t.Errorf("destination mode = %v; want %v", got, mode)
			}
		})
	}
}

// TestCopyReadOnlyFile covers a verified copy of a read-only source: the
// destination mode is applied before the fsync, and verification reads the
// open temporary file, so the copy neither fails nor loses the mode.
func TestCopyReadOnlyFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("mode bits are not faithfully represented on %s", runtime.GOOS)
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "source.txt")
	dst := filepath.Join(dir, "dest.txt")
	if err := os.WriteFile(src, []byte("Hello World"), 0444); err != nil {
		t.Fatal(err)
	}

	f := Flow{Verify: true}
	final, err := f.Copy(src, dst)
	if err != nil {
		t.Fatalf("Copy() error: %v", err)
	}
	if final != dst {
		t.Errorf("Copy() = %q; want %q", final, dst)
	}
	assertContents(t, dst, []byte("Hello World"))

	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("stat destination: %v", err)
	}
	if got := info.Mode().Perm(); got != 0444 {
		t.Errorf("destination mode = %v; want 0444", got)
	}
}

// TestCopySyncSeesMode proves the staging file already carries the source mode
// when it is synced, so a crash after the sync cannot publish the 0600 staging
// mode. It covers plain and verified copies.
func TestCopySyncSeesMode(t *testing.T) {
	for _, verify := range []bool{false, true} {
		for _, mode := range []os.FileMode{0600, 0444} {
			t.Run(fmt.Sprintf("verify=%t/%v", verify, mode), func(t *testing.T) {
				if runtime.GOOS == "windows" && mode != 0444 {
					t.Skipf("mode bits are not faithfully represented on %s", runtime.GOOS)
				}
				dir := t.TempDir()
				src := filepath.Join(dir, "source.txt")
				dst := filepath.Join(dir, "dest.txt")
				if err := os.WriteFile(src, []byte("payload"), mode); err != nil {
					t.Fatal(err)
				}
				var sawMode os.FileMode
				testHookCopySync = func(f *os.File) error {
					info, err := f.Stat()
					if err != nil {
						return err
					}
					sawMode = info.Mode().Perm()
					return nil
				}
				t.Cleanup(func() { testHookCopySync = nil })

				f := Flow{Verify: verify}
				if _, err := f.Copy(src, dst); err != nil {
					t.Fatalf("Copy() error: %v", err)
				}
				if sawMode != mode {
					t.Errorf("staging mode at sync = %o; want %o", sawMode, mode)
				}
				assertContents(t, dst, []byte("payload"))
			})
		}
	}
}

// TestCopySyncFailureReadOnlyCleansUp covers a failed sync after a read-only
// source mode was applied: no destination and no staging file remain.
func TestCopySyncFailureReadOnlyCleansUp(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source.txt")
	dst := filepath.Join(dir, "dest.txt")
	if err := os.WriteFile(src, []byte("payload"), 0444); err != nil {
		t.Fatal(err)
	}
	syncErr := errors.New("sync exploded")
	testHookCopySync = func(*os.File) error { return syncErr }
	t.Cleanup(func() { testHookCopySync = nil })

	_, err := Copy(src, dst)
	if !errors.Is(err, syncErr) {
		t.Fatalf("Copy() error = %v; want %v", err, syncErr)
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("destination exists after a failed sync: %v", err)
	}
	assertNoStagingFiles(t, dir)
}

// Fixed whole-second times are representable on every common filesystem.
var (
	fixtureMtime = time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	fixtureAtime = time.Date(2002, 3, 4, 5, 6, 7, 0, time.UTC)
)

// writeTimedFixture writes path and sets its times to the fixture times.
func writeTimedFixture(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("timed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fixtureAtime, fixtureMtime); err != nil {
		t.Fatal(err)
	}
}

// assertFixtureTimes checks dst carries the fixture times. Stat before any
// read of dst so the access time is not bumped.
func assertFixtureTimes(t *testing.T, dst string) {
	t.Helper()
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.ModTime(); !got.Equal(fixtureMtime) {
		t.Errorf("destination mtime = %v; want %v", got, fixtureMtime)
	}
	if runtime.GOOS == "linux" {
		if got := atime(info); !got.Equal(fixtureAtime) {
			t.Errorf("destination atime = %v; want %v", got, fixtureAtime)
		}
	}
}

func TestCopyPreservesTimes(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source.txt"), filepath.Join(dir, "dest.txt")
	writeTimedFixture(t, src)
	if _, err := Copy(src, dst); err != nil {
		t.Fatalf("Copy() error: %v", err)
	}
	assertFixtureTimes(t, dst)
}

func TestCopyNoPreserveTimes(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source.txt"), filepath.Join(dir, "dest.txt")
	writeTimedFixture(t, src)
	// Allow for coarse filesystem timestamp resolution.
	start := time.Now().Add(-2 * time.Second)
	f := Flow{NoPreserveTimes: true}
	if _, err := f.Copy(src, dst); err != nil {
		t.Fatalf("Copy() error: %v", err)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.ModTime(); got.Before(start) {
		t.Errorf("destination mtime = %v; want copy time (after %v)", got, start)
	}
}

func TestCopyLeavesNoTempOnSuccess(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "source.txt")
	dstPath := filepath.Join(dstDir, "dest.txt")

	if err := os.WriteFile(srcPath, []byte("Hello World"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Copy(srcPath, dstPath); err != nil {
		t.Fatalf("Copy() error: %v", err)
	}

	temps, err := filepath.Glob(filepath.Join(dstDir, ".fileflow-*"))
	if err != nil {
		t.Fatalf("glob temp files: %v", err)
	}
	if len(temps) != 0 {
		t.Errorf("temporary files left after Copy(): %v", temps)
	}

	entries, err := os.ReadDir(dstDir)
	if err != nil {
		t.Fatalf("read destination directory: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(dstPath) {
		t.Errorf("destination directory entries = %v; want only %q", entries, filepath.Base(dstPath))
	}
}

func TestCopyConflictReturnsFinalPath(t *testing.T) {
	tempDir := t.TempDir()

	srcPath := filepath.Join(tempDir, "source.txt")
	dstPath := filepath.Join(tempDir, "dest.txt")
	srcContent := []byte("Hello World")
	dstContent := []byte("Different content")

	if err := os.WriteFile(srcPath, srcContent, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstPath, dstContent, 0644); err != nil {
		t.Fatal(err)
	}

	final, err := Copy(srcPath, dstPath)
	if err != nil {
		t.Fatalf("Copy() error: %v", err)
	}

	wantPath := filepath.Join(tempDir, "dest-1.txt")
	if final != wantPath {
		t.Errorf("Copy() = %v; want %v", final, wantPath)
	}

	got, err := os.ReadFile(final)
	if err != nil {
		t.Fatalf("reading final destination file error: %v", err)
	}
	if !bytes.Equal(got, srcContent) {
		t.Errorf("final file content = %q; want %q", got, srcContent)
	}

	// Original destination must be untouched.
	orig, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("reading original destination file error: %v", err)
	}
	if !bytes.Equal(orig, dstContent) {
		t.Errorf("original destination content = %q; want %q", orig, dstContent)
	}
}

func TestCopyIdenticalReturnsDst(t *testing.T) {
	tempDir := t.TempDir()

	srcPath := filepath.Join(tempDir, "source.txt")
	dstPath := filepath.Join(tempDir, "dest.txt")
	content := []byte("Hello World")

	if err := os.WriteFile(srcPath, content, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstPath, content, 0644); err != nil {
		t.Fatal(err)
	}

	final, err := Copy(srcPath, dstPath)
	if err != nil {
		t.Fatalf("Copy() error: %v", err)
	}

	if final != dstPath {
		t.Errorf("Copy() = %v; want %v", final, dstPath)
	}

	if Exists(filepath.Join(tempDir, "dest-1.txt")) {
		t.Errorf("Copy() created a -1 file for an identical destination")
	}
}

func TestCopySamePath(t *testing.T) {
	tempDir := t.TempDir()

	srcPath := filepath.Join(tempDir, "source.txt")
	if err := os.WriteFile(srcPath, []byte("Hello World"), 0644); err != nil {
		t.Fatal(err)
	}

	final, err := Copy(srcPath, srcPath)
	if !errors.Is(err, ErrSameFile) {
		t.Errorf("Copy() error = %v; want %v", err, ErrSameFile)
	}
	if final != "" {
		t.Errorf("Copy() = %q; want empty string", final)
	}
}

func TestExists(t *testing.T) {
	tempDir := t.TempDir()

	existingFile := filepath.Join(tempDir, "exists.txt")
	nonExistingFile := filepath.Join(tempDir, "does_not_exist.txt")

	if err := os.WriteFile(existingFile, []byte("Hello"), 0644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		file     string
		expected bool
	}{
		{existingFile, true},
		{nonExistingFile, false},
	}

	for _, tt := range tests {
		result := Exists(tt.file)
		if result != tt.expected {
			t.Errorf("FileExists(%q) = %v; want %v", tt.file, result, tt.expected)
		}
	}
}

func TestExistsOnDirectory(t *testing.T) {
	tempDir := t.TempDir()

	if Exists(tempDir) {
		t.Errorf("Exists(%q) = true for a directory; want false", tempDir)
	}
}

func TestMove(t *testing.T) {
	tempDir := t.TempDir()

	srcPath := filepath.Join(tempDir, "source.txt")
	dstPath := filepath.Join(tempDir, "dest.txt")
	content := []byte("Hello World")

	if err := os.WriteFile(srcPath, content, 0644); err != nil {
		t.Fatal(err)
	}

	finalDst, err := Move(srcPath, dstPath)
	if err != nil {
		t.Fatalf("SafeMoveFileEfficient() error: %v", err)
	}

	if finalDst != dstPath {
		t.Errorf("SafeMoveFileEfficient() = %v; want %v", finalDst, dstPath)
	}

	if _, err := os.Stat(srcPath); !os.IsNotExist(err) {
		t.Errorf("Source file still exists after move")
	}

	dstContent, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("Reading destination file error: %v", err)
	}

	if !bytes.Equal(content, dstContent) {
		t.Errorf("Destination file content = %s; want %s", dstContent, content)
	}
}

func TestMoveConflict(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "source.txt")
	dst := filepath.Join(tempDir, "dest.txt")
	srcContent := []byte("source content")
	dstContent := []byte("destination content")

	if err := os.WriteFile(src, srcContent, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, dstContent, 0644); err != nil {
		t.Fatal(err)
	}
	final, err := Move(src, dst)
	if err != nil {
		t.Fatalf("Move() error: %v", err)
	}

	want := filepath.Join(tempDir, "dest-1.txt")
	if final != want {
		t.Errorf("Move() = %v; want %v", final, want)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source still exists after Move(): %v", err)
	}
	got, err := os.ReadFile(final)
	if err != nil {
		t.Fatalf("reading Move() destination: %v", err)
	}
	if !bytes.Equal(got, srcContent) {
		t.Errorf("Move() destination content = %q; want %q", got, srcContent)
	}
	original, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("reading original destination after Move(): %v", err)
	}
	if !bytes.Equal(original, dstContent) {
		t.Errorf("original destination content after Move() = %q; want %q", original, dstContent)
	}
}

func TestMoveIdenticalDst(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "source.txt")
	dst := filepath.Join(tempDir, "dest.txt")
	content := []byte("identical content")

	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, content, 0644); err != nil {
		t.Fatal(err)
	}
	final, err := Move(src, dst)
	if err != nil {
		t.Fatalf("Move() error: %v", err)
	}
	if final != dst {
		t.Errorf("Move() = %v; want %v", final, dst)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source still exists after Move() to identical destination: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("reading destination after Move(): %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("destination content after Move() = %q; want %q", got, content)
	}
}

func TestRenameCreatesDirs(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "source.txt")
	dst := filepath.Join(tempDir, "nested", "nonexistent", "dir", "dest.txt")
	content := []byte("rename me")

	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}
	final, err := Rename(src, dst)
	if err != nil {
		t.Fatalf("Rename() error: %v", err)
	}
	if final != dst {
		t.Errorf("Rename() = %v; want %v", final, dst)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("reading destination after Rename(): %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("destination content after Rename() = %q; want %q", got, content)
	}
}

func TestRenameConflict(t *testing.T) {
	tempDir := t.TempDir()
	src := filepath.Join(tempDir, "source.txt")
	dst := filepath.Join(tempDir, "dest.txt")
	srcContent := []byte("source content")
	dstContent := []byte("destination content")

	if err := os.WriteFile(src, srcContent, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, dstContent, 0644); err != nil {
		t.Fatal(err)
	}
	final, err := Rename(src, dst)
	if err != nil {
		t.Fatalf("Rename() error: %v", err)
	}

	want := filepath.Join(tempDir, "dest-1.txt")
	if final != want {
		t.Errorf("Rename() = %v; want %v", final, want)
	}
	got, err := os.ReadFile(final)
	if err != nil {
		t.Fatalf("reading Rename() destination: %v", err)
	}
	if !bytes.Equal(got, srcContent) {
		t.Errorf("Rename() destination content = %q; want %q", got, srcContent)
	}
	original, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("reading original destination after Rename(): %v", err)
	}
	if !bytes.Equal(original, dstContent) {
		t.Errorf("original destination content after Rename() = %q; want %q", original, dstContent)
	}
}

func TestCustomFindAvailableName(t *testing.T) {
	tempDir := t.TempDir()

	src := filepath.Join(tempDir, "source.txt")
	dst := filepath.Join(tempDir, "dest.txt")
	srcContent := []byte("source content")
	dstContent := []byte("destination content")

	if err := os.WriteFile(src, srcContent, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, dstContent, 0644); err != nil {
		t.Fatal(err)
	}

	// A custom namer appends "_custom" to the name instead of incrementing.
	f := Flow{
		FindAvailableName: func(baseName string) (string, error) {
			ext := filepath.Ext(baseName)
			return baseName[:len(baseName)-len(ext)] + "_custom" + ext, nil
		},
	}

	// A Move conflict must resolve through the custom namer.
	final, err := f.Move(src, dst)
	if err != nil {
		t.Fatalf("Flow.Move() error: %v", err)
	}

	want := filepath.Join(tempDir, "dest_custom.txt")
	if final != want {
		t.Errorf("Flow.Move() = %v; want %v", final, want)
	}
	got, err := os.ReadFile(final)
	if err != nil {
		t.Fatalf("reading custom destination: %v", err)
	}
	if !bytes.Equal(got, srcContent) {
		t.Errorf("custom destination content = %q; want %q", got, srcContent)
	}

	// A Copy conflict resolves through the same custom namer — but the
	// namer always returns dest_custom.txt, which the Move above already
	// occupies. Copy must refuse to overwrite it and give up, leaving the
	// moved file intact. (The old implementation silently clobbered it.)
	src2 := filepath.Join(tempDir, "source2.txt")
	src2Content := []byte("another source")
	if err := os.WriteFile(src2, src2Content, 0644); err != nil {
		t.Fatal(err)
	}
	_, err = f.Copy(src2, dst)
	if !errors.Is(err, ErrMaxAttemptsReached) {
		t.Fatalf("Flow.Copy() error = %v; want ErrMaxAttemptsReached", err)
	}
	got, err = os.ReadFile(want)
	if err != nil {
		t.Fatalf("reading custom destination after refused copy: %v", err)
	}
	if !bytes.Equal(got, srcContent) {
		t.Errorf("custom destination was clobbered: content = %q; want %q", got, srcContent)
	}
}

// TestFindAvailableNameSubdir covers a namer that routes a conflict into a
// directory that does not exist yet. Copy, Move, and Rename must create it
// (unless NoCreateDirs is set) and publish through the resolved path.
func TestFindAvailableNameSubdir(t *testing.T) {
	ops := map[string]func(f *Flow, src, dst string) (string, error){
		"Copy":   func(f *Flow, src, dst string) (string, error) { return f.Copy(src, dst) },
		"Move":   func(f *Flow, src, dst string) (string, error) { return f.Move(src, dst) },
		"Rename": func(f *Flow, src, dst string) (string, error) { return f.Rename(src, dst) },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			setup := func(t *testing.T) (dir, src, dst, conflict string) {
				t.Helper()
				dir = t.TempDir()
				src = filepath.Join(dir, "src.txt")
				dst = filepath.Join(dir, "dst.txt")
				conflict = filepath.Join(dir, "conflicts", "dst.txt")
				if err := os.WriteFile(src, []byte("data"), 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dst, []byte("taken"), 0644); err != nil {
					t.Fatal(err)
				}
				return dir, src, dst, conflict
			}
			namer := func(conflict string) func(string) (string, error) {
				return func(string) (string, error) { return conflict, nil }
			}

			t.Run("CreatesDir", func(t *testing.T) {
				_, src, dst, conflict := setup(t)
				f := Flow{FindAvailableName: namer(conflict)}
				final, err := op(&f, src, dst)
				if err != nil {
					t.Fatalf("%s() error: %v", name, err)
				}
				if final != conflict {
					t.Errorf("%s() = %q; want %q", name, final, conflict)
				}
				assertContents(t, final, []byte("data"))
				assertContents(t, dst, []byte("taken"))
				if name == "Copy" {
					assertContents(t, src, []byte("data"))
				} else if Exists(src) {
					t.Errorf("%s left the source behind", name)
				}
			})

			t.Run("NoCreateDirs", func(t *testing.T) {
				_, src, dst, conflict := setup(t)
				f := Flow{NoCreateDirs: true, FindAvailableName: namer(conflict)}
				final, err := op(&f, src, dst)
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("%s() error = %v; want fs.ErrNotExist", name, err)
				}
				if final != "" {
					t.Errorf("%s() = %q; want empty path", name, final)
				}
				if _, err := os.Stat(filepath.Dir(conflict)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s created the conflict directory with NoCreateDirs", name)
				}
				assertContents(t, src, []byte("data"))
				assertContents(t, dst, []byte("taken"))
			})
		})
	}
}

// TestCopyNameTakenAfterResolve covers a name another writer claims between
// resolveDst choosing it and the publish rename. The namer returns a free
// candidate but creates it before returning, so the first publish fails with
// fs.ErrExist; Copy must re-resolve, choose the next free name, and publish
// there without clobbering the racer's file.
func TestCopyNameTakenAfterResolve(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	dst := filepath.Join(dir, "dst.txt")
	srcContent := []byte("source data")
	if err := os.WriteFile(src, srcContent, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("taken"), 0644); err != nil {
		t.Fatal(err)
	}

	claimed := filepath.Join(dir, "dst-1.txt")
	free := filepath.Join(dir, "dst-2.txt")
	racerContent := []byte("racer's data, do not clobber")
	calls := 0
	f := Flow{FindAvailableName: func(string) (string, error) {
		calls++
		if calls == 1 {
			if err := os.WriteFile(claimed, racerContent, 0644); err != nil {
				return "", err
			}
			return claimed, nil
		}
		return free, nil
	}}

	final, err := f.Copy(src, dst)
	if err != nil {
		t.Fatalf("Copy() error: %v", err)
	}
	if final != free {
		t.Errorf("Copy() = %q; want %q", final, free)
	}
	assertContents(t, final, srcContent)
	assertContents(t, claimed, racerContent)
	assertContents(t, dst, []byte("taken"))
}

func TestFindAvailableNameInc(t *testing.T) {
	tempDir := t.TempDir()

	baseName := filepath.Join(tempDir, "testfile.txt")

	// Create a file to ensure the name needs to be incremented
	if err := os.WriteFile(baseName, []byte("Hello World"), 0644); err != nil {
		t.Fatal(err)
	}

	newName, err := FindAvailableNameInc(baseName)
	if err != nil {
		t.Fatalf("FindAvailableNameInc() error: %v", err)
	}

	expectedName := baseName[:len(baseName)-4] + "-1.txt"
	if newName != expectedName {
		t.Errorf("FindAvailableNameInc() = %v; want %v", newName, expectedName)
	}

	// Create -1 file and test -2
	if err := os.WriteFile(newName, []byte("Hello World"), 0644); err != nil {
		t.Fatal(err)
	}

	newName2, err := FindAvailableNameInc(baseName)
	if err != nil {
		t.Fatalf("FindAvailableNameInc() second call error: %v", err)
	}

	expectedName2 := baseName[:len(baseName)-4] + "-2.txt"
	if newName2 != expectedName2 {
		t.Errorf("FindAvailableNameInc() second call = %v; want %v", newName2, expectedName2)
	}

	// Test file without extension
	baseNameNoExt := filepath.Join(tempDir, "testfile")
	if err := os.WriteFile(baseNameNoExt, []byte("Hello World"), 0644); err != nil {
		t.Fatal(err)
	}

	newName3, err := FindAvailableNameInc(baseNameNoExt)
	if err != nil {
		t.Fatalf("FindAvailableNameInc() no extension error: %v", err)
	}

	expectedName3 := baseNameNoExt + "-1"
	if newName3 != expectedName3 {
		t.Errorf("FindAvailableNameInc() no extension = %v; want %v", newName3, expectedName3)
	}

	// A user-supplied name with trailing digits must be preserved, not
	// stripped. Collision on "report-2024.txt" must yield "report-2024-1.txt".
	reportName := filepath.Join(tempDir, "report-2024.txt")
	if err := os.WriteFile(reportName, []byte("Hello World"), 0644); err != nil {
		t.Fatal(err)
	}

	newReport, err := FindAvailableNameInc(reportName)
	if err != nil {
		t.Fatalf("FindAvailableNameInc() report error: %v", err)
	}

	expectedReport := filepath.Join(tempDir, "report-2024-1.txt")
	if newReport != expectedReport {
		t.Errorf("FindAvailableNameInc() = %v; want %v", newReport, expectedReport)
	}

	// A user-supplied name already ending in "-1" must be preserved too:
	// collision on "photo-1.txt" must yield "photo-1-1.txt".
	photoName := filepath.Join(tempDir, "photo-1.txt")
	if err := os.WriteFile(photoName, []byte("Hello World"), 0644); err != nil {
		t.Fatal(err)
	}

	newPhoto, err := FindAvailableNameInc(photoName)
	if err != nil {
		t.Fatalf("FindAvailableNameInc() photo error: %v", err)
	}

	expectedPhoto := filepath.Join(tempDir, "photo-1-1.txt")
	if newPhoto != expectedPhoto {
		t.Errorf("FindAvailableNameInc() = %v; want %v", newPhoto, expectedPhoto)
	}
}

func TestFindAvailableNameIncExhausted(t *testing.T) {
	tempDir := t.TempDir()
	baseName := filepath.Join(tempDir, "base.txt")
	if err := os.WriteFile(baseName, []byte("b"), 0644); err != nil {
		t.Fatal(err)
	}
	// Occupy the base name plus every increment slot -1 through -100.
	for i := 1; i <= 100; i++ {
		name := filepath.Join(tempDir, fmt.Sprintf("base-%d.txt", i))
		if err := os.WriteFile(name, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	got, err := FindAvailableNameInc(baseName)
	if !errors.Is(err, ErrMaxAttemptsReached) {
		t.Errorf("FindAvailableNameInc() error = %v; want %v", err, ErrMaxAttemptsReached)
	}
	if got != "" {
		t.Errorf("FindAvailableNameInc() = %q; want empty string", got)
	}
}

func TestFindAvailableNameAuto(t *testing.T) {
	tempDir := t.TempDir()

	write := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(tempDir, name), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name     string
		existing []string
		input    string
		want     string
	}{
		{
			name:     "no trailing counter appends",
			existing: []string{"file.txt"},
			input:    "file.txt",
			want:     "file-1.txt",
		},
		{
			name:     "one-digit counter continues",
			existing: []string{"one-1.txt", "one-2.txt", "one-3.txt"},
			input:    "one-1.txt",
			want:     "one-4.txt",
		},
		{
			name:     "two-digit counter continues",
			existing: []string{"log-10.txt"},
			input:    "log-10.txt",
			want:     "log-11.txt",
		},
		{
			name:     "three-digit suffix appends",
			existing: []string{"report-2024.txt"},
			input:    "report-2024.txt",
			want:     "report-2024-1.txt",
		},
		{
			name:     "boundary three-digit appends",
			existing: []string{"img-100.txt"},
			input:    "img-100.txt",
			want:     "img-100-1.txt",
		},
		{
			name:     "no extension continues",
			existing: []string{"noext-2"},
			input:    "noext-2",
			want:     "noext-3",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, name := range tt.existing {
				write(name)
			}

			got, err := FindAvailableNameAuto(filepath.Join(tempDir, tt.input))
			if err != nil {
				t.Fatalf("FindAvailableNameAuto() error: %v", err)
			}

			want := filepath.Join(tempDir, tt.want)
			if got != want {
				t.Errorf("FindAvailableNameAuto(%q) = %v; want %v", tt.input, got, want)
			}
		})
	}
}

func TestFindAvailableNameTS(t *testing.T) {
	tempDir := t.TempDir()

	baseName := filepath.Join(tempDir, "testfile.txt")

	// Create initial file
	if err := os.WriteFile(baseName, []byte("Hello World"), 0644); err != nil {
		t.Fatal(err)
	}

	// Test timestamp suffix format
	newName, err := FindAvailableNameTS(baseName)
	if err != nil {
		t.Fatalf("FindAvailableNameTS() error: %v", err)
	}

	// Check that name follows pattern: basename-YYYYMMDD-hhmmss-.ext
	tsPattern := regexp.MustCompile(`-\d{8}-\d{6}\.\d{9}\.txt$`)
	if !tsPattern.MatchString(newName) {
		t.Errorf("FindAvailableNameTS() = %v; want timestamp suffix matching pattern %v",
			newName, tsPattern)
	}

	// Create file with first timestamp and test second timestamp
	if err := os.WriteFile(newName, []byte("Hello World"), 0644); err != nil {
		t.Fatal(err)
	}

	newName2, err := FindAvailableNameTS(baseName)
	if err != nil {
		t.Fatalf("FindAvailableNameTS() second call error: %v, firstname: %v", err, newName)
	}

	// Verify the second name follows the timestamp pattern. When the platform's
	// clock is too coarse to tell the two calls apart, the identical timestamp
	// is already taken and the name gets the conflict counter instead: the
	// first name with "-1", and nothing else, is accepted.
	collided := strings.TrimSuffix(newName, ".txt") + "-1.txt"
	if !tsPattern.MatchString(newName2) && newName2 != collided {
		t.Errorf("FindAvailableNameTS() = %v; want timestamp suffix matching %v or %v",
			newName2, tsPattern, collided)
	}

	// Test file without extension
	baseNameNoExt := filepath.Join(tempDir, "testfile")
	if err := os.WriteFile(baseNameNoExt, []byte("Hello World"), 0644); err != nil {
		t.Fatal(err)
	}

	newName3, err := FindAvailableNameTS(baseNameNoExt)
	if err != nil {
		t.Fatalf("FindAvailableNameTS() no extension error: %v", err)
	}

	// Check timestamp suffix without extension
	tsPatternNoExt := regexp.MustCompile(`-\d{8}-\d{6}\.\d{9}$`)
	if !tsPatternNoExt.MatchString(newName3) {
		t.Errorf("FindAvailableNameTS() = %v; want timestamp suffix without extension", newName3)
	}

	// Preserve the complete original name, including a trailing numeric suffix.
	preservedBaseName := filepath.Join(tempDir, "myfile-2024.txt")
	if err := os.WriteFile(preservedBaseName, []byte("Hello World"), 0644); err != nil {
		t.Fatal(err)
	}

	preservedName, err := FindAvailableNameTS(preservedBaseName)
	if err != nil {
		t.Fatalf("FindAvailableNameTS() preserved name error: %v", err)
	}

	preservedPattern := regexp.MustCompile(`^` + regexp.QuoteMeta(filepath.Join(tempDir, "myfile-2024-")) + `\d{8}-\d{6}\.\d{9}\.txt$`)
	if !preservedPattern.MatchString(preservedName) {
		t.Errorf("FindAvailableNameTS() = %v; want full original name preserved with timestamp", preservedName)
	}
}

func TestFindAvailableNameCont(t *testing.T) {
	tempDir := t.TempDir()

	// (a) A name with no trailing counter behaves like Inc: file.txt -> file-1.txt.
	fileTxt := filepath.Join(tempDir, "file.txt")
	if err := os.WriteFile(fileTxt, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err := FindAvailableNameCont(fileTxt)
	if err != nil {
		t.Fatalf("FindAvailableNameCont() error: %v", err)
	}
	if want := filepath.Join(tempDir, "file-1.txt"); got != want {
		t.Errorf("FindAvailableNameCont(%q) = %v; want %v", fileTxt, got, want)
	}

	// (b) A trailing counter continues the sequence: with file-1/2/3 present,
	// Cont("file-1.txt") skips ahead to the next free slot, file-4.txt.
	// (d) The extension is preserved throughout.
	for i := 1; i <= 3; i++ {
		name := filepath.Join(tempDir, fmt.Sprintf("file-%d.txt", i))
		if err := os.WriteFile(name, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	got, err = FindAvailableNameCont(filepath.Join(tempDir, "file-1.txt"))
	if err != nil {
		t.Fatalf("FindAvailableNameCont() error: %v", err)
	}
	if want := filepath.Join(tempDir, "file-4.txt"); got != want {
		t.Errorf("FindAvailableNameCont(file-1.txt) = %v; want %v", got, want)
	}

	// (e) A name without an extension works.
	noExt := filepath.Join(tempDir, "noext")
	if err := os.WriteFile(noExt, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err = FindAvailableNameCont(noExt)
	if err != nil {
		t.Fatalf("FindAvailableNameCont() no-ext error: %v", err)
	}
	if want := filepath.Join(tempDir, "noext-1"); got != want {
		t.Errorf("FindAvailableNameCont(noext) = %v; want %v", got, want)
	}

	// (f) Meaningful-digits caveat. This is the DOCUMENTED behavior of Cont: a
	// trailing -N is always treated as a counter, even when the digits are
	// meaningful (like a year). report-2024.txt therefore continues as
	// report-2025.txt rather than report-2024-1.txt.
	report := filepath.Join(tempDir, "report-2024.txt")
	if err := os.WriteFile(report, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err = FindAvailableNameCont(report)
	if err != nil {
		t.Fatalf("FindAvailableNameCont() report error: %v", err)
	}
	if want := filepath.Join(tempDir, "report-2025.txt"); got != want {
		t.Errorf("FindAvailableNameCont(report-2024.txt) = %v; want %v", got, want)
	}
}

func TestFindAvailableNameContDownload(t *testing.T) {
	// (c) The end-to-end download scenario: a destination directory already
	// holds file-1/2/3 with distinct contents. Moving three new distinct files
	// requested as file-1/2/3 lands them at file-4/5/6.
	tempDir := t.TempDir()
	dstDir := filepath.Join(tempDir, "downloads")
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		name := filepath.Join(dstDir, fmt.Sprintf("file-%d.txt", i))
		if err := os.WriteFile(name, []byte(fmt.Sprintf("existing-%d", i)), 0644); err != nil {
			t.Fatal(err)
		}
	}

	f := Flow{FindAvailableName: FindAvailableNameCont}

	wantNames := []string{"file-4.txt", "file-5.txt", "file-6.txt"}
	for i := 1; i <= 3; i++ {
		src := filepath.Join(tempDir, fmt.Sprintf("new-%d.txt", i))
		content := []byte(fmt.Sprintf("new distinct content %d", i))
		if err := os.WriteFile(src, content, 0644); err != nil {
			t.Fatal(err)
		}
		requested := filepath.Join(dstDir, fmt.Sprintf("file-%d.txt", i))
		final, err := f.Move(src, requested)
		if err != nil {
			t.Fatalf("Flow.Move() error: %v", err)
		}
		want := filepath.Join(dstDir, wantNames[i-1])
		if final != want {
			t.Errorf("Flow.Move() = %v; want %v", final, want)
		}
		got, err := os.ReadFile(final)
		if err != nil {
			t.Fatalf("reading moved file: %v", err)
		}
		if !bytes.Equal(got, content) {
			t.Errorf("moved content = %q; want %q", got, content)
		}
	}
}

func TestFlowZeroValue(t *testing.T) {
	tempDir := t.TempDir()
	var f Flow

	dstDir := filepath.Join(tempDir, "sub")
	dst := filepath.Join(dstDir, "dest.txt")

	// The first move creates the nested directory and the destination.
	src1 := filepath.Join(tempDir, "src1.txt")
	if err := os.WriteFile(src1, []byte("first"), 0644); err != nil {
		t.Fatal(err)
	}
	final1, err := f.Move(src1, dst)
	if err != nil {
		t.Fatalf("Flow.Move() error: %v", err)
	}
	if final1 != dst {
		t.Errorf("Flow.Move() = %v; want %v", final1, dst)
	}

	// The directory must have been created with the default mode.
	info, err := os.Stat(dstDir)
	if err != nil {
		t.Fatalf("stat created directory: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("%q is not a directory", dstDir)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode() & fs.ModePerm; perm&^fs.FileMode(DefaultDirMode) != 0 {
			t.Errorf("created directory perm = %v; want no bits outside %v", perm, fs.FileMode(DefaultDirMode))
		}
	}

	// A second move onto the now-existing, differing destination resolves the
	// conflict with a -1 suffix.
	src2 := filepath.Join(tempDir, "src2.txt")
	if err := os.WriteFile(src2, []byte("second"), 0644); err != nil {
		t.Fatal(err)
	}
	final2, err := f.Move(src2, dst)
	if err != nil {
		t.Fatalf("Flow.Move() error: %v", err)
	}
	if want := filepath.Join(dstDir, "dest-1.txt"); final2 != want {
		t.Errorf("Flow.Move() = %v; want %v", final2, want)
	}
}

func TestFlowDirMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("directory permission bits are not honored on %s", runtime.GOOS)
	}

	tempDir := t.TempDir()
	f := Flow{DirMode: 0700}

	src := filepath.Join(tempDir, "source.txt")
	if err := os.WriteFile(src, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}

	nestedDir := filepath.Join(tempDir, "nested")
	dst := filepath.Join(nestedDir, "dest.txt")
	if _, err := f.Copy(src, dst); err != nil {
		t.Fatalf("Flow.Copy() error: %v", err)
	}

	info, err := os.Stat(nestedDir)
	if err != nil {
		t.Fatalf("stat created directory: %v", err)
	}
	// Tolerant of umask: assert no permission bits fall outside 0700.
	if perm := info.Mode() & fs.ModePerm; perm&^fs.FileMode(0700) != 0 {
		t.Errorf("created directory perm = %v; want no bits outside 0700", perm)
	}
}

func TestCopyCreatesDirs(t *testing.T) {
	tempDir := t.TempDir()

	src := filepath.Join(tempDir, "source.txt")
	content := []byte("hello")
	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}

	nestedDir := filepath.Join(tempDir, "a", "b", "c")
	dst := filepath.Join(nestedDir, "dest.txt")

	final, err := Copy(src, dst)
	if err != nil {
		t.Fatalf("Copy() error: %v", err)
	}
	if final != dst {
		t.Errorf("Copy() = %v; want %v", final, dst)
	}

	info, err := os.Stat(nestedDir)
	if err != nil {
		t.Fatalf("stat created directory: %v", err)
	}
	if !info.IsDir() {
		t.Fatalf("%q is not a directory", nestedDir)
	}

	got, err := os.ReadFile(final)
	if err != nil {
		t.Fatalf("reading copied file: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("copied content = %q; want %q", got, content)
	}
}

func TestNoCreateDirs(t *testing.T) {
	f := Flow{NoCreateDirs: true}

	// (a) Copy into a missing directory fails with fs.ErrNotExist.
	t.Run("CopyMissingDir", func(t *testing.T) {
		tempDir := t.TempDir()
		src := filepath.Join(tempDir, "source.txt")
		if err := os.WriteFile(src, []byte("hello"), 0644); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(tempDir, "missing", "dest.txt")
		if _, err := f.Copy(src, dst); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Copy() error = %v; want fs.ErrNotExist", err)
		}
	})

	// (b) Rename into a missing directory fails with fs.ErrNotExist.
	t.Run("RenameMissingDir", func(t *testing.T) {
		tempDir := t.TempDir()
		src := filepath.Join(tempDir, "source.txt")
		if err := os.WriteFile(src, []byte("hello"), 0644); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(tempDir, "missing", "dest.txt")
		if _, err := f.Rename(src, dst); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Rename() error = %v; want fs.ErrNotExist", err)
		}
	})

	// (c) Both succeed when the destination directory exists.
	t.Run("CopyExistingDir", func(t *testing.T) {
		tempDir := t.TempDir()
		src := filepath.Join(tempDir, "source.txt")
		content := []byte("hello")
		if err := os.WriteFile(src, content, 0644); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(tempDir, "dest.txt")
		final, err := f.Copy(src, dst)
		if err != nil {
			t.Fatalf("Copy() error: %v", err)
		}
		got, err := os.ReadFile(final)
		if err != nil {
			t.Fatalf("reading copied file: %v", err)
		}
		if !bytes.Equal(got, content) {
			t.Errorf("copied content = %q; want %q", got, content)
		}
	})

	t.Run("RenameExistingDir", func(t *testing.T) {
		tempDir := t.TempDir()
		src := filepath.Join(tempDir, "source.txt")
		content := []byte("hello")
		if err := os.WriteFile(src, content, 0644); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(tempDir, "dest.txt")
		final, err := f.Rename(src, dst)
		if err != nil {
			t.Fatalf("Rename() error: %v", err)
		}
		got, err := os.ReadFile(final)
		if err != nil {
			t.Fatalf("reading renamed file: %v", err)
		}
		if !bytes.Equal(got, content) {
			t.Errorf("renamed content = %q; want %q", got, content)
		}
	})
}

func TestSymlinkAndDirSourceRejected(t *testing.T) {
	cases := []struct {
		name string
		op   func(Flow, string, string) (string, error)
	}{
		{"Move", func(f Flow, src, dst string) (string, error) { return f.Move(src, dst) }},
		{"Copy", func(f Flow, src, dst string) (string, error) { return f.Copy(src, dst) }},
		{"Rename", func(f Flow, src, dst string) (string, error) { return f.Rename(src, dst) }},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/symlink", func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "target.txt")
			if err := os.WriteFile(target, []byte("data"), 0644); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, "link.txt")
			if err := os.Symlink(target, link); err != nil {
				t.Skip("symlink not supported:", err)
			}
			dst := filepath.Join(dir, "dst.txt")
			_, err := tc.op(Flow{}, link, dst)
			if !errors.Is(err, fs.ErrInvalid) {
				t.Fatalf("%s(symlink) error = %v; want fs.ErrInvalid", tc.name, err)
			}
			var moveErr *ErrFailedMovingFile
			if !errors.As(err, &moveErr) {
				t.Fatalf("%s(symlink) error not *ErrFailedMovingFile: %T", tc.name, err)
			}
		})
		t.Run(tc.name+"/directory", func(t *testing.T) {
			dir := t.TempDir()
			sub := filepath.Join(dir, "subdir")
			if err := os.Mkdir(sub, 0755); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(dir, "dst.txt")
			_, err := tc.op(Flow{}, sub, dst)
			if !errors.Is(err, fs.ErrInvalid) {
				t.Fatalf("%s(directory) error = %v; want fs.ErrInvalid", tc.name, err)
			}
		})
	}
}

func TestAllowOverwriteFallback(t *testing.T) {
	// Verify the field exists and defaults to false, and that
	// setting it to true doesn't break normal operation.
	t.Run("default is false", func(t *testing.T) {
		var f Flow
		if f.AllowOverwriteFallback {
			t.Error("AllowOverwriteFallback default should be false")
		}
	})
	t.Run("rename with fallback true succeeds", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		if err := os.WriteFile(src, []byte("hello"), 0644); err != nil {
			t.Fatal(err)
		}
		f := Flow{AllowOverwriteFallback: true}
		final, err := f.Rename(src, dst)
		if err != nil {
			t.Fatalf("Rename with AllowOverwriteFallback=true error: %v", err)
		}
		if final != dst {
			t.Errorf("final = %q; want %q", final, dst)
		}
	})
	t.Run("copy with fallback true succeeds", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		if err := os.WriteFile(src, []byte("hello"), 0644); err != nil {
			t.Fatal(err)
		}
		f := Flow{AllowOverwriteFallback: true}
		final, err := f.Copy(src, dst)
		if err != nil {
			t.Fatalf("Copy with AllowOverwriteFallback=true error: %v", err)
		}
		if final != dst {
			t.Errorf("final = %q; want %q", final, dst)
		}
	})
}

func TestErrorWrappingAndQuoting(t *testing.T) {
	t.Run("ErrorStringsQuotePaths", func(t *testing.T) {
		moveErr := &ErrFailedMovingFile{Src: "a b.txt", Dst: "c d.txt", Err: fs.ErrPermission}
		wantMove := `failed moving file "a b.txt" to "c d.txt": ` + fs.ErrPermission.Error()
		if got := moveErr.Error(); got != wantMove {
			t.Errorf("ErrFailedMovingFile.Error() = %q; want %q", got, wantMove)
		}

		rmErr := &ErrFailedRemovingOriginal{File: "a b.txt", Err: fs.ErrPermission}
		wantRm := `failed removing original file "a b.txt": ` + fs.ErrPermission.Error()
		if got := rmErr.Error(); got != wantRm {
			t.Errorf("ErrFailedRemovingOriginal.Error() = %q; want %q", got, wantRm)
		}
	})

	t.Run("CopyMoveRenameReplaceWrapInErrFailedMovingFile", func(t *testing.T) {
		dir := t.TempDir()
		missingSrc := filepath.Join(dir, "missing.txt")
		dst := filepath.Join(dir, "dst.txt")

		ops := []struct {
			name string
			fn   func(string, string) (string, error)
		}{
			{"Move", Move},
			{"Copy", Copy},
			{"Rename", Rename},
			{"Replace", Replace},
		}
		for _, op := range ops {
			_, err := op.fn(missingSrc, dst)
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s() error = %v; want fs.ErrNotExist", op.name, err)
			}
			var moveErr *ErrFailedMovingFile
			if !errors.As(err, &moveErr) {
				t.Fatalf("%s() error %T does not unwrap to *ErrFailedMovingFile", op.name, err)
			}
			if moveErr.Src != missingSrc || moveErr.Dst != dst {
				t.Errorf("%s() ErrFailedMovingFile Src=%q Dst=%q; want %q, %q", op.name, moveErr.Src, moveErr.Dst, missingSrc, dst)
			}
		}
	})
}

// writeSizedFixture writes size bytes of patterned content to path.
func writeSizedFixture(t *testing.T, path string, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i % 251)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	return data
}

// assertNoCopyOutput fails if dst or any fileflow temp file exists in its dir.
func assertNoCopyOutput(t *testing.T, dst string) {
	t.Helper()
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("destination %q exists after cancel: %v", dst, err)
	}
	temps, err := filepath.Glob(filepath.Join(filepath.Dir(dst), ".fileflow-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(temps) != 0 {
		t.Errorf("temporary files left after cancel: %v", temps)
	}
}

func assertContents(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %q: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%q content differs (len %d, want %d)", path, len(got), len(want))
	}
}

func TestContextAlreadyCancelled(t *testing.T) {
	ops := map[string]func(context.Context, string, string) (string, error){
		"CopyContext": CopyContext,
		"MoveContext": MoveContext,
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			srcDir, dstDir := t.TempDir(), t.TempDir()
			src, dst := filepath.Join(srcDir, "src"), filepath.Join(dstDir, "dst")
			data := writeSizedFixture(t, src, 1024)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			final, err := op(ctx, src, dst)
			if final != "" || !errors.Is(err, context.Canceled) {
				t.Fatalf("%s = %q, %v; want \"\", context.Canceled", name, final, err)
			}
			var moveErr *ErrFailedMovingFile
			if !errors.As(err, &moveErr) {
				t.Errorf("error %v is not *ErrFailedMovingFile", err)
			}
			assertNoCopyOutput(t, dst)
			assertContents(t, src, data)
		})
	}
}

func TestCopyContextCancelMidCopy(t *testing.T) {
	srcDir, dstDir := t.TempDir(), t.TempDir()
	src, dst := filepath.Join(srcDir, "src"), filepath.Join(dstDir, "dst")
	data := writeSizedFixture(t, src, 3*copyChunkSize+copyChunkSize/2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	f := Flow{Progress: func(done, total int64) {
		calls++
		cancel()
	}}
	final, err := f.CopyContext(ctx, src, dst)
	if final != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("CopyContext = %q, %v; want \"\", context.Canceled", final, err)
	}
	if calls != 1 {
		t.Errorf("Progress called %d times; want 1", calls)
	}
	assertNoCopyOutput(t, dst)
	assertContents(t, src, data)
}

func TestCopyProgress(t *testing.T) {
	srcDir, dstDir := t.TempDir(), t.TempDir()
	src, dst := filepath.Join(srcDir, "src"), filepath.Join(dstDir, "dst")
	size := int64(3*copyChunkSize + copyChunkSize/2)
	data := writeSizedFixture(t, src, int(size))
	var dones []int64
	f := Flow{Progress: func(done, total int64) {
		if total != size {
			t.Errorf("Progress total = %d; want %d", total, size)
		}
		dones = append(dones, done)
	}}
	final, err := f.Copy(src, dst)
	if err != nil || final != dst {
		t.Fatalf("Copy = %q, %v; want %q, nil", final, err, dst)
	}
	assertContents(t, dst, data)
	if len(dones) < 2 {
		t.Fatalf("Progress called %d times; want >= 2", len(dones))
	}
	for i := 1; i < len(dones); i++ {
		if dones[i] < dones[i-1] {
			t.Errorf("Progress not monotonic: %v", dones)
		}
	}
	if last := dones[len(dones)-1]; last != size {
		t.Errorf("final Progress done = %d; want %d", last, size)
	}

	// An identical destination is deduplicated, so nothing is copied.
	dones = nil
	if final, err := f.Copy(src, dst); err != nil || final != dst {
		t.Fatalf("identical Copy = %q, %v; want %q, nil", final, err, dst)
	}
	if len(dones) != 0 {
		t.Errorf("Progress called %d times for identical destination; want 0", len(dones))
	}
}

func TestCopyDataShortReadsWithEOF(t *testing.T) {
	// A reader returning short reads and n > 0 together with io.EOF.
	data := bytes.Repeat([]byte("abc"), 1000)
	var got bytes.Buffer
	var last int64
	n, err := copyData(context.Background(), &got, &eofReader{data: data, max: 700}, int64(len(data)),
		func(done, _ int64) { last = done })
	if err != nil || n != int64(len(data)) || !bytes.Equal(got.Bytes(), data) || last != n {
		t.Fatalf("copyData = %d, %v (last progress %d); want %d, nil", n, err, last, len(data))
	}
}

// eofReader returns at most max bytes per Read and io.EOF with the final bytes.
type eofReader struct {
	data []byte
	max  int
}

func (r *eofReader) Read(p []byte) (int, error) {
	n := copy(p[:min(len(p), r.max)], r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}

func TestEqualHonoursContext(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	writeSizedFixture(t, a, 64*1024)
	writeSizedFixture(t, b, 64*1024)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if same, err := equal(ctx, a, b); same || !errors.Is(err, context.Canceled) {
		t.Fatalf("equal(cancelled) = %v, %v; want false, context.Canceled", same, err)
	}
	// The same-inode fast path must not bypass cancellation either.
	if same, err := equal(ctx, a, a); same || !errors.Is(err, context.Canceled) {
		t.Fatalf("equal(cancelled, same path) = %v, %v; want false, context.Canceled", same, err)
	}
	if same, err := equal(context.Background(), a, b); !same || err != nil {
		t.Fatalf("equal = %v, %v; want true, nil", same, err)
	}
}

// flipContext reports no error on its first Err call and context.Canceled
// afterwards, cancelling after MoveContext's entry check.
type flipContext struct {
	context.Context
	calls *atomic.Int32
}

var closedDone = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

func (c flipContext) Done() <-chan struct{} { return closedDone }

func (c flipContext) Err() error {
	if c.calls.Add(1) == 1 {
		return nil
	}
	return context.Canceled
}

func TestMoveContextCancelDuringRenameCompare(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	data := writeSizedFixture(t, src, 3<<20)
	other := bytes.Clone(data)
	other[len(other)-1] ^= 0xff
	if err := os.WriteFile(dst, other, 0644); err != nil {
		t.Fatal(err)
	}
	ctx := flipContext{Context: context.Background(), calls: new(atomic.Int32)}
	final, err := MoveContext(ctx, src, dst)
	if final != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("MoveContext = %q, %v; want \"\", context.Canceled", final, err)
	}
	assertContents(t, src, data)
	assertContents(t, dst, other)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("directory entries = %v; want only src and dst", entries)
	}
}

func TestOntoDirectoryResolvesAsConflict(t *testing.T) {
	ops := map[string]func(string, string) (string, error){
		"Move": Move, "Copy": Copy, "Rename": Rename,
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			for _, viaLink := range []bool{false, true} {
				dir := t.TempDir()
				src := filepath.Join(dir, "src.txt")
				if err := os.WriteFile(src, []byte("data"), 0644); err != nil {
					t.Fatal(err)
				}
				dstDir := filepath.Join(dir, "photos")
				if err := os.Mkdir(dstDir, 0755); err != nil {
					t.Fatal(err)
				}
				dst, want := dstDir, filepath.Join(dir, "photos-1")
				if viaLink {
					dst, want = filepath.Join(dir, "dirlink"), filepath.Join(dir, "dirlink-1")
					if err := os.Symlink(dstDir, dst); err != nil {
						t.Skipf("symlinks unavailable: %v", err)
					}
				}

				got, err := op(src, dst)
				if err != nil || got != want {
					t.Fatalf("%s(%q) = %q, %v; want %q, nil", name, dst, got, err, want)
				}
				assertContents(t, got, []byte("data"))
				if entries, err := os.ReadDir(dstDir); err != nil || len(entries) != 0 {
					t.Fatalf("%s wrote into the directory: %v, %v", name, entries, err)
				}
				if srcKept := Exists(src); srcKept != (name == "Copy") {
					t.Fatalf("%s: source exists = %v", name, srcKept)
				}
			}
		})
	}
}

func TestOntoDirectoryUsesStrategy(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	if err := os.WriteFile(src, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "taken")
	if err := os.Mkdir(dst, 0755); err != nil {
		t.Fatal(err)
	}
	errTaken := errors.New("taken")
	f := Flow{FindAvailableName: func(string) (string, error) { return "", errTaken }}
	for name, op := range map[string]func(string, string) (string, error){"Move": f.Move, "Copy": f.Copy, "Rename": f.Rename} {
		got, err := op(src, dst)
		if got != "" || !errors.Is(err, errTaken) {
			t.Errorf("%s = %q, %v; want the strategy's error", name, got, err)
		}
		if err != nil && strings.Count(err.Error(), "failed moving file") != 1 {
			t.Errorf("%s error not wrapped exactly once: %v", name, err)
		}
	}
	assertContents(t, src, []byte("data"))
}

func TestMoveOntoDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	if err := os.WriteFile(src, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst.txt")
	if err := os.Symlink(filepath.Join(dir, "nowhere"), dst); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	got, err := Move(src, dst)
	want := filepath.Join(dir, "dst-1.txt")
	if err != nil || got != want {
		t.Fatalf("Move = %q, %v; want %q, nil", got, err, want)
	}
	if target, err := os.Readlink(dst); err != nil || target != filepath.Join(dir, "nowhere") {
		t.Fatalf("dangling symlink changed: %q, %v", target, err)
	}
}

func TestFindAvailableNameSkipsNonFiles(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "a.txt")
	// a-1.txt is a directory; it is an occupied name, not a free slot.
	if err := os.Mkdir(filepath.Join(dir, "a-1.txt"), 0755); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "a-2.txt")
	for name, fn := range map[string]func(string) (string, error){
		"Inc": FindAvailableNameInc, "Cont": FindAvailableNameCont, "Auto": FindAvailableNameAuto,
	} {
		if got, err := fn(base); err != nil || got != want {
			t.Errorf("FindAvailableName%s = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestMissingSourceHasNoSideEffects(t *testing.T) {
	ops := map[string]func(string, string) (string, error){
		"Move": Move, "Copy": Copy, "Rename": Rename,
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "missing.txt")
			if err := os.Mkdir(filepath.Join(dir, "existing"), 0755); err != nil {
				t.Fatal(err)
			}
			for _, dst := range []string{
				filepath.Join(dir, "new", "deep", "dst.txt"),
				filepath.Join(dir, "existing"),
			} {
				got, err := op(src, dst)
				if got != "" || !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("%s(missing, %q) = %q, %v; want \"\", fs.ErrNotExist", name, dst, got, err)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "new")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s created destination directories for a missing source", name)
			}
		})
	}
}

func TestFindAvailableNameDotfiles(t *testing.T) {
	dir := t.TempDir()
	// A leading dot marks a hidden file, not an extension.
	cases := []struct {
		base, inc, cont, tsPrefix, tsExt string
	}{
		{".bashrc", ".bashrc-1", ".bashrc-1", ".bashrc-", ""},
		{".config.json", ".config-1.json", ".config-1.json", ".config-", ".json"},
		{".env-3", ".env-3-1", ".env-4", ".env-3-", ""},
	}
	for _, c := range cases {
		base := filepath.Join(dir, c.base)
		check := func(fn string, got string, err error, want string) {
			t.Helper()
			if err != nil || filepath.Base(got) != want {
				t.Errorf("%s(%q) = %q, %v; want %q", fn, c.base, filepath.Base(got), err, want)
			}
		}
		got, err := FindAvailableNameInc(base)
		check("FindAvailableNameInc", got, err, c.inc)
		got, err = FindAvailableNameCont(base)
		check("FindAvailableNameCont", got, err, c.cont)
		got, err = FindAvailableNameAuto(base)
		check("FindAvailableNameAuto", got, err, c.cont)

		got, err = FindAvailableNameTS(base)
		tsName := regexp.MustCompile(`^` + regexp.QuoteMeta(c.tsPrefix) + `\d{8}-\d{6}\.\d{9}` + regexp.QuoteMeta(c.tsExt) + `$`)
		if err != nil || !tsName.MatchString(filepath.Base(got)) {
			t.Errorf("FindAvailableNameTS(%q) = %q, %v; want match for %s", c.base, filepath.Base(got), err, tsName)
		}
	}
}

func TestReadersEqualChunkBoundaries(t *testing.T) {
	const chunk = equalChunk
	data := make([]byte, 2*chunk+1)
	for i := range data {
		data[i] = byte(i % 251)
	}
	flip := func(n, at int) []byte {
		b := append([]byte(nil), data[:n]...)
		b[at] ^= 0xff
		return b
	}
	tests := []struct {
		name string
		a, b []byte
		hint int64
		want bool
	}{
		{"one chunk", data[:chunk], data[:chunk], 0, true},
		{"two chunks", data[:2*chunk], data[:2*chunk], 0, true},
		{"two chunks plus one", data, data, 0, true},
		{"prefix ends on boundary", data[:chunk], data[:chunk+1], 0, false},
		{"longer ends on boundary", data[:chunk+1], data[:chunk], 0, false},
		{"prefix of two chunks", data[:2*chunk], data, 0, false},
		{"differs at first byte of second chunk", data[:2*chunk], flip(2*chunk, chunk), 0, false},
		{"differs at last byte of first chunk", data[:2*chunk], flip(2*chunk, chunk-1), 0, false},
		{"differs at final byte", data, flip(len(data), len(data)-1), 0, false},
		{"undersized hint still compares to EOF", data, data, 100, true},
		{"undersized hint still finds a final byte change", data, flip(len(data), len(data)-1), 100, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readersEqual(shortReader{r: bytes.NewReader(tt.a), max: 4093}, bytes.NewReader(tt.b), tt.hint)
			if err != nil || got != tt.want {
				t.Fatalf("readersEqual = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestDirectoryShapedDstRejected(t *testing.T) {
	ops := map[string]func(string, string) (string, error){
		"Move": Move, "Copy": Copy, "Rename": Rename,
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.txt")
			if err := os.WriteFile(src, []byte("data"), 0644); err != nil {
				t.Fatal(err)
			}
			photos := filepath.Join(dir, "photos")
			if err := os.Mkdir(photos, 0755); err != nil {
				t.Fatal(err)
			}
			sep := string(filepath.Separator)
			for _, dst := range []string{
				photos + sep,
				photos + sep + ".",
				photos + sep + "..",
				filepath.Join(dir, "new") + sep,
			} {
				got, err := op(src, dst)
				var mv *ErrFailedMovingFile
				if got != "" || !errors.As(err, &mv) || !errors.Is(err, fs.ErrInvalid) {
					t.Fatalf("%s(%q) = %q, %v; want \"\", *ErrFailedMovingFile matching fs.ErrInvalid", name, dst, got, err)
				}
			}
			assertContents(t, src, []byte("data"))
			if entries, err := os.ReadDir(photos); err != nil || len(entries) != 0 {
				t.Fatalf("%s wrote into the directory: %v, %v", name, entries, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "new")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s created a directory for a directory-shaped dst", name)
			}
		})
	}
}

// TestDestinationDirDanglingSymlink pins that a destination directory that is
// a dangling symlink fails with the original write error instead of trying to
// create a directory over the link.
func TestDestinationDirDanglingSymlink(t *testing.T) {
	ops := map[string]func(f *Flow, src, dst string) (string, error){
		"Copy":   func(f *Flow, src, dst string) (string, error) { return f.Copy(src, dst) },
		"Move":   func(f *Flow, src, dst string) (string, error) { return f.Move(src, dst) },
		"Rename": func(f *Flow, src, dst string) (string, error) { return f.Rename(src, dst) },
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.txt")
			if err := os.WriteFile(src, []byte("data"), 0644); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, "dangling")
			missing := filepath.Join(dir, "missing")
			if err := os.Symlink(missing, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			got, err := op(&Flow{}, src, filepath.Join(link, "dst.txt"))
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s() error = %v; want fs.ErrNotExist", name, err)
			}
			if got != "" {
				t.Errorf("%s() = %q; want empty path", name, got)
			}
			if strings.Contains(err.Error(), "creating destination directory") {
				t.Errorf("%s() reported a directory-creation error for a dangling symlink: %v", name, err)
			}
			if _, statErr := os.Lstat(missing); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("%s() created the dangling symlink's target", name)
			}
			assertContents(t, src, []byte("data"))
		})
	}
}

// TestIsFilePath pins the destination-shape check: an empty path, a trailing
// separator, and a final element of "." or ".." name a directory, not a file.
func TestIsFilePath(t *testing.T) {
	sep := string(filepath.Separator)
	cases := []struct {
		dst  string
		want bool
	}{
		{"", false},
		{".", false},
		{"..", false},
		{"file.txt", true},
		{"dir/file.txt", true},
		{"dir" + sep, false},
		{"dir" + sep + ".", false},
		{"dir" + sep + "..", false},
		{"dir" + sep + "file.txt", true},
	}
	if runtime.GOOS == "windows" {
		// filepath.Base strips a drive letter only on Windows, so a
		// drive-relative path still ends in "." or "..".
		cases = append(cases, []struct {
			dst  string
			want bool
		}{
			{`C:.`, false},
			{`C:..`, false},
			{`C:\dir\file.txt`, true},
		}...)
	}
	for _, c := range cases {
		if got := isFilePath(c.dst); got != c.want {
			t.Errorf("isFilePath(%q) = %v; want %v", c.dst, got, c.want)
		}
	}
}

func TestMoveOntoSymlinkToIdenticalFileKeepsSource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	orig := filepath.Join(dir, "orig.txt")
	for _, p := range []string{src, orig} {
		if err := os.WriteFile(p, []byte("same"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(orig, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	got, err := Move(src, link)
	want := filepath.Join(dir, "link-1.txt")
	if err != nil || got != want {
		t.Fatalf("Move = %q, %v; want %q, nil", got, err, want)
	}
	assertContents(t, got, []byte("same"))
	if fi, err := os.Lstat(got); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("result is not a regular file: %v, %v", fi, err)
	}
	if target, err := os.Readlink(link); err != nil || target != orig {
		t.Fatalf("symlink changed: %q, %v", target, err)
	}
}

// TestCopyOntoSymlinkToSourceIsSameFile keeps Copy's identity check intact for
// the one destination shape that must follow the link before deciding: a
// symlink at dst that resolves to src itself is the same file, not a naming
// conflict.
func TestCopyOntoSymlinkToSourceIsSameFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	content := []byte("do not duplicate me")
	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(src, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	final, err := Copy(src, link)
	if !errors.Is(err, ErrSameFile) {
		t.Fatalf("Copy() error = %v; want %v", err, ErrSameFile)
	}
	if final != "" {
		t.Errorf("Copy() = %q; want empty string", final)
	}
	if target, err := os.Readlink(link); err != nil || target != src {
		t.Fatalf("symlink changed: %q, %v", target, err)
	}
	if got, err := os.ReadFile(src); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("source changed: %q, %v", got, err)
	}
	if Exists(filepath.Join(dir, "link-1.txt")) {
		t.Error("Copy() wrote a conflict copy for a destination that is the source")
	}
}

// TestCopyOntoHardlinkIsSameFile covers the other destination identity shape:
// a second name for src's inode is the same file, not a copy target.
func TestCopyOntoHardlinkIsSameFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	content := []byte("one inode, two names")
	if err := os.WriteFile(src, content, 0644); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(dir, "hard.txt")
	if err := os.Link(src, hard); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}

	if final, err := Copy(src, hard); !errors.Is(err, ErrSameFile) || final != "" {
		t.Fatalf("Copy() = %q, %v; want \"\", %v", final, err, ErrSameFile)
	}
	if got, err := os.ReadFile(hard); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("hard-linked file changed: %q, %v", got, err)
	}
}

// TestCopyVerifyCreatesMissingDirs covers the verified copy into a missing
// destination tree: the directory is created on demand and the digest still
// matches the bytes that landed.
func TestCopyVerifyCreatesMissingDirs(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	payload := bytes.Repeat([]byte("verified payload\n"), 4096)
	if err := os.WriteFile(src, payload, 0640); err != nil {
		t.Fatal(err)
	}

	f := Flow{Verify: true}
	dst := filepath.Join(dir, "a", "b", "dst.bin")
	r, err := f.CopyResult(context.Background(), src, dst)
	if err != nil {
		t.Fatalf("CopyResult() error: %v", err)
	}
	if r.Path != dst {
		t.Errorf("CopyResult() path = %q; want %q", r.Path, dst)
	}
	if want := sha256.Sum256(payload); r.Digest != want {
		t.Errorf("CopyResult() digest = %x; want %x", r.Digest, want)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("copied content = %d bytes, %v; want %d bytes", len(got), err, len(payload))
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		// Windows reports only the read-only attribute, so the exact mode is
		// unavailable; a writable source must not be published read-only.
		if got := info.Mode().Perm(); got&0200 == 0 {
			t.Fatalf("copied mode = %v; want a writable file", got)
		}
	} else if got := info.Mode().Perm(); got != 0640 {
		t.Fatalf("copied mode = %v; want 0640", got)
	}
}
