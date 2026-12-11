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

package lock_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/fileflow/deleteguard"
	"github.com/spf13/fileflow/lock"
)

const (
	helperModeEnv    = "FILEFLOW_LOCK_TEST_HELPER"
	helperLockEnv    = "FILEFLOW_LOCK_TEST_PATH"
	helperStateEnv   = "FILEFLOW_LOCK_TEST_STATE"
	helperRoundsEnv  = "FILEFLOW_LOCK_TEST_ROUNDS"
	helperReadyToken = "LOCKED"
)

// TestLockSubprocessHelper is the re-exec entry point for cross-process lock
// tests. It is a no-op during ordinary test runs.
func TestLockSubprocessHelper(t *testing.T) {
	mode := os.Getenv(helperModeEnv)
	if mode == "" {
		return
	}
	lockPath := os.Getenv(helperLockEnv)
	switch mode {
	case "hold":
		l, err := lock.Acquire(context.Background(), lockPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "helper acquire: %v\n", err)
			os.Exit(2)
		}
		fmt.Println(helperReadyToken)
		// Hold the lock until parent closes stdin.
		_, _ = io.Copy(io.Discard, os.Stdin)
		if err := l.Unlock(); err != nil {
			fmt.Fprintf(os.Stderr, "helper unlock: %v\n", err)
			os.Exit(3)
		}
		os.Exit(0)

	case "contend":
		statePath := os.Getenv(helperStateEnv)
		rounds, err := strconv.Atoi(os.Getenv(helperRoundsEnv))
		if err != nil || rounds <= 0 {
			fmt.Fprintf(os.Stderr, "helper invalid rounds: %q\n", os.Getenv(helperRoundsEnv))
			os.Exit(2)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for range rounds {
			l, err := lock.Acquire(ctx, lockPath, lock.WithBackoff(time.Millisecond, 10*time.Millisecond))
			if err != nil {
				fmt.Fprintf(os.Stderr, "helper contend acquire: %v\n", err)
				os.Exit(2)
			}
			var count int
			if raw, err := os.ReadFile(statePath); err == nil {
				text := strings.TrimSpace(string(raw))
				if text != "" {
					count, err = strconv.Atoi(text)
					if err != nil {
						_ = l.Unlock()
						fmt.Fprintf(os.Stderr, "helper parse state %q: %v\n", text, err)
						os.Exit(3)
					}
				}
			} else if !errors.Is(err, fs.ErrNotExist) {
				_ = l.Unlock()
				fmt.Fprintf(os.Stderr, "helper read state: %v\n", err)
				os.Exit(3)
			}
			// Pause briefly inside the critical section to widen any overlap
			// window if mutual exclusion were broken.
			time.Sleep(time.Millisecond)
			if err := os.WriteFile(statePath, []byte(strconv.Itoa(count+1)), 0600); err != nil {
				_ = l.Unlock()
				fmt.Fprintf(os.Stderr, "helper write state: %v\n", err)
				os.Exit(4)
			}
			if err := l.Unlock(); err != nil {
				fmt.Fprintf(os.Stderr, "helper unlock: %v\n", err)
				os.Exit(5)
			}
		}
		os.Exit(0)

	case "sleep":
		fmt.Println(helperReadyToken)
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)

	default:
		fmt.Fprintf(os.Stderr, "unknown helper mode: %q\n", mode)
		os.Exit(2)
	}
}

func startHelper(t *testing.T, mode, lockPath string, extraEnv ...string) (*exec.Cmd, io.WriteCloser, *bufio.Scanner) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestLockSubprocessHelper$")
	cmd.Env = append(os.Environ(),
		helperModeEnv+"="+mode,
		helperLockEnv+"="+lockPath,
	)
	cmd.Env = append(cmd.Env, extraEnv...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start helper: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	scanner := bufio.NewScanner(stdout)
	return cmd, stdin, scanner
}

func TestNoDeleteCallsInLockPackage(t *testing.T) {
	// Structurally enforce the core unlink-safety invariant: production code
	// in package lock must never call any file deletion primitive.
	deleteguard.Assert(t, deleteguard.Config{
		Root: ".",
	})
}

func TestAcquireAndUnlockLeavesLockfile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.lock")

	l, err := lock.Acquire(context.Background(), path)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if l.Path() != path {
		t.Fatalf("Path() = %q; want %q", l.Path(), path)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("lockfile missing while held: %v", err)
	}

	if _, err := lock.TryAcquire(path); !errors.Is(err, lock.ErrLocked) {
		t.Fatalf("TryAcquire while held = %v; want ErrLocked", err)
	}

	if err := l.Unlock(); err != nil {
		t.Fatalf("Unlock: %v", err)
	}

	// Lockfile MUST remain on disk after Unlock (never unlinked).
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("lockfile removed on Unlock: %v", err)
	}

	l2, err := lock.TryAcquire(path)
	if err != nil {
		t.Fatalf("TryAcquire after Unlock: %v", err)
	}
	if err := l2.Unlock(); err != nil {
		t.Fatalf("second Unlock: %v", err)
	}
}

func TestUnlockIdempotentAndConcurrent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idempotent.lock")

	// Nil and zero-value locks are harmless no-ops.
	var nilLock *lock.Lock
	if nilLock.Path() != "" {
		t.Fatalf("nil Lock.Path() = %q; want empty", nilLock.Path())
	}
	if err := nilLock.Unlock(); err != nil {
		t.Fatalf("nil Lock.Unlock() = %v; want nil", err)
	}
	var zeroLock lock.Lock
	if zeroLock.Path() != "" {
		t.Fatalf("zero Lock.Path() = %q; want empty", zeroLock.Path())
	}
	if err := zeroLock.Unlock(); err != nil {
		t.Fatalf("zero Lock.Unlock() = %v; want nil", err)
	}

	l, err := lock.TryAcquire(path)
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}

	const goroutines = 16
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	start := make(chan struct{})
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := l.Unlock(); err != nil {
				errs <- err
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Unlock error: %v", err)
	}
	if err := l.Unlock(); err != nil {
		t.Fatalf("repeated Unlock after concurrent unlocks: %v", err)
	}

	// Verify lock is genuinely released.
	l2, err := lock.TryAcquire(path)
	if err != nil {
		t.Fatalf("TryAcquire after concurrent Unlock: %v", err)
	}
	_ = l2.Unlock()
}

func TestTryAcquireErrorType(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "held.lock")

	l, err := lock.TryAcquire(path)
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	defer func() { _ = l.Unlock() }()

	_, err = lock.TryAcquire(path)
	if !errors.Is(err, lock.ErrLocked) {
		t.Fatalf("TryAcquire = %v; want ErrLocked", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "lock" || pathErr.Path != path {
		t.Fatalf("error = %#v; want *os.PathError{Op: \"lock\", Path: %q}", err, path)
	}
}

func TestAcquireWaitsUntilReleased(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wait.lock")

	holder, err := lock.TryAcquire(path)
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}

	acquired := make(chan *lock.Lock, 1)
	errCh := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		l, err := lock.Acquire(ctx, path, lock.WithBackoff(time.Millisecond, 5*time.Millisecond))
		if err != nil {
			errCh <- err
			return
		}
		acquired <- l
	}()

	// Wait briefly to ensure waiter is contending, then release.
	time.Sleep(20 * time.Millisecond)
	select {
	case l := <-acquired:
		_ = l.Unlock()
		_ = holder.Unlock()
		t.Fatal("waiter acquired lock while holder still held it")
	default:
	}

	if err := holder.Unlock(); err != nil {
		t.Fatalf("holder.Unlock: %v", err)
	}

	select {
	case err := <-errCh:
		t.Fatalf("waiter Acquire failed: %v", err)
	case l := <-acquired:
		if err := l.Unlock(); err != nil {
			t.Fatalf("waiter.Unlock: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter timed out after holder unlocked")
	}
}

func TestAcquireContextCancellation(t *testing.T) {
	t.Run("nil context", func(t *testing.T) {
		dir := t.TempDir()
		//nolint:staticcheck // intentionally testing nil context handling
		_, err := lock.Acquire(nil, filepath.Join(dir, "app.lock"))
		if !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("Acquire(nil) = %v; want fs.ErrInvalid", err)
		}
	})

	t.Run("already canceled does not touch filesystem", func(t *testing.T) {
		dir := t.TempDir()
		missingDir := filepath.Join(dir, "never-created")
		path := filepath.Join(missingDir, "app.lock")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := lock.Acquire(ctx, path)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Acquire(canceled) = %v; want context.Canceled", err)
		}
		if _, statErr := os.Stat(missingDir); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("missing directory created despite canceled context: %v", statErr)
		}
	})

	t.Run("deadline exceeded while contended", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "contended.lock")

		holder, err := lock.TryAcquire(path)
		if err != nil {
			t.Fatalf("TryAcquire: %v", err)
		}
		defer func() { _ = holder.Unlock() }()

		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
		defer cancel()

		_, err = lock.Acquire(ctx, path, lock.WithBackoff(2*time.Millisecond, 10*time.Millisecond))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Acquire timeout = %v; want context.DeadlineExceeded", err)
		}
	})

	t.Run("canceled while contended", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "cancel-wait.lock")

		holder, err := lock.TryAcquire(path)
		if err != nil {
			t.Fatalf("TryAcquire: %v", err)
		}
		defer func() { _ = holder.Unlock() }()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(25 * time.Millisecond)
			cancel()
		}()

		_, err = lock.Acquire(ctx, path, lock.WithBackoff(2*time.Millisecond, 10*time.Millisecond))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Acquire cancel = %v; want context.Canceled", err)
		}
	})
}

func TestParentDirAndModeOptions(t *testing.T) {
	t.Run("creates missing parent dirs by default", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "nested", "dir", "app.lock")

		l, err := lock.Acquire(context.Background(), path, lock.WithDirMode(0700), lock.WithFileMode(0600))
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		defer func() { _ = l.Unlock() }()

		if runtime.GOOS != "windows" {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("Stat lockfile: %v", err)
			}
			if got := info.Mode().Perm(); got != 0600 {
				t.Fatalf("lockfile mode = %o; want 0600", got)
			}
			dirInfo, err := os.Stat(filepath.Dir(path))
			if err != nil {
				t.Fatalf("Stat parent dir: %v", err)
			}
			if got := dirInfo.Mode().Perm(); got != 0700 {
				t.Fatalf("parent dir mode = %o; want 0700", got)
			}
		}
	})

	t.Run("WithNoCreateDirs fails on missing parent", func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "absent")
		path := filepath.Join(missing, "app.lock")

		_, err := lock.TryAcquire(path, lock.WithNoCreateDirs())
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("TryAcquire(WithNoCreateDirs) = %v; want fs.ErrNotExist", err)
		}
		if _, statErr := os.Stat(missing); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("directory created despite WithNoCreateDirs: %v", statErr)
		}
	})
}

func TestRejectsInvalidPathsAndSymlinks(t *testing.T) {
	dir := t.TempDir()

	for _, bad := range []string{"", ".", "..", dir + string(os.PathSeparator), filepath.Join(dir, "sub") + string(os.PathSeparator)} {
		if _, err := lock.TryAcquire(bad); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("TryAcquire(%q) = %v; want fs.ErrInvalid", bad, err)
		}
		if _, err := lock.Acquire(context.Background(), bad); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("Acquire(%q) = %v; want fs.ErrInvalid", bad, err)
		}
	}

	// Existing directory is rejected without modifying it.
	subDir := filepath.Join(dir, "existing-dir")
	if err := os.Mkdir(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.TryAcquire(subDir); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("TryAcquire(directory) = %v; want fs.ErrInvalid", err)
	}

	// Symlink to existing file is rejected and target is untouched.
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("precious"), 0600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "link.lock")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := lock.TryAcquire(linkPath); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("TryAcquire(symlink) = %v; want fs.ErrInvalid", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "precious" {
		t.Fatalf("symlink target disturbed: %q, %v", got, err)
	}

	// Dangling symlink is rejected and target is NOT created.
	danglingTarget := filepath.Join(dir, "should-not-exist")
	danglingLink := filepath.Join(dir, "dangling.lock")
	if err := os.Symlink(danglingTarget, danglingLink); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.TryAcquire(danglingLink); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("TryAcquire(dangling symlink) = %v; want fs.ErrInvalid", err)
	}
	if _, err := os.Lstat(danglingTarget); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("dangling symlink target was created: %v", err)
	}
}

func TestInProcessMutualExclusion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "goroutines.lock")

	const (
		workers = 8
		rounds  = 15
	)
	var (
		active   atomic.Int32
		overlaps atomic.Int32
		total    atomic.Int32
	)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range rounds {
				l, err := lock.Acquire(ctx, path, lock.WithBackoff(time.Millisecond, 5*time.Millisecond))
				if err != nil {
					errs <- err
					return
				}
				if active.Add(1) != 1 {
					overlaps.Add(1)
				}
				runtime.Gosched()
				time.Sleep(time.Millisecond)
				active.Add(-1)
				total.Add(1)
				if err := l.Unlock(); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("worker error: %v", err)
	}
	if overlaps.Load() != 0 {
		t.Fatalf("observed %d overlapping critical sections", overlaps.Load())
	}
	if got, want := total.Load(), int32(workers*rounds); got != want {
		t.Fatalf("completed = %d; want %d", got, want)
	}
}

func TestCrossProcessHoldAndRelease(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "crossproc.lock")

	cmd, stdin, scanner := startHelper(t, "hold", path)
	if !scanner.Scan() || strings.TrimSpace(scanner.Text()) != helperReadyToken {
		t.Fatalf("helper failed to signal ready: text=%q err=%v", scanner.Text(), scanner.Err())
	}

	// While child holds the lock, parent must see ErrLocked and deadline timeout.
	if _, err := lock.TryAcquire(path); !errors.Is(err, lock.ErrLocked) {
		t.Fatalf("TryAcquire while child holds lock = %v; want ErrLocked", err)
	}
	shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := lock.Acquire(shortCtx, path, lock.WithBackoff(2*time.Millisecond, 10*time.Millisecond)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire while child holds lock = %v; want context.DeadlineExceeded", err)
	}

	// Tell child to unlock and exit, then parent must acquire cleanly.
	if err := stdin.Close(); err != nil {
		t.Fatalf("closing child stdin: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper exited with error: %v", err)
	}

	ctx, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	l, err := lock.Acquire(ctx, path)
	if err != nil {
		t.Fatalf("parent Acquire after child released: %v", err)
	}
	if err := l.Unlock(); err != nil {
		t.Fatalf("parent Unlock: %v", err)
	}
}

func TestCrossProcessMutualExclusion(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "contend.lock")
	statePath := filepath.Join(dir, "counter.txt")

	const (
		procs  = 4
		rounds = 15
	)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	cmds := make([]*exec.Cmd, procs)
	stderrs := make([]strings.Builder, procs)
	for i := range procs {
		cmd := exec.Command(exe, "-test.run=^TestLockSubprocessHelper$")
		cmd.Env = append(os.Environ(),
			helperModeEnv+"=contend",
			helperLockEnv+"="+lockPath,
			helperStateEnv+"="+statePath,
			helperRoundsEnv+"="+strconv.Itoa(rounds),
		)
		cmd.Stderr = &stderrs[i]
		if err := cmd.Start(); err != nil {
			t.Fatalf("start child %d: %v", i, err)
		}
		cmds[i] = cmd
	}

	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child %d failed: %v\nstderr: %s", i, err, stderrs[i].String())
		}
	}

	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("ReadFile state: %v", err)
	}
	got, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("parse counter %q: %v", string(raw), err)
	}
	want := procs * rounds
	if got != want {
		t.Fatalf("cross-process counter = %d; want %d (mutual exclusion broken)", got, want)
	}
	if _, err := os.Lstat(lockPath); err != nil {
		t.Fatalf("lockfile missing after contention: %v", err)
	}
}

func TestChildProcessDoesNotInheritLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cloexec.lock")

	l, err := lock.TryAcquire(path)
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}

	// Spawn a child while holding the lock. Because the lock handle is
	// close-on-exec / non-inheritable, releasing the lock in the parent must
	// immediately make it acquirable even while the child is still alive.
	cmd, stdin, scanner := startHelper(t, "sleep", path)
	if !scanner.Scan() || strings.TrimSpace(scanner.Text()) != helperReadyToken {
		_ = l.Unlock()
		t.Fatalf("sleep helper failed to start: text=%q err=%v", scanner.Text(), scanner.Err())
	}

	if err := l.Unlock(); err != nil {
		t.Fatalf("parent Unlock: %v", err)
	}

	l2, err := lock.TryAcquire(path)
	if err != nil {
		t.Fatalf("TryAcquire while child still alive = %v; lock handle leaked to child", err)
	}
	if err := l2.Unlock(); err != nil {
		t.Fatalf("l2.Unlock: %v", err)
	}

	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("sleep helper exit: %v", err)
	}
}
