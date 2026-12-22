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

//go:build unix

package fileflow

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// The tests in this file touch real disks and are opt-in, because they need a
// filesystem with neither an atomic no-replace rename nor hard links (exFAT,
// SMB, and the like). Nothing here names a machine, volume, or share: the
// driver sets the environment.
//
//	FILEFLOW_REALDISK_DIR   directory on the restricted filesystem

func realDiskDir(t *testing.T, env string) string {
	t.Helper()
	dir := os.Getenv(env)
	if dir == "" {
		t.Skipf("%s is not set", env)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Fatalf("%s = %q is not a directory: %v", env, dir, err)
	}
	return dir
}

func testExecutable(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func runKilledChild(t *testing.T, testName string, env ...string) *exec.ExitError {
	t.Helper()
	cmd := exec.Command(testExecutable(t), "-test.run=^"+testName+"$")
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("child did not exit from a signal: %v (%s)", err, out)
	}
	return exitErr
}

func runChild(t *testing.T, testName string, env ...string) {
	t.Helper()
	cmd := exec.Command(testExecutable(t), "-test.run=^"+testName+"$")
	cmd.Env = append(os.Environ(), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child %s: %v (%s)", testName, err, out)
	}
}

// TestRealDiskReserveCrash kills a child process after it reserves the name,
// before it renames, and shows what is left.
func TestRealDiskReserveCrash(t *testing.T) {
	dir := realDiskDir(t, "FILEFLOW_REALDISK_DIR")
	src := filepath.Join(dir, "reserve-crash-src")
	dst := filepath.Join(dir, "reserve-crash-dst")
	defer func() { _ = os.Remove(src) }()
	defer func() { _ = os.Remove(dst) }()
	defer func() { _ = os.Remove(dst + "-1") }()

	writeFixture(t, src, nil)

	// Confirm the filesystem really lacks both primitives; otherwise this
	// test would prove nothing.
	if err := RenameNoReplace(src, dst); !errors.Is(err, ErrNoReplaceUnsupported) {
		t.Skipf("directory has a no-replace primitive (%v); not a restricted filesystem", err)
	}

	exitErr := runKilledChild(t, "TestRealDiskReserveCrashChild", "FILEFLOW_REALDISK_CHILD_DST="+dst)
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("child exit = %v; want SIGKILL", exitErr)
	}

	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("no file left at the reserved name: %v", err)
	}
	if info.Size() != 0 {
		t.Errorf("leftover size = %d; want 0", info.Size())
	}
	if _, err := os.Lstat(src); err != nil {
		t.Errorf("source did not survive the crash: %v", err)
	}
	t.Logf("after SIGKILL between reserving and renaming: %q is %d bytes, source intact", dst, info.Size())

	f := Flow{AllowOverwriteFallback: true}
	final, err := f.Move(src, dst)
	if err != nil {
		t.Fatalf("Move() after crash error: %v", err)
	}
	if final == dst {
		t.Errorf("retry published at the leftover name %q", final)
	}
	defer func() { _ = os.Remove(final) }()
	if info, err := os.Lstat(dst); err != nil || info.Size() != 0 {
		t.Errorf("leftover after retry = %v, %v; want it left in place", info, err)
	}
	if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("source was not moved to the retried name: %v", err)
	}
	t.Logf("retry published at %q; the 0-byte leftover was left in place", final)
}

// TestRealDiskReserveCrashChild is the helper process TestRealDiskReserveCrash
// kills. It reserves the name the way RenameReserved does and takes a SIGKILL,
// so nothing runs after the reservation.
func TestRealDiskReserveCrashChild(t *testing.T) {
	dst := os.Getenv("FILEFLOW_REALDISK_CHILD_DST")
	if dst == "" {
		t.Skip("helper process")
	}
	if err := reserveName(dst); err != nil {
		t.Fatalf("reserveName(%q) error: %v", dst, err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL self: %v", err)
	}
}

// TestRealDiskReplacementLost records what the reservation cannot prevent on a
// real restricted filesystem: a program that renames onto the reserved name
// loses its file to the publisher, with no error returned to anyone.
func TestRealDiskReplacementLost(t *testing.T) {
	dir := realDiskDir(t, "FILEFLOW_REALDISK_DIR")
	src := filepath.Join(dir, "reserve-replacement-src")
	dst := filepath.Join(dir, "reserve-replacement-dst")
	victim := filepath.Join(dir, "reserve-replacement-victim")
	for _, p := range []string{src, dst, victim} {
		defer func() { _ = os.Remove(p) }()
	}

	writeFixture(t, src, []byte("publisher"))
	if err := RenameNoReplace(src, dst); !errors.Is(err, ErrNoReplaceUnsupported) {
		t.Skipf("directory has a no-replace primitive (%v); not a restricted filesystem", err)
	}
	writeFixture(t, victim, []byte("racer"))

	if err := reserveName(dst); err != nil {
		t.Fatalf("reserveName() error: %v", err)
	}
	// Another program claims the reserved name.
	if err := os.Rename(victim, dst); err != nil {
		t.Fatalf("replacing the reservation: %v", err)
	}
	if err := os.Rename(src, dst); err != nil {
		t.Fatalf("publish: %v", err)
	}
	got := readFixture(t, dst)
	if !bytes.Equal(got, []byte("publisher")) {
		t.Errorf("destination content = %q; want the publisher's bytes", got)
	}
	if _, err := os.Lstat(victim); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("victim still present: %v", err)
	}
	t.Log("the replacement was silently overwritten; the reservation does not prevent it")
}

// TestRealDiskNameTakenByProcess has another process create the destination
// name first. Both functions must refuse and leave everything alone.
func TestRealDiskNameTakenByProcess(t *testing.T) {
	dir := realDiskDir(t, "FILEFLOW_REALDISK_DIR")
	src := filepath.Join(dir, "taken-src")
	dst := filepath.Join(dir, "taken-dst")
	defer func() { _ = os.Remove(src) }()
	defer func() { _ = os.Remove(dst) }()

	writeFixture(t, src, []byte("payload"))
	if err := RenameNoReplace(src, dst); !errors.Is(err, ErrNoReplaceUnsupported) {
		t.Skipf("directory has a no-replace primitive (%v); not a restricted filesystem", err)
	}

	runChild(t, "TestRealDiskCreateChild", "FILEFLOW_REALDISK_CHILD_DST="+dst, "FILEFLOW_REALDISK_CHILD_CONTENT=racer")
	if got := readFixture(t, dst); !bytes.Equal(got, []byte("racer")) {
		t.Fatalf("child did not create the name: %q", got)
	}

	for _, fn := range []struct {
		name string
		f    func(string, string) error
	}{
		{"RenameNoReplace", RenameNoReplace},
		{"RenameReserved", RenameReserved},
	} {
		err := fn.f(src, dst)
		if !errors.Is(err, fs.ErrExist) {
			t.Errorf("%s() error = %v; want fs.ErrExist", fn.name, err)
		}
		if got := readFixture(t, dst); !bytes.Equal(got, []byte("racer")) {
			t.Errorf("%s() changed the racer's file: %q", fn.name, got)
		}
		if got := readFixture(t, src); !bytes.Equal(got, []byte("payload")) {
			t.Errorf("%s() changed the source: %q", fn.name, got)
		}
	}
}

// TestRealDiskCreateChild creates a file with O_CREATE|O_EXCL and a content
// marker, as a second process would.
func TestRealDiskCreateChild(t *testing.T) {
	dst := os.Getenv("FILEFLOW_REALDISK_CHILD_DST")
	if dst == "" {
		t.Skip("helper process")
	}
	content := os.Getenv("FILEFLOW_REALDISK_CHILD_CONTENT")
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatalf("creating %q: %v", dst, err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("writing %q: %v", dst, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("closing %q: %v", dst, err)
	}
}

// TestRealDiskUnicodeNames covers names that differ only by Unicode
// normalization form or case. A plain rename between them can delete the file
// on a share; both functions must refuse when the name resolves to the source
// entry, and publish a distinct file when it does not.
func TestRealDiskUnicodeNames(t *testing.T) {
	dir := realDiskDir(t, "FILEFLOW_REALDISK_DIR")

	const (
		nfcName = "caf\u00e9.txt"
		nfdName = "cafe\u0301.txt"
		upper   = "CAF\u00c9.txt"
	)
	payload := []byte("payload")

	for _, variant := range []struct {
		name string
		file string
	}{
		{"NFD", nfdName},
		{"uppercase", upper},
	} {
		t.Run(variant.name, func(t *testing.T) {
			sub, err := os.MkdirTemp(dir, "unicode-*")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(sub) })
			src := filepath.Join(sub, nfcName)
			dst := filepath.Join(sub, variant.file)
			if src == dst {
				t.Fatal("test bug: names are identical")
			}

			writeFixture(t, src, payload)
			runningOnSameEntry := false
			if _, err := os.Stat(dst); err == nil {
				runningOnSameEntry = true
			}

			for _, fn := range []struct {
				name string
				f    func(string, string) error
			}{
				{"RenameNoReplace", RenameNoReplace},
				{"RenameReserved", RenameReserved},
			} {
				// Fresh source for each function; a move removes it.
				writeFixture(t, src, payload)
				_ = os.Remove(dst)

				err := fn.f(src, dst)
				if runningOnSameEntry {
					if !errors.Is(err, fs.ErrExist) {
						t.Fatalf("%s() error = %v; want fs.ErrExist when the name resolves to the source", fn.name, err)
					}
					if got := readFixture(t, src); !bytes.Equal(got, payload) {
						t.Fatalf("%s() changed the only copy: %q", fn.name, got)
					}
					if info, err := os.Lstat(src); err != nil || info.Size() != int64(len(payload)) {
						t.Fatalf("%s() left the source wrong: %v, %v", fn.name, info, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("%s() error: %v", fn.name, err)
				}
				if got := readFixture(t, dst); !bytes.Equal(got, payload) {
					t.Fatalf("%s() destination content = %q; want %q", fn.name, got, payload)
				}
				if _, err := os.Lstat(src); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s() source still present: %v", fn.name, err)
				}
			}
			t.Logf("name variant %q vs %q: same entry = %v", variant.file, nfcName, runningOnSameEntry)
		})
	}
}
