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
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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
// on a share; neither function may lose the payload, whether it refuses the
// variant or publishes it as a distinct name.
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

			runningOnSameEntry := false
			writeFixture(t, src, payload)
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
				writeFixture(t, src, payload)
				if !runningOnSameEntry {
					_ = os.Remove(dst)
				}
				err := fn.f(src, dst)
				if err != nil {
					// A refusal must leave the source as the file with the payload.
					if got, srcErr := os.ReadFile(src); srcErr != nil || !bytes.Equal(got, payload) {
						t.Fatalf("%s() failed (%v) and the source is gone or changed: %v", fn.name, err, srcErr)
					}
					if runningOnSameEntry {
						t.Logf("%s() refused %q with %v", fn.name, variant.file, err)
					}
					continue
				}
				if got, dstErr := os.ReadFile(dst); dstErr != nil || !bytes.Equal(got, payload) {
					t.Fatalf("%s() succeeded but %q does not hold the payload: %v", fn.name, variant.file, dstErr)
				}
			}

			// CopyExclusive: a copy keeps the source, so the payload must be at
			// both paths after a success and at the source after a refusal.
			writeFixture(t, src, payload)
			if !runningOnSameEntry {
				_ = os.Remove(dst)
			}
			sum, err := (&Flow{}).CopyExclusive(context.Background(), src, dst)
			if err != nil {
				if got, srcErr := os.ReadFile(src); srcErr != nil || !bytes.Equal(got, payload) {
					t.Fatalf("CopyExclusive() failed (%v) and the source is gone or changed: %v", err, srcErr)
				}
				if runningOnSameEntry {
					t.Logf("CopyExclusive() refused %q with %v", variant.file, err)
				}
			} else {
				if sum != digestOf(payload) {
					t.Errorf("CopyExclusive() digest = %s; want %s", sum, digestOf(payload))
				}
				if got, srcErr := os.ReadFile(src); srcErr != nil || !bytes.Equal(got, payload) {
					t.Errorf("CopyExclusive() source = %q, %v; want unchanged", got, srcErr)
				}
				if got, dstErr := os.ReadFile(dst); dstErr != nil || !bytes.Equal(got, payload) {
					t.Errorf("CopyExclusive() destination = %q, %v; want the payload", got, dstErr)
				}
				_ = os.Remove(dst)
			}
			t.Logf("name variant %q vs %q: same entry = %v", variant.file, nfcName, runningOnSameEntry)
		})
	}
}

// TestRealDiskCopyExclusiveCrash kills a child process in the middle of a
// copy and shows what is left: a partial destination and an intact source.
func TestRealDiskCopyExclusiveCrash(t *testing.T) {
	dir := realDiskDir(t, "FILEFLOW_REALDISK_DIR")
	src := filepath.Join(dir, "copy-crash-src")
	dst := filepath.Join(dir, "copy-crash-dst")
	defer func() { _ = os.Remove(src) }()
	defer func() { _ = os.Remove(dst) }()

	data := bytes.Repeat([]byte("x"), 8<<20)
	writeFixture(t, src, data)

	cmd := exec.Command(testExecutable(t), "-test.run=^TestRealDiskCopyExclusiveCrashChild$")
	cmd.Env = append(os.Environ(), "FILEFLOW_REALDISK_CHILD_SRC="+src, "FILEFLOW_REALDISK_CHILD_DST="+dst)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, readErr := bufio.NewReader(stdout).ReadString('\n')
	if readErr != nil || !strings.Contains(line, "FILEFLOW-COPYING") {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("child did not reach the copy: %q, %v", line, readErr)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("no partial file left: %v", err)
	}
	if info.Size() == 0 || info.Size() >= int64(len(data)) {
		t.Errorf("partial destination size = %d; want between 1 and %d", info.Size(), len(data)-1)
	}
	if got := readFixture(t, src); !bytes.Equal(got, data) {
		t.Errorf("source changed")
	}
	t.Logf("after SIGKILL mid-copy: %q is %d bytes, source intact", dst, info.Size())
}

// TestRealDiskCopyExclusiveCrashChild blocks after its first copied chunk so
// the test process can kill it mid-copy.
func TestRealDiskCopyExclusiveCrashChild(t *testing.T) {
	src := os.Getenv("FILEFLOW_REALDISK_CHILD_SRC")
	dst := os.Getenv("FILEFLOW_REALDISK_CHILD_DST")
	if src == "" || dst == "" {
		t.Skip("helper process")
	}
	var f Flow
	f.Progress = func(done, total int64) {
		if done > 0 {
			_, _ = fmt.Fprintln(os.Stdout, "FILEFLOW-COPYING")
			_ = os.Stdout.Sync()
			select {}
		}
	}
	_, _ = f.CopyExclusive(context.Background(), src, dst)
}

// TestMeasureCopyExclusiveRemoveVerified measures a 1 GiB copy and the
// RemoveVerified read-back on a real share, so the cost of the second full read
// is known. One run; the file is removed afterwards.
func TestMeasureCopyExclusiveRemoveVerified(t *testing.T) {
	dir := realDiskDir(t, "FILEFLOW_MEASURE_DIR")
	const size = 1 << 30
	src := filepath.Join(dir, fmt.Sprintf("measure-copy-src-%d", os.Getpid()))
	dst := filepath.Join(dir, fmt.Sprintf("measure-copy-dst-%d", os.Getpid()))
	_ = os.Remove(src)
	_ = os.Remove(dst)
	defer func() { _ = os.Remove(src) }()
	defer func() { _ = os.Remove(dst) }()

	out, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	zero := make([]byte, 1<<20)
	if _, err := io.CopyN(out, bytes.NewReader(bytes.Repeat(zero, size/len(zero))), size); err != nil {
		_ = out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}

	var f Flow
	start := time.Now()
	sum, err := f.CopyExclusive(context.Background(), src, dst)
	if err != nil {
		t.Fatalf("CopyExclusive() error: %v", err)
	}
	copyTime := time.Since(start)

	start = time.Now()
	if err := RemoveVerified(src, dst); err != nil {
		t.Fatalf("RemoveVerified() error: %v", err)
	}
	verifyTime := time.Since(start)

	t.Logf("1 GiB CopyExclusive: %v (digest %s)", copyTime.Round(time.Millisecond), sum)
	t.Logf("1 GiB RemoveVerified: %v (reads both files)", verifyTime.Round(time.Millisecond))
}
