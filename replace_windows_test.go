//go:build windows

package fileflow

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// openWithoutDelete opens path the way an ordinary reader does on Windows,
// without FILE_SHARE_DELETE, so a replace is refused until it is closed.
func openWithoutDelete(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// assertBusyReplaceError requires the refusal a replace gets while dst is open.
func assertBusyReplaceError(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("replace error = %v; want ERROR_ACCESS_DENIED or ERROR_SHARING_VIOLATION", err)
	}
}

// assertRetryGaveUp requires op to have kept trying for the retry budget and
// then returned the busy error. The pauses are capped at 100ms, so the budget
// is nearly all of the wait.
func assertRetryGaveUp(t *testing.T, start time.Time, err error, op string) {
	t.Helper()
	if waited := time.Since(start); waited < 1800*time.Millisecond || waited > 4*time.Second {
		t.Fatalf("%s waited %v before failing; want 1.8s to 4s", op, waited)
	}
	assertBusyReplaceError(t, err)
}

func TestReplaceBytesWaitsForDstToClose(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	writeReplacementFixture(t, dst, "old deck")

	held := openWithoutDelete(t, dst)
	time.AfterFunc(200*time.Millisecond, func() { _ = held.Close() })

	start := time.Now()
	err := ReplaceBytes(dst, []byte("new deck"), 0600)
	waited := time.Since(start)
	if err != nil {
		t.Fatalf("ReplaceBytes with dst held open for 200ms = %v; want success", err)
	}
	if waited < 150*time.Millisecond || waited > time.Second {
		t.Fatalf("ReplaceBytes waited %v; want roughly the 200ms hold", waited)
	}
	assertReplacementContents(t, dst, "new deck")
	assertNoStagingFiles(t, dir)
}

func TestReplaceWaitsForSrcToClose(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "staged")
	dst := filepath.Join(dir, "deck")
	writeReplacementFixture(t, src, "new deck")
	writeReplacementFixture(t, dst, "old deck")

	held := openWithoutDelete(t, src)
	time.AfterFunc(200*time.Millisecond, func() { _ = held.Close() })

	start := time.Now()
	final, err := Replace(src, dst)
	waited := time.Since(start)
	if err != nil {
		t.Fatalf("Replace with src held open for 200ms = %q, %v; want success", final, err)
	}
	if waited < 150*time.Millisecond || waited > time.Second {
		t.Fatalf("Replace waited %v; want roughly the 200ms hold", waited)
	}
	assertReplacementContents(t, dst, "new deck")
	if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("source still present after replace: %v", err)
	}
}

func TestReplaceRetriesWhileDstStaysOpen(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "staged")
	dst := filepath.Join(dir, "deck")
	writeReplacementFixture(t, src, "new deck")
	writeReplacementFixture(t, dst, "old deck")

	held := openWithoutDelete(t, dst)
	defer func() { _ = held.Close() }()

	start := time.Now()
	_, err := Replace(src, dst)
	assertRetryGaveUp(t, start, err, "Replace")
	assertReplacementContents(t, dst, "old deck")
	assertReplacementContents(t, src, "new deck")
}

func TestReplaceBytesRetriesWhileDstStaysOpen(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	writeReplacementFixture(t, dst, "old deck")

	held := openWithoutDelete(t, dst)
	defer func() { _ = held.Close() }()

	start := time.Now()
	err := ReplaceBytes(dst, []byte("new deck"), 0600)
	assertRetryGaveUp(t, start, err, "ReplaceBytes")
	assertReplacementContents(t, dst, "old deck")
	assertNoStagingFiles(t, dir)
}

func TestReplaceFailsAtOnceWhenWaitingCannotHelp(t *testing.T) {
	dir := t.TempDir()
	readOnly := filepath.Join(dir, "read-only")
	writeReplacementFixture(t, readOnly, "old deck")
	if err := os.Chmod(readOnly, 0444); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(dir, "a-directory")
	if err := os.Mkdir(subDir, 0700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "staged")
	writeReplacementFixture(t, src, "new deck")

	for _, dst := range []string{readOnly, subDir} {
		t.Run(filepath.Base(dst), func(t *testing.T) {
			start := time.Now()
			err := ReplaceBytes(dst, []byte("new deck"), 0600)
			if err == nil {
				t.Fatalf("ReplaceBytes(%s) = nil; want an error", filepath.Base(dst))
			}
			if waited := time.Since(start); waited > time.Second {
				t.Fatalf("ReplaceBytes(%s) waited %v; waiting cannot help", filepath.Base(dst), waited)
			}
		})
	}

	assertReplacementContents(t, readOnly, "old deck")
	if info, err := os.Stat(subDir); err != nil || !info.IsDir() {
		t.Fatalf("destination directory = %v, %v; want it left in place", info, err)
	}
	assertNoStagingFiles(t, dir)
}
