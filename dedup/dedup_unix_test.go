//go:build unix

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

package dedup

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestFindHardLinks(t *testing.T) {
	const size = 48 * 1024
	payload := makePayload(size, 7, 8, 9)

	t.Run("hard links alone are not duplicate waste", func(t *testing.T) {
		dir := t.TempDir()
		a1 := filepath.Join(dir, "a1.bin")
		a2 := filepath.Join(dir, "sub", "a2.bin")
		writeFile(t, a1, payload)
		if err := os.MkdirAll(filepath.Dir(a2), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(a1, a2); err != nil {
			t.Fatalf("os.Link: %v", err)
		}

		res, err := Find(context.Background(), []string{dir}, Options{})
		if err != nil {
			t.Fatalf("Find: %v", err)
		}
		if len(res.Groups) != 0 {
			t.Fatalf("expected 0 duplicate groups for hard-linked pair, got %+v", res.Groups)
		}
		wantStats := Stats{
			FilesScanned:       2,
			HardLinksCollapsed: 1,
			BytesSaved:         0,
			PrefixEliminated:   0,
			SuffixEliminated:   0,
			FullHashed:         0,
		}
		if res.Stats != wantStats {
			t.Fatalf("Stats = %+v, want %+v", res.Stats, wantStats)
		}
	})

	t.Run("hard links combined with separate duplicate copy", func(t *testing.T) {
		dir := t.TempDir()
		a1 := filepath.Join(dir, "a1.bin")
		a2 := filepath.Join(dir, "a2.bin")
		b1 := filepath.Join(dir, "b1.bin")
		b2 := filepath.Join(dir, "b2.bin")

		writeFile(t, a1, payload)
		if err := os.Link(a1, a2); err != nil {
			t.Fatalf("os.Link a: %v", err)
		}
		writeFile(t, b1, payload)
		if err := os.Link(b1, b2); err != nil {
			t.Fatalf("os.Link b: %v", err)
		}

		res, err := Find(context.Background(), []string{dir}, Options{})
		if err != nil {
			t.Fatalf("Find: %v", err)
		}
		if len(res.Groups) != 1 {
			t.Fatalf("len(Groups) = %d, want 1", len(res.Groups))
		}
		g := res.Groups[0]
		if !slices.Equal(g.Files, []string{a1, b1}) {
			t.Fatalf("Files = %v, want [%s %s]", g.Files, a1, b1)
		}
		if !slices.Equal(g.HardLinks[a1], []string{a2}) {
			t.Fatalf("HardLinks[a1] = %v, want [%s]", g.HardLinks[a1], a2)
		}
		if !slices.Equal(g.HardLinks[b1], []string{b2}) {
			t.Fatalf("HardLinks[b1] = %v, want [%s]", g.HardLinks[b1], b2)
		}
		if g.BytesSaved() != size {
			t.Fatalf("BytesSaved = %d, want %d (only 1 redundant physical copy)", g.BytesSaved(), size)
		}
		if res.Stats.FullHashed != 2 {
			t.Fatalf("FullHashed = %d, want 2 (each physical inode hashed once)", res.Stats.FullHashed)
		}
		if res.Stats.HardLinksCollapsed != 2 {
			t.Fatalf("HardLinksCollapsed = %d, want 2", res.Stats.HardLinksCollapsed)
		}
	})
}

func TestFindSkipsSymlinksAndFIFOs(t *testing.T) {
	dir := t.TempDir()
	realFile := filepath.Join(dir, "real.bin")
	writeFile(t, realFile, makePayload(4096, 1, 2, 3))

	// File symlink to realFile (must not trigger false duplicate).
	fileLink := filepath.Join(dir, "link_to_real.bin")
	if err := os.Symlink(realFile, fileLink); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	// Directory symlink loop pointing back to root.
	dirLoop := filepath.Join(dir, "loop_to_root")
	if err := os.Symlink(dir, dirLoop); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	// Dangling symlink.
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "missing"), dangling); err != nil {
		t.Fatalf("symlink dangling: %v", err)
	}
	// Named pipe (FIFO): opening without O_NONBLOCK would hang indefinitely.
	fifoPath := filepath.Join(dir, "pipe.fifo")
	if err := unix.Mkfifo(fifoPath, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	done := make(chan struct{})
	var (
		res Result
		err error
	)
	go func() {
		defer close(done)
		// Pass both dir and fileLink (symlink root) to ensure symlink roots are skipped too.
		res, err = Find(context.Background(), []string{dir, fileLink, fifoPath}, Options{})
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Find hung on FIFO or symlink loop")
	}
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if res.Stats.FilesScanned != 1 || len(res.Groups) != 0 || res.Stats.Errors != 0 {
		t.Fatalf("unexpected result: groups=%+v stats=%+v", res.Groups, res.Stats)
	}

	// Direct TOCTOU check: openRegularNoFollow rejects both symlinks and FIFOs without blocking.
	if _, _, err := openRegularNoFollow(fileLink); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("openRegularNoFollow(symlink) = %v, want fs.ErrInvalid", err)
	}
	if _, _, err := openRegularNoFollow(fifoPath); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("openRegularNoFollow(fifo) = %v, want fs.ErrInvalid", err)
	}
}

func TestFindPermissionErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-denied tests cannot be enforced when running as root")
	}

	dir := t.TempDir()
	payload := makePayload(48*1024, 3, 4, 5)
	writeFile(t, filepath.Join(dir, "good1.bin"), payload)
	writeFile(t, filepath.Join(dir, "good2.bin"), payload)

	// Unreadable subdirectory.
	lockedDir := filepath.Join(dir, "locked_dir")
	writeFile(t, filepath.Join(lockedDir, "hidden.bin"), payload)
	if err := os.Chmod(lockedDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedDir, 0o755) })

	// Unreadable file with same size as good1/good2 so it reaches Stage 3 open.
	lockedFile := filepath.Join(dir, "locked.bin")
	writeFile(t, lockedFile, payload)
	if err := os.Chmod(lockedFile, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedFile, 0o644) })

	// 1. Default OnError == nil skips permission errors and still finds readable duplicates.
	res, err := Find(context.Background(), []string{dir}, Options{})
	if err != nil {
		t.Fatalf("Find(OnError=nil): %v", err)
	}
	if len(res.Groups) != 1 || len(res.Groups[0].Files) != 2 {
		t.Fatalf("expected 1 duplicate group of 2 readable files, got %+v", res.Groups)
	}
	if res.Stats.Errors != 2 {
		t.Fatalf("Stats.Errors = %d, want 2 (locked dir + locked file)", res.Stats.Errors)
	}

	// 2. Custom OnError observing permission errors and continuing.
	var seenPaths []string
	res2, err := Find(context.Background(), []string{dir}, Options{
		OnError: func(p string, err error) error {
			if !errors.Is(err, fs.ErrPermission) {
				t.Errorf("OnError(%q) got %v, want fs.ErrPermission", p, err)
			}
			seenPaths = append(seenPaths, p)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Find(OnError=continue): %v", err)
	}
	slices.Sort(seenPaths)
	wantErrPaths := []string{lockedFile, lockedDir}
	slices.Sort(wantErrPaths)
	if !slices.Equal(seenPaths, wantErrPaths) || res2.Stats.Errors != 2 {
		t.Fatalf("seenPaths=%v stats.Errors=%d, want %v / 2", seenPaths, res2.Stats.Errors, wantErrPaths)
	}

	// 3. Custom OnError aborting immediately on first error.
	sentinel := errors.New("abort scan")
	_, err = Find(context.Background(), []string{dir}, Options{
		OnError: func(_ string, _ error) error {
			return sentinel
		},
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("Find(OnError=abort) err = %v, want sentinel", err)
	}
}
