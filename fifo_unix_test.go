//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package fileflow

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// A special file at dst must be treated as an occupied name, not opened for
// comparison: opening a fifo blocks until a writer appears, so the old
// compare-any-stat-able-destination behavior hung Copy forever.
func TestCopyOntoFifoUsesConflictSuffix(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	if err := os.WriteFile(src, []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst.txt")
	if err := syscall.Mkfifo(dst, 0644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}

	type result struct {
		path string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		path, err := Copy(src, dst)
		done <- result{path, err}
	}()

	var res result
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Copy blocked on a fifo destination")
	}
	if res.err != nil {
		t.Fatalf("Copy: %v", res.err)
	}
	want := filepath.Join(dir, "dst-1.txt")
	if res.path != want {
		t.Fatalf("Copy path = %q; want %q", res.path, want)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&fs.ModeNamedPipe == 0 {
		t.Fatalf("destination mode = %v; want a named pipe", info.Mode())
	}
	data, err := os.ReadFile(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "payload" {
		t.Fatalf("copied content = %q; want %q", data, "payload")
	}
}

// A differing size from the path stats answers before either path is opened:
// opening a fifo would block until a writer appears.
func TestEqualFifoAndFileOfOtherSize(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	file := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(file, []byte("payload"), 0644); err != nil {
		t.Fatal(err)
	}

	for _, pair := range [][2]string{{fifo, file}, {file, fifo}} {
		type result struct {
			same bool
			err  error
		}
		done := make(chan result, 1)
		go func(a, b string) {
			same, err := Equal(a, b)
			done <- result{same, err}
		}(pair[0], pair[1])
		select {
		case res := <-done:
			if res.same || res.err != nil {
				t.Errorf("Equal(%q, %q) = %v, %v; want false, nil", pair[0], pair[1], res.same, res.err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("Equal(%q, %q) blocked opening a fifo", pair[0], pair[1])
		}
	}
}
