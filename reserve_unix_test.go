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

//go:build !windows

package fileflow

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestRenameReservedPermissionDenied covers the third create failure that is
// returned as it is: a denied permission creates nothing.
func TestRenameReservedPermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	sub := filepath.Join(dir, "readonly")
	if err := os.Mkdir(sub, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })
	writeFixture(t, src, []byte("payload"))

	err := RenameReserved(src, filepath.Join(sub, "dst.txt"))
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("error = %v; want fs.ErrPermission", err)
	}
	if errors.Is(err, ErrRenameUncertain) {
		t.Errorf("a denied permission must be the create error as it is: %v", err)
	}
	if got := readFixture(t, src); !bytes.Equal(got, []byte("payload")) {
		t.Errorf("source content = %q; want unchanged", got)
	}
}

// TestRenameLinkFailure covers what a failed hard link means: a taken name, a
// missing source, and a cross-device pair are returned as they are; a
// filesystem without hard links reports ErrNoReplaceUnsupported (off) or
// reserves the name and renames over it (on).
func TestRenameLinkFailure(t *testing.T) {
	linkErr := func(err error) error {
		return &os.LinkError{Op: "link", Err: err}
	}

	for _, unsupported := range []error{syscall.EPERM, syscall.ENOTSUP, syscall.ENOSYS, syscall.EMLINK} {
		t.Run("unsupported "+unsupported.Error(), func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.txt")
			dst := filepath.Join(dir, "dst.txt")
			writeFixture(t, src, []byte("payload"))

			err := renameLinkFailure(src, dst, linkErr(unsupported), false)
			if !errors.Is(err, ErrNoReplaceUnsupported) {
				t.Fatalf("error = %v; want ErrNoReplaceUnsupported", err)
			}
			if !errors.Is(err, unsupported) {
				t.Errorf("error no longer wraps the link error: %v", err)
			}
			if errors.Is(err, ErrRenameUncertain) {
				t.Errorf("a refused link is not uncertain: %v", err)
			}
			if _, statErr := os.Lstat(dst); !errors.Is(statErr, fs.ErrNotExist) {
				t.Errorf("destination exists after a refused link: %v", statErr)
			}
			if got := readFixture(t, src); !bytes.Equal(got, []byte("payload")) {
				t.Errorf("source content = %q; want unchanged", got)
			}
		})
	}

	t.Run("unsupported with the fallback publishes", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("payload"))

		if err := renameLinkFailure(src, dst, linkErr(syscall.ENOTSUP), true); err != nil {
			t.Fatalf("error: %v", err)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("destination content = %q; want %q", got, "payload")
		}
	})

	t.Run("fallback refuses a taken name", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("payload"))
		writeFixture(t, dst, []byte("racer"))

		err := renameLinkFailure(src, dst, linkErr(syscall.ENOTSUP), true)
		if !errors.Is(err, fs.ErrExist) {
			t.Fatalf("error = %v; want fs.ErrExist", err)
		}
		if errors.Is(err, ErrRenameUncertain) {
			t.Errorf("a taken name must not be uncertain: %v", err)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("racer")) {
			t.Errorf("racer content = %q; want unchanged", got)
		}
	})

	t.Run("fallback returns a missing folder", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "missing", "dst.txt")
		writeFixture(t, src, []byte("payload"))

		err := renameLinkFailure(src, dst, linkErr(syscall.ENOTSUP), true)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("error = %v; want fs.ErrNotExist", err)
		}
		if errors.Is(err, ErrRenameUncertain) {
			t.Errorf("a missing folder must not be uncertain: %v", err)
		}
	})

	// Everything else is exactly what v0.6.2 returned.
	for _, decided := range []error{fs.ErrExist, fs.ErrNotExist, syscall.EXDEV, syscall.ETIMEDOUT} {
		t.Run("returned as it is "+decided.Error(), func(t *testing.T) {
			err := renameLinkFailure("src", "dst", linkErr(decided), false)
			if !errors.Is(err, decided) {
				t.Fatalf("error = %v; want %v", err, decided)
			}
			if errors.Is(err, ErrNoReplaceUnsupported) || errors.Is(err, ErrRenameUncertain) {
				t.Errorf("a decided link error gained a sentinel: %v", err)
			}
		})
	}
}

// TestRenameReservedSymlinkSource covers a symlink being renamed as the link
// itself, not its target.
func TestRenameReservedSymlinkSource(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	writeFixture(t, target, []byte("payload"))
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	dst := filepath.Join(dir, "dst.txt")

	if err := RenameReserved(link, dst); err != nil {
		t.Fatalf("RenameReserved() error: %v", err)
	}
	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("destination is not the renamed symlink: %v", info.Mode())
	}
	if got := readFixture(t, target); !bytes.Equal(got, []byte("payload")) {
		t.Errorf("target content = %q; want unchanged", got)
	}
	if _, err := os.Lstat(link); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("link still present: %v", err)
	}
}

// TestCopyExclusivePermissionDenied covers a create error that is not a taken
// name: it must not match fs.ErrExist.
func TestCopyExclusivePermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	sub := filepath.Join(dir, "readonly")
	if err := os.Mkdir(sub, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })
	writeFixture(t, src, []byte("payload"))

	var f Flow
	_, err := f.CopyExclusive(context.Background(), src, filepath.Join(sub, "dst.bin"))
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("error = %v; want fs.ErrPermission", err)
	}
	if errors.Is(err, fs.ErrExist) {
		t.Errorf("a denied permission matches fs.ErrExist: %v", err)
	}
}

// TestCopyExclusiveSymlinkSource covers the same source rejection as Copy.
func TestCopyExclusiveSymlinkSource(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.bin")
	writeFixture(t, target, []byte("payload"))
	link := filepath.Join(dir, "link.bin")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	var f Flow
	if _, err := f.CopyExclusive(context.Background(), link, filepath.Join(dir, "dst.bin")); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("error = %v; want fs.ErrInvalid", err)
	}
}
