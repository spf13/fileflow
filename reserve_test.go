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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func writeFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func setHook[T any](t *testing.T, target *T, value T) {
	t.Helper()
	old := *target
	*target = value
	t.Cleanup(func() { *target = old })
}

func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func fixtureNames(t *testing.T, dir string) string {
	t.Helper()
	return strings.Join(dirEntries(t, dir), ", ")
}

// TestRenameNoReplaceContract covers the bare primitive: it never replaces, never
// deduplicates, and never resolves a conflict name.
func TestRenameNoReplaceContract(t *testing.T) {
	t.Run("moves when the destination is free", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("payload"))

		if err := RenameNoReplace(src, dst); err != nil {
			t.Fatalf("RenameNoReplace() error: %v", err)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("destination content = %q; want %q", got, "payload")
		}
		if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("source still present: %v", err)
		}
	})

	t.Run("refuses an occupied name", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("payload"))
		writeFixture(t, dst, []byte("existing"))

		err := RenameNoReplace(src, dst)
		if !errors.Is(err, fs.ErrExist) {
			t.Fatalf("error = %v; want fs.ErrExist", err)
		}
		if errors.Is(err, ErrNoReplaceUnsupported) || errors.Is(err, ErrRenameUncertain) {
			t.Errorf("taken name reported as a fallback outcome: %v", err)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("existing")) {
			t.Errorf("destination content = %q; want unchanged", got)
		}
		if got := readFixture(t, src); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("source content = %q; want unchanged", got)
		}
	})

	t.Run("never deduplicates or renames a conflict", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("same bytes"))
		writeFixture(t, dst, []byte("same bytes"))

		err := RenameNoReplace(src, dst)
		if !errors.Is(err, fs.ErrExist) {
			t.Fatalf("error = %v; want fs.ErrExist", err)
		}
		if got := readFixture(t, src); !bytes.Equal(got, []byte("same bytes")) {
			t.Errorf("source content = %q; want unchanged", got)
		}
		if got := dirEntries(t, dir); len(got) != 2 {
			t.Errorf("directory entries = %v; want no conflict name", got)
		}
	})
}

// TestRenameReserved covers the reservation-then-rename operation: a failure
// to create the name is returned as it is, and every later failure is one
// sentinel, ErrRenameUncertain.
func TestRenameReserved(t *testing.T) {
	t.Run("publishes over the reservation", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("payload"))

		if err := RenameReserved(src, dst); err != nil {
			t.Fatalf("RenameReserved() error: %v", err)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("destination content = %q; want %q", got, "payload")
		}
		if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("source still present: %v", err)
		}
	})

	t.Run("name taken before the reservation", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("payload"))
		writeFixture(t, dst, []byte("racer"))

		err := RenameReserved(src, dst)
		if !errors.Is(err, fs.ErrExist) {
			t.Fatalf("error = %v; want fs.ErrExist", err)
		}
		if errors.Is(err, ErrRenameUncertain) {
			t.Errorf("a taken name must be the create error as it is: %v", err)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("racer")) {
			t.Errorf("racer content = %q; want unchanged", got)
		}
		if got := readFixture(t, src); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("source content = %q; want unchanged", got)
		}
	})

	t.Run("missing folder", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "missing", "dst.txt")
		writeFixture(t, src, []byte("payload"))

		err := RenameReserved(src, dst)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("error = %v; want fs.ErrNotExist", err)
		}
		if errors.Is(err, ErrRenameUncertain) {
			t.Errorf("a missing folder must be the create error as it is: %v", err)
		}
		if got := readFixture(t, src); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("source content = %q; want unchanged", got)
		}
	})

	t.Run("missing source changes nothing", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "missing.txt")
		dst := filepath.Join(dir, "dst.txt")

		err := RenameReserved(src, dst)
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("error = %v; want fs.ErrNotExist", err)
		}
		if errors.Is(err, ErrRenameUncertain) {
			t.Errorf("a missing source must not be uncertain: %v", err)
		}
		if _, statErr := os.Lstat(dst); !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("destination was created for a missing source: %v", statErr)
		}
	})

	t.Run("directory source changes nothing", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "srcdir")
		if err := os.Mkdir(src, 0o755); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(dir, "dst.txt")

		err := RenameReserved(src, dst)
		if !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("error = %v; want fs.ErrInvalid", err)
		}
		if errors.Is(err, ErrRenameUncertain) {
			t.Errorf("a directory source must not be uncertain: %v", err)
		}
		if _, statErr := os.Lstat(dst); !errors.Is(statErr, fs.ErrNotExist) {
			t.Errorf("destination was created for a directory source: %v", statErr)
		}
	})

	t.Run("rename fails after the reservation", func(t *testing.T) {
		for _, cause := range []error{syscall.EACCES, syscall.EIO, fs.ErrExist} {
			t.Run(cause.Error(), func(t *testing.T) {
				dir := t.TempDir()
				src := filepath.Join(dir, "src.txt")
				dst := filepath.Join(dir, "dst.txt")
				writeFixture(t, src, []byte("payload"))

				renameErr := cause
				err := renameReserved(src, dst, func(string, string) error { return renameErr })
				if !errors.Is(err, ErrRenameUncertain) {
					t.Fatalf("error = %v; want ErrRenameUncertain", err)
				}
				// A post-create failure is exactly one sentinel: the cause
				// must not make Flow retry as a taken name or copy as a
				// different disk.
				if errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, cause) {
					t.Errorf("post-create failure still matches a decided error: %v", err)
				}
				if got := readFixture(t, src); !bytes.Equal(got, []byte("payload")) {
					t.Errorf("source content = %q; want unchanged", got)
				}
				info, statErr := os.Lstat(dst)
				if statErr != nil {
					t.Fatalf("the reservation must not be removed: %v", statErr)
				}
				if info.Size() != 0 {
					t.Errorf("reservation size = %d; want 0", info.Size())
				}
			})
		}
	})
}

// TestRenameReservedDirectoryAtDst pins what a directory at dst means: a taken
// name, except on Windows, where the create reports "is a directory" and the
// outcome is uncertain. Nothing changes either way.
func TestRenameReservedDirectoryAtDst(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	writeFixture(t, src, []byte("payload"))
	if err := os.Mkdir(dst, 0o755); err != nil {
		t.Fatal(err)
	}

	want, not := fs.ErrExist, ErrRenameUncertain
	if runtime.GOOS == "windows" {
		want, not = not, want
	}
	if err := RenameReserved(src, dst); !errors.Is(err, want) || errors.Is(err, not) {
		t.Errorf("error = %v; want %v and not %v", err, want, not)
	}
	if got := readFixture(t, src); string(got) != "payload" {
		t.Errorf("source = %q; want it unchanged", got)
	}
	if info, err := os.Lstat(dst); err != nil || !info.IsDir() {
		t.Errorf("destination = %v, %v; want the directory", info, err)
	}
}

// TestFallbackFlowStopsOnUncertain covers the ordering rule: Flow stops on
// ErrRenameUncertain before different-disk, missing-folder, and name-taken
// handling, and reports the caller's source and the exact destination name.
func TestFallbackFlowStopsOnUncertain(t *testing.T) {
	t.Run("different disk is not copied", func(t *testing.T) {
		for _, op := range []string{"Move", "Rename", "Copy"} {
			t.Run(op, func(t *testing.T) {
				dir := t.TempDir()
				src := filepath.Join(dir, "src.txt")
				dst := filepath.Join(dir, "dst.txt")
				writeFixture(t, src, []byte("source"))

				calls := 0
				setHook(t, &renamePublish, func(src, dst string, _ bool) error {
					calls++
					return fmt.Errorf("publishing: %w: %v", ErrRenameUncertain, syscall.EXDEV)
				})

				var err error
				switch op {
				case "Move":
					_, err = Move(src, dst)
				case "Rename":
					_, err = Rename(src, dst)
				case "Copy":
					_, err = Copy(src, dst)
				}
				var moved *ErrFailedMovingFile
				if !errors.As(err, &moved) {
					t.Fatalf("%s() error = %v; want *ErrFailedMovingFile", op, err)
				}
				if !errors.Is(err, ErrRenameUncertain) {
					t.Errorf("%s() error does not match ErrRenameUncertain: %v", op, err)
				}
				if errors.Is(err, syscall.EXDEV) {
					t.Errorf("%s() error still matches the cause: %v", op, err)
				}
				if moved.Src != src || moved.Dst != dst {
					t.Errorf("%s() paths = %q, %q; want %q, %q", op, moved.Src, moved.Dst, src, dst)
				}
				if calls != 1 {
					t.Errorf("%s() rename attempts = %d; want 1", op, calls)
				}
				if got := readFixture(t, src); !bytes.Equal(got, []byte("source")) {
					t.Errorf("%s() source content = %q; want unchanged", op, got)
				}
				if _, statErr := os.Lstat(dst); !errors.Is(statErr, fs.ErrNotExist) {
					t.Errorf("%s() published or copied after an uncertain outcome: %v", op, statErr)
				}
				if got := dirEntries(t, dir); len(got) != 1 {
					t.Errorf("%s() directory entries = %v; want only src", op, got)
				}
			})
		}
	})

	t.Run("missing folder is not created", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "missing", "dst.txt")
		writeFixture(t, src, []byte("source"))

		calls := 0
		setHook(t, &renamePublish, func(src, dst string, _ bool) error {
			calls++
			return fmt.Errorf("publishing: %w: %v", ErrRenameUncertain, fs.ErrNotExist)
		})

		if _, err := Move(src, dst); !errors.Is(err, ErrRenameUncertain) {
			t.Fatalf("Move() error = %v; want ErrRenameUncertain", err)
		}
		if calls != 1 {
			t.Errorf("rename attempts = %d; want 1", calls)
		}
		if _, err := os.Lstat(filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("missing folder was created after an uncertain outcome: %v", err)
		}
	})

	t.Run("a taken name is not retried", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("source"))

		calls := 0
		setHook(t, &renamePublish, func(src, dst string, _ bool) error {
			calls++
			return fmt.Errorf("publishing: %w: %v", ErrRenameUncertain, fs.ErrExist)
		})

		if _, err := Move(src, dst); !errors.Is(err, ErrRenameUncertain) {
			t.Fatalf("Move() error = %v; want ErrRenameUncertain", err)
		}
		if calls != 1 {
			t.Errorf("rename attempts = %d; want 1 (no retry)", calls)
		}
	})

	t.Run("copy never removes its source or leaves a temp file", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("source"))

		setHook(t, &renamePublish, func(src, dst string, _ bool) error {
			return fmt.Errorf("publishing: %w: %v", ErrRenameUncertain, syscall.EIO)
		})

		_, err := Copy(src, dst)
		var moved *ErrFailedMovingFile
		if !errors.As(err, &moved) || moved.Dst != dst {
			t.Fatalf("Copy() error = %v; want *ErrFailedMovingFile for %q", err, dst)
		}
		if got := readFixture(t, src); !bytes.Equal(got, []byte("source")) {
			t.Errorf("source content = %q; want unchanged", got)
		}
		if got := dirEntries(t, dir); len(got) != 1 {
			t.Errorf("directory entries = %s; want only src", fixtureNames(t, dir))
		}
	})
}

// TestFallbackFlowWithReservation drives Flow through the reservation path by
// routing the publish seam to RenameReserved, as a disk with no primitives
// would.
func TestFallbackFlowWithReservation(t *testing.T) {
	setHook(t, &renamePublish, func(src, dst string, _ bool) error {
		return RenameReserved(src, dst)
	})

	t.Run("move publishes through the reservation", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("payload"))

		f := Flow{AllowOverwriteFallback: true}
		final, err := f.Move(src, dst)
		if err != nil {
			t.Fatalf("Move() error: %v", err)
		}
		if final != dst {
			t.Errorf("Move() = %q; want %q", final, dst)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("destination content = %q; want %q", got, "payload")
		}
	})

	t.Run("a taken reservation is retried at the next name", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("payload"))

		calls := 0
		setHook(t, &renamePublish, func(src, dst string, _ bool) error {
			calls++
			if calls == 1 {
				// Another process claims the resolved name first.
				writeFixture(t, dst, []byte("racer"))
			}
			return RenameReserved(src, dst)
		})

		f := Flow{AllowOverwriteFallback: true}
		final, err := f.Move(src, dst)
		if err != nil {
			t.Fatalf("Move() error: %v", err)
		}
		want := filepath.Join(dir, "dst-1.txt")
		if final != want {
			t.Errorf("Move() = %q; want %q", final, want)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("racer")) {
			t.Errorf("racer content = %q; want unchanged", got)
		}
		if got := readFixture(t, want); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("published content = %q; want %q", got, "payload")
		}
	})

	t.Run("missing folder is created and retried", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "new", "dst.txt")
		writeFixture(t, src, []byte("payload"))

		f := Flow{AllowOverwriteFallback: true}
		final, err := f.Move(src, dst)
		if err != nil {
			t.Fatalf("Move() error: %v", err)
		}
		if final != dst {
			t.Errorf("Move() = %q; want %q", final, dst)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("destination content = %q; want %q", got, "payload")
		}
	})

	t.Run("a rename failure leaves the reservation and the source", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("payload"))

		setHook(t, &renamePublish, func(src, dst string, _ bool) error {
			return renameReserved(src, dst, func(string, string) error { return syscall.EACCES })
		})

		f := Flow{AllowOverwriteFallback: true}
		_, err := f.Move(src, dst)
		if !errors.Is(err, ErrRenameUncertain) {
			t.Fatalf("Move() error = %v; want ErrRenameUncertain", err)
		}
		if got := readFixture(t, src); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("source content = %q; want unchanged", got)
		}
		info, statErr := os.Lstat(dst)
		if statErr != nil || info.Size() != 0 {
			t.Errorf("reservation = %v, %v; want a 0-byte file left in place", info, statErr)
		}
	})
}

// TestEmptyDestinationNeverDedupsWithFallback covers the empty-destination
// rule: with the option on an empty destination is never a duplicate, on any
// disk, and the cost is a numbered empty file per copy.
func TestEmptyDestinationNeverDedupsWithFallback(t *testing.T) {
	t.Run("move adds a numbered empty file", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, nil)
		writeFixture(t, dst, nil)

		f := Flow{AllowOverwriteFallback: true}
		final, err := f.Move(src, dst)
		if err != nil {
			t.Fatalf("Move() error: %v", err)
		}
		want := filepath.Join(dir, "dst-1.txt")
		if final != want {
			t.Errorf("Move() = %q; want %q", final, want)
		}
		if info, err := os.Lstat(dst); err != nil || info.Size() != 0 {
			t.Errorf("leftover = %v, %v; want a 0-byte file left in place", info, err)
		}
		if info, err := os.Lstat(want); err != nil || info.Size() != 0 {
			t.Errorf("numbered copy = %v, %v; want a 0-byte file", info, err)
		}
	})

	t.Run("copying the same empty file again adds another", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, nil)
		writeFixture(t, dst, nil)

		f := Flow{AllowOverwriteFallback: true}
		for i, want := range []string{"dst-1.txt", "dst-2.txt"} {
			final, err := f.Copy(src, dst)
			if err != nil {
				t.Fatalf("Copy() #%d error: %v", i+1, err)
			}
			if final != filepath.Join(dir, want) {
				t.Errorf("Copy() #%d = %q; want %q", i+1, final, filepath.Join(dir, want))
			}
		}
		if info, err := os.Lstat(dst); err != nil || info.Size() != 0 {
			t.Errorf("original = %v, %v; want a 0-byte file left in place", info, err)
		}
	})

	t.Run("non-empty identical destination still dedups", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, []byte("same"))
		writeFixture(t, dst, []byte("same"))

		f := Flow{AllowOverwriteFallback: true}
		final, err := f.Move(src, dst)
		if err != nil {
			t.Fatalf("Move() error: %v", err)
		}
		if final != dst {
			t.Errorf("Move() = %q; want %q", final, dst)
		}
		if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("identical source was not removed: %v", err)
		}
	})

	t.Run("option off keeps empty-file dedup", func(t *testing.T) {
		dir := t.TempDir()
		src := filepath.Join(dir, "src.txt")
		dst := filepath.Join(dir, "dst.txt")
		writeFixture(t, src, nil)
		writeFixture(t, dst, nil)

		var f Flow
		final, err := f.Move(src, dst)
		if err != nil {
			t.Fatalf("Move() error: %v", err)
		}
		if final != dst {
			t.Errorf("Move() = %q; want %q", final, dst)
		}
		if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("identical empty source was not removed: %v", err)
		}
	})
}

// TestCaseOnlyRenameOnCaseInsensitiveDisk records case-only renames: they are
// refused as ErrSameFile before any publish, so the reservation never sees
// them and the option does not change the outcome.
func TestCaseOnlyRenameOnCaseInsensitiveDisk(t *testing.T) {
	dir := t.TempDir()
	if base := os.Getenv("FILEFLOW_REALDISK_DIR"); base != "" {
		var err error
		dir, err = os.MkdirTemp(base, "caseonly-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
	probe := filepath.Join(dir, "caseprobe")
	if err := os.WriteFile(probe, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "CASEPROBE")); err != nil {
		t.Skip("filesystem is case-sensitive")
	}

	for _, tc := range []struct {
		name string
		f    Flow
	}{
		{"option off", Flow{}},
		{"option on", Flow{AllowOverwriteFallback: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(dir, "a.JPG")
			dst := filepath.Join(dir, "A.jpg")
			content := []byte("case-only")
			if err := os.WriteFile(src, content, 0o644); err != nil {
				t.Fatal(err)
			}

			final, err := tc.f.Rename(src, dst)
			if !errors.Is(err, ErrSameFile) {
				t.Fatalf("Rename() = %q, %v; want ErrSameFile", final, err)
			}
			if got := readFixture(t, src); !bytes.Equal(got, content) {
				t.Errorf("file content = %q; want unchanged", got)
			}
			names := dirEntries(t, dir)
			if len(names) != 2 {
				t.Errorf("directory entries = %v; want no new name", names)
			}
		})
	}
}
