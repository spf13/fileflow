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
