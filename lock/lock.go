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

// Package lock provides cross-process advisory file locking.
//
// Acquire and TryAcquire obtain an exclusive advisory lock on a regular file
// using flock(2) on Unix and LockFileEx on Windows. Because every acquisition
// opens a fresh file descriptor or handle, locks also provide mutual exclusion
// across goroutines within the same process.
//
// Never delete the lockfile while anyone may be using it. This package never
// does. On Unix, deleting a held lockfile lets a second process take the lock.
//
// # Why Lockfiles Are Never Unlinked
//
// [Lock.Unlock] releases the advisory lock and closes the underlying handle,
// but intentionally leaves the lockfile on disk. On POSIX systems, unlinking a
// lockfile on unlock introduces a classic mutual-exclusion race:
//
//  1. Process A holds flock on inode 1 ("app.lock").
//  2. Process B opens "app.lock" (inode 1) and waits for the lock.
//  3. Process A unlinks "app.lock" and unlocks inode 1.
//  4. Process B wakes up holding the lock on the unlinked inode 1.
//  5. Process C opens "app.lock", creates a new inode 2, and immediately
//     acquires flock on inode 2.
//
// Processes B and C now execute the critical section simultaneously. Keeping
// the zero-byte sentinel file in place ensures every contender locks the same
// inode across lock/unlock cycles. On Unix, each acquisition also verifies
// after locking that the locked descriptor still matches the live inode at the
// requested path, closing and retrying if an external actor unlinked or
// replaced the file in flight.
//
// # Symlink and Special-File Safety
//
// Lockfiles must be regular files. Symlinks at the lock path are never
// followed (O_NOFOLLOW on Unix; FILE_FLAG_OPEN_REPARSE_POINT on Windows), and
// directories, FIFOs, sockets, and device nodes are rejected with an error
// matching [fs.ErrInvalid]. Opened descriptors are marked close-on-exec (and
// non-inheritable on Windows) so child processes never inherit held locks.
package lock

import (
	"context"
	"errors"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	// DefaultFileMode is the permission mode used when creating a lockfile.
	DefaultFileMode fs.FileMode = 0600

	// DefaultDirMode is the permission mode used when creating missing parent
	// directories for a lockfile.
	DefaultDirMode fs.FileMode = 0755

	defaultInitialBackoff = 2 * time.Millisecond
	defaultMaxBackoff     = 100 * time.Millisecond

	// maxTryStaleRetries bounds retries in TryAcquire if an external actor
	// repeatedly unlinks or replaces the lockfile between open and lock.
	maxTryStaleRetries = 5
)

// ErrLocked is returned (wrapped in *os.PathError) by [TryAcquire] when the
// lockfile is already held by another process or goroutine.
var ErrLocked = errors.New("file is already locked")

// errStaleLock is returned when an external actor repeatedly replaces the
// lockfile during a non-blocking TryAcquire.
var errStaleLock = errors.New("lockfile replaced concurrently")

type config struct {
	fileMode       fs.FileMode
	dirMode        fs.FileMode
	noCreateDirs   bool
	initialBackoff time.Duration
	maxBackoff     time.Duration
}

func defaultConfig() config {
	return config{
		fileMode:       DefaultFileMode,
		dirMode:        DefaultDirMode,
		initialBackoff: defaultInitialBackoff,
		maxBackoff:     defaultMaxBackoff,
	}
}

// Option configures [Acquire] and [TryAcquire].
type Option func(*config)

// WithFileMode sets the permission bits used when creating a new lockfile.
// Zero or non-permission bits fall back to [DefaultFileMode] (0600). Existing
// lockfiles keep their current mode. On Windows, fileMode is ignored.
func WithFileMode(mode fs.FileMode) Option {
	return func(c *config) {
		if perm := mode.Perm(); perm != 0 {
			c.fileMode = perm
		}
	}
}

// WithDirMode sets the permission bits used when creating missing parent
// directories. Zero or non-permission bits fall back to [DefaultDirMode] (0755).
func WithDirMode(mode fs.FileMode) Option {
	return func(c *config) {
		if perm := mode.Perm(); perm != 0 {
			c.dirMode = perm
		}
	}
}

// WithNoCreateDirs disables automatic creation of missing parent directories.
// If the parent directory does not exist, acquisition fails with the
// underlying [fs.ErrNotExist].
func WithNoCreateDirs() Option {
	return func(c *config) {
		c.noCreateDirs = true
	}
}

// WithBackoff configures the bounded exponential retry backoff used by
// [Acquire] while waiting for a contended lock. Non-positive values keep their
// defaults (2ms initial, 100ms max). If max is less than initial, max is raised
// to initial. [TryAcquire] ignores this option.
func WithBackoff(initial, max time.Duration) Option {
	return func(c *config) {
		if initial > 0 {
			c.initialBackoff = initial
		}
		if max > 0 {
			c.maxBackoff = max
		}
		if c.maxBackoff < c.initialBackoff {
			c.maxBackoff = c.initialBackoff
		}
	}
}

// Lock represents an acquired exclusive advisory file lock.
//
// Call [Lock.Unlock] when done. Unlock is idempotent, safe for concurrent
// callers, and intentionally leaves the lockfile on disk to avoid the POSIX
// flock unlink race. The zero value represents an unlocked Lock whose Unlock
// method is a no-op.
type Lock struct {
	mu     sync.Mutex
	path   string
	held   bool
	handle lockHandle
}

// Path returns the lockfile path, or the empty string for a nil or zero Lock.
func (l *Lock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// Unlock releases the advisory lock and closes the underlying file handle
// without removing the lockfile. Unlock is idempotent and safe to call
// concurrently; subsequent calls return nil. Once Unlock returns, the OS lock
// has been released.
func (l *Lock) Unlock() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.held {
		return nil
	}
	l.held = false
	h := l.handle
	l.handle = lockHandle{}
	return h.unlock(l.path)
}

// TryAcquire attempts to acquire an exclusive advisory lock on path without
// blocking. If another holder currently owns the lock, TryAcquire returns an
// error matching [ErrLocked]. Missing parent directories are created by default
// unless [WithNoCreateDirs] is passed.
func TryAcquire(path string, opts ...Option) (*Lock, error) {
	cfg := applyOptions(opts)
	if !isFilePath(path) {
		return nil, &os.PathError{Op: "lock", Path: path, Err: fs.ErrInvalid}
	}
	if err := ensureDir(path, cfg); err != nil {
		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}

	for range maxTryStaleRetries {
		h, stale, err := tryAcquirePlatform(path, cfg.fileMode)
		if err == nil {
			return &Lock{path: path, held: true, handle: h}, nil
		}
		if stale {
			continue
		}
		return nil, err
	}
	return nil, &os.PathError{Op: "lock", Path: path, Err: errStaleLock}
}

// Acquire obtains an exclusive advisory lock on path, retrying with bounded
// jittered backoff until the lock is acquired, a permanent error occurs, or
// ctx is done. If ctx is already done on entry, Acquire returns ctx.Err()
// without touching the filesystem. Missing parent directories are created by
// default unless [WithNoCreateDirs] is passed.
func Acquire(ctx context.Context, path string, opts ...Option) (*Lock, error) {
	if ctx == nil {
		return nil, &os.PathError{Op: "lock", Path: path, Err: fs.ErrInvalid}
	}
	if err := ctx.Err(); err != nil {
		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	cfg := applyOptions(opts)
	if !isFilePath(path) {
		return nil, &os.PathError{Op: "lock", Path: path, Err: fs.ErrInvalid}
	}
	if err := ensureDir(path, cfg); err != nil {
		return nil, &os.PathError{Op: "lock", Path: path, Err: err}
	}

	delay := cfg.initialBackoff
	staleRetries := 0
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	for {
		h, stale, err := tryAcquirePlatform(path, cfg.fileMode)
		if err == nil {
			return &Lock{path: path, held: true, handle: h}, nil
		}
		if stale {
			if cerr := ctx.Err(); cerr != nil {
				return nil, &os.PathError{Op: "lock", Path: path, Err: cerr}
			}
			// Retry once immediately on a transient external unlink; fall
			// through to bounded backoff if it keeps repeating.
			staleRetries++
			if staleRetries == 1 {
				continue
			}
		} else if !errors.Is(err, ErrLocked) {
			return nil, err
		}

		wait := jitteredDelay(delay)
		if timer == nil {
			timer = time.NewTimer(wait)
		} else {
			timer.Reset(wait)
		}

		select {
		case <-ctx.Done():
			return nil, &os.PathError{Op: "lock", Path: path, Err: ctx.Err()}
		case <-timer.C:
		}

		if delay < cfg.maxBackoff {
			delay = min(delay*2, cfg.maxBackoff)
		}
	}
}

func applyOptions(opts []Option) config {
	cfg := defaultConfig()
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

func ensureDir(path string, cfg config) error {
	if cfg.noCreateDirs {
		return nil
	}
	return os.MkdirAll(filepath.Dir(path), cfg.dirMode)
}

// isFilePath reports whether path names a file rather than an empty path or a
// directory by shape (trailing separator, ".", or "..").
func isFilePath(path string) bool {
	if path == "" || os.IsPathSeparator(path[len(path)-1]) {
		return false
	}
	base := filepath.Base(path)
	return base != "." && base != ".."
}

// jitteredDelay returns d jittered uniformly within [0.75*d, 1.25*d].
func jitteredDelay(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Millisecond
	}
	quarter := d / 4
	if quarter <= 0 {
		return d
	}
	// Uniform in [-quarter, +quarter].
	offset := rand.Int64N(int64(2*quarter+1)) - int64(quarter)
	return d + time.Duration(offset)
}
