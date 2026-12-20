package fileflow

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func assertNoStagingFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".fileflow-") {
			t.Fatalf("staging file left behind: %s", e.Name())
		}
	}
}

func TestReplaceBytesWritesNewAndExisting(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "new"
		if existing {
			name = "existing"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			dst := filepath.Join(dir, "config.toml")
			if existing {
				writeReplacementFixture(t, dst, "old deck")
			}
			if err := ReplaceBytes(dst, []byte("new deck"), 0600); err != nil {
				t.Fatal(err)
			}
			assertReplacementContents(t, dst, "new deck")
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != "config.toml" {
				t.Fatalf("unexpected files after replace: %v", entries)
			}
		})
	}
}

func TestReplaceFuncStreams(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	var flow Flow
	err := flow.ReplaceFunc(dst, 0600, func(w io.Writer) error {
		_, err := io.Copy(w, strings.NewReader("streamed deck"))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	assertReplacementContents(t, dst, "streamed deck")
	assertNoStagingFiles(t, dir)
}

func TestReplaceBytesWriteErrorPreservesDestination(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	writeReplacementFixture(t, dst, "old deck")
	writeErr := errors.New("write exploded")
	err := ReplaceFunc(dst, 0600, func(w io.Writer) error {
		if _, err := io.WriteString(w, "partial"); err != nil {
			return err
		}
		return writeErr
	})
	if !errors.Is(err, writeErr) {
		t.Fatalf("ReplaceFunc error = %v; want %v", err, writeErr)
	}
	assertReplacementContents(t, dst, "old deck")
	assertNoStagingFiles(t, dir)
}

func TestReplaceBytesSyncFailurePreservesDestination(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	writeReplacementFixture(t, dst, "old deck")
	syncErr := errors.New("sync exploded")
	testHookReplaceSync = func(*os.File) error { return syncErr }
	t.Cleanup(func() { testHookReplaceSync = nil })
	err := ReplaceBytes(dst, []byte("new deck"), 0600)
	if !errors.Is(err, syncErr) {
		t.Fatalf("ReplaceBytes error = %v; want %v", err, syncErr)
	}
	assertReplacementContents(t, dst, "old deck")
	assertNoStagingFiles(t, dir)
}

// TestReplaceBytesSyncSeesMode proves the staging file already carries perm
// when it is synced, so a crash after the sync cannot publish the 0600 staging
// mode.
func TestReplaceBytesSyncSeesMode(t *testing.T) {
	for _, perm := range []fs.FileMode{0600, 0444} {
		t.Run(perm.String(), func(t *testing.T) {
			if runtime.GOOS == "windows" && perm != 0444 {
				t.Skip("Windows exposes only the read-only attribute, not permission bits")
			}
			dir := t.TempDir()
			dst := filepath.Join(dir, "deck")
			writeReplacementFixture(t, dst, "old deck")
			var sawMode fs.FileMode
			testHookReplaceSync = func(f *os.File) error {
				info, err := f.Stat()
				if err != nil {
					return err
				}
				sawMode = info.Mode().Perm()
				return nil
			}
			t.Cleanup(func() { testHookReplaceSync = nil })
			if err := ReplaceBytes(dst, []byte("new deck"), perm); err != nil {
				t.Fatal(err)
			}
			if sawMode != perm {
				t.Errorf("staging mode at sync = %o; want %o", sawMode, perm)
			}
			assertReplacementContents(t, dst, "new deck")
			if runtime.GOOS != "windows" {
				info, err := os.Stat(dst)
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Mode().Perm(); got != perm {
					t.Errorf("published mode = %o; want %o", got, perm)
				}
			}
		})
	}
}

// TestReplaceBytesSyncFailureReadOnlyCleansUp covers a failed sync after a
// read-only perm was applied: the staging file is removed even though its mode
// denies writing.
func TestReplaceBytesSyncFailureReadOnlyCleansUp(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	writeReplacementFixture(t, dst, "old deck")
	syncErr := errors.New("sync exploded")
	testHookReplaceSync = func(*os.File) error { return syncErr }
	t.Cleanup(func() { testHookReplaceSync = nil })
	err := ReplaceBytes(dst, []byte("new deck"), 0444)
	if !errors.Is(err, syncErr) {
		t.Fatalf("ReplaceBytes error = %v; want %v", err, syncErr)
	}
	assertReplacementContents(t, dst, "old deck")
	assertNoStagingFiles(t, dir)
}

// A directory-sync failure after the rename is the one error path that leaves
// the new content published: the caller gets a non-nil error and dst already
// holds the new bytes.
func TestReplaceBytesSyncDirFailureKeepsPublishedContent(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	writeReplacementFixture(t, dst, "old deck")
	syncErr := errors.New("dir sync exploded")
	testHookReplaceSyncDir = func(gotDir string) error {
		if gotDir != dir {
			t.Fatalf("hook dir = %q; want %q", gotDir, dir)
		}
		return syncErr
	}
	t.Cleanup(func() { testHookReplaceSyncDir = nil })
	err := ReplaceBytes(dst, []byte("new deck"), 0600)
	if !errors.Is(err, syncErr) {
		t.Fatalf("ReplaceBytes error = %v; want %v", err, syncErr)
	}
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("post-publish error = %v; want only the sync failure", err)
	}
	assertReplacementContents(t, dst, "new deck")
	assertNoStagingFiles(t, dir)
}

// The staging file must already carry perm and the full content before it is
// renamed: after publication there is no window with the 0600 staging mode.
func TestReplaceBytesRenameFailureCleansUp(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	writeReplacementFixture(t, dst, "old deck")
	renameErr := errors.New("rename exploded")
	testHookReplaceRename = func(tmpName, gotDst string) error {
		if gotDst != dst {
			t.Fatalf("hook dst = %q; want %q", gotDst, dst)
		}
		info, err := os.Stat(tmpName)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0640 {
			t.Fatalf("staging mode = %o; want 0640 before rename", info.Mode().Perm())
		}
		data, err := os.ReadFile(tmpName)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "new deck" {
			t.Fatalf("staging content = %q; want %q", data, "new deck")
		}
		return renameErr
	}
	t.Cleanup(func() { testHookReplaceRename = nil })
	err := ReplaceBytes(dst, []byte("new deck"), 0640)
	if !errors.Is(err, renameErr) {
		t.Fatalf("ReplaceBytes error = %v; want %v", err, renameErr)
	}
	assertReplacementContents(t, dst, "old deck")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "deck" {
		t.Fatalf("staging not cleaned up: %v", entries)
	}
}

func TestReplaceBytesDestinationSymlinkDoesNotFollow(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	target := filepath.Join(dir, "target")
	writeReplacementFixture(t, target, "outside data")
	if err := os.Symlink(target, dst); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := ReplaceBytes(dst, []byte("new deck"), 0600); err != nil {
		t.Fatal(err)
	}
	assertReplacementContents(t, dst, "new deck")
	assertReplacementContents(t, target, "outside data")
	info, err := os.Lstat(dst)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("destination is not the published regular file: %v, %v", info, err)
	}
}

func TestReplaceBytesPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows exposes only the read-only attribute, not permission bits")
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	for _, perm := range []fs.FileMode{0600, 0640, 0644, 0755} {
		if err := ReplaceBytes(dst, []byte("deck"), perm); err != nil {
			t.Fatalf("perm %o: %v", perm, err)
		}
		info, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != perm {
			t.Fatalf("perm = %o; want %o", got, perm)
		}
	}
}

// A concurrent reader must always see a complete destination, never a partial
// staging write or a missing path.
func TestReplaceBytesReadersSeeCompleteFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows open-file sharing can reject replacement; concurrency is covered without a reader")
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	a, b := bytes.Repeat([]byte("a"), 65536), bytes.Repeat([]byte("b"), 65536)
	if err := os.WriteFile(dst, a, 0600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		for {
			data, err := os.ReadFile(dst)
			if err != nil {
				done <- err
				return
			}
			if !bytes.Equal(data, a) && !bytes.Equal(data, b) {
				done <- errors.New("reader observed incomplete destination")
				return
			}
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
		}
	}()
	defer func() {
		close(stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for i := range 32 {
		data := a
		if i%2 == 0 {
			data = b
		}
		if err := ReplaceBytes(dst, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// Concurrent replacements of one destination must each publish whole content:
// the last rename wins, with no interleaved bytes or surviving staging files.
func TestReplaceBytesConcurrent(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	payloads := make([][]byte, 8)
	for i := range payloads {
		payloads[i] = bytes.Repeat([]byte{byte('a' + i)}, 4096)
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(payloads))
	for _, data := range payloads {
		wg.Add(1)
		go func(data []byte) {
			defer wg.Done()
			for range 16 {
				if err := ReplaceBytes(dst, data, 0600); err != nil {
					errs <- err
					return
				}
			}
		}(data)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	whole := false
	for _, data := range payloads {
		if bytes.Equal(got, data) {
			whole = true
			break
		}
	}
	if !whole {
		t.Fatalf("destination holds %d bytes that match no single payload", len(got))
	}
	assertNoStagingFiles(t, dir)
}

func TestReplaceBytesRespectsRequiredDestinationDirectory(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "missing", "deck")
	flow := Flow{NoCreateDirs: true}
	err := flow.ReplaceBytes(dst, []byte("deck"), 0600)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReplaceBytes error = %v; want fs.ErrNotExist", err)
	}
	if _, statErr := os.Stat(filepath.Dir(dst)); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("directory created despite NoCreateDirs: %v", statErr)
	}
}

func TestReplaceBytesNilWrite(t *testing.T) {
	err := ReplaceFunc(filepath.Join(t.TempDir(), "deck"), 0600, nil)
	if !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("ReplaceFunc(nil) = %v; want fs.ErrInvalid", err)
	}
}

func TestReplaceBytesCannotOverwriteDirectory(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	if err := os.Mkdir(dst, 0755); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceBytes(dst, []byte("new deck"), 0600); err == nil {
		t.Fatal("ReplaceBytes succeeded over a directory")
	}
	info, err := os.Stat(dst)
	if err != nil || !info.IsDir() {
		t.Fatalf("destination directory disturbed: %v, %v", info, err)
	}
	assertNoStagingFiles(t, dir)
}

func TestReplaceBytesLargePayload(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "deck")
	data := bytes.Repeat([]byte("payload"), 1<<16)
	if err := ReplaceBytes(dst, data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("content mismatch: got %d bytes, want %d", len(got), len(data))
	}
}

func TestReplaceBytesRejectsDirectoryShapedDst(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "should-not-create")
	for _, dst := range []string{"", ".", "..", subDir + string(os.PathSeparator)} {
		err := ReplaceBytes(dst, []byte("data"), 0600)
		if !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("ReplaceBytes(%q) = %v; want fs.ErrInvalid", dst, err)
		}
	}
	if _, err := os.Stat(subDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("directory created for directory-shaped dst: %v", err)
	}
	assertNoStagingFiles(t, dir)
}

func TestReplaceBytesEmptyPayloadAndDirMode(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "nested", "empty.cfg")
	flow := Flow{DirMode: 0700}
	if err := flow.ReplaceBytes(dst, nil, 0600); err != nil {
		t.Fatalf("ReplaceBytes(nil): %v", err)
	}
	assertReplacementContents(t, dst, "")
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Dir(dst))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0700 {
			t.Fatalf("created dir mode = %o; want 0700", got)
		}
	}
}
