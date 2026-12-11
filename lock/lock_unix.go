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

package lock

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

type lockHandle struct {
	file *os.File
}

// testHookAfterFlock, when non-nil, runs between flock acquisition and the
// live-inode lstat check. Set only by whitebox tests.
var testHookAfterFlock func()

// tryAcquirePlatform opens path without following symlinks, acquires a
// non-blocking exclusive flock, and verifies that the locked descriptor still
// refers to the live inode linked at path.
func tryAcquirePlatform(path string, fileMode fs.FileMode) (lockHandle, bool, error) {
	fd, err := openNoFollow(path, fileMode)
	if err != nil {
		return lockHandle{}, false, classifyOpenError(path, err)
	}

	var fdStat unix.Stat_t
	if err := fstatRetry(fd, &fdStat); err != nil {
		_ = unix.Close(fd)
		return lockHandle{}, false, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	if uint32(fdStat.Mode)&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return lockHandle{}, false, &os.PathError{
			Op:   "lock",
			Path: path,
			Err:  fmt.Errorf("not a regular file: %w", fs.ErrInvalid),
		}
	}

	if err := flockRetry(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = unix.Close(fd)
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return lockHandle{}, false, &os.PathError{Op: "lock", Path: path, Err: ErrLocked}
		}
		return lockHandle{}, false, &os.PathError{Op: "lock", Path: path, Err: err}
	}

	if testHookAfterFlock != nil {
		testHookAfterFlock()
	}

	// Verify the inode we just locked is still the live entry at path. If an
	// external actor unlinked or replaced path between open and flock, release
	// the stale descriptor and let the caller retry.
	var pathStat unix.Stat_t
	if err := lstatRetry(path, &pathStat); err != nil || pathStat.Dev != fdStat.Dev || pathStat.Ino != fdStat.Ino {
		_ = flockRetry(fd, unix.LOCK_UN)
		_ = unix.Close(fd)
		return lockHandle{}, true, &os.PathError{Op: "lock", Path: path, Err: errStaleLock}
	}

	return lockHandle{file: os.NewFile(uintptr(fd), path)}, false, nil
}

// unlock releases the advisory flock and closes the file descriptor without
// ever unlinking the lockfile.
func (h *lockHandle) unlock(path string) error {
	if h.file == nil {
		return nil
	}
	f := h.file
	h.file = nil

	var unlockErr error
	if sc, err := f.SyscallConn(); err == nil {
		var flockErr error
		ctrlErr := sc.Control(func(fd uintptr) {
			flockErr = flockRetry(int(fd), unix.LOCK_UN)
		})
		unlockErr = errors.Join(ctrlErr, flockErr)
	}
	closeErr := f.Close()
	if err := errors.Join(unlockErr, closeErr); err != nil {
		return &os.PathError{Op: "unlock", Path: path, Err: err}
	}
	return nil
}

func openNoFollow(path string, fileMode fs.FileMode) (int, error) {
	// O_NONBLOCK prevents blocking indefinitely if path is a FIFO; O_NOFOLLOW
	// blocks symlink traversal atomically; O_CLOEXEC prevents child processes
	// from inheriting the lock descriptor.
	const flags = unix.O_RDWR | unix.O_CREAT | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	for {
		fd, err := unix.Open(path, flags, uint32(fileMode.Perm()))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return fd, err
	}
}

func classifyOpenError(path string, err error) error {
	if errors.Is(err, unix.ELOOP) {
		return &os.PathError{
			Op:   "lock",
			Path: path,
			Err:  fmt.Errorf("symlink not allowed: %w", fs.ErrInvalid),
		}
	}
	if errors.Is(err, unix.EISDIR) {
		return &os.PathError{
			Op:   "lock",
			Path: path,
			Err:  fmt.Errorf("not a regular file: %w", fs.ErrInvalid),
		}
	}
	// Some BSDs return EMLINK or EFTYPE rather than ELOOP for O_NOFOLLOW on a
	// symlink; classify those consistently with fs.ErrInvalid as well.
	if info, lerr := os.Lstat(path); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return &os.PathError{
				Op:   "lock",
				Path: path,
				Err:  fmt.Errorf("symlink not allowed: %w", fs.ErrInvalid),
			}
		}
		if !info.Mode().IsRegular() {
			return &os.PathError{
				Op:   "lock",
				Path: path,
				Err:  fmt.Errorf("not a regular file: %w", fs.ErrInvalid),
			}
		}
	}
	return &os.PathError{Op: "lock", Path: path, Err: err}
}

func flockRetry(fd, how int) error {
	for {
		err := unix.Flock(fd, how)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func fstatRetry(fd int, st *unix.Stat_t) error {
	for {
		err := unix.Fstat(fd, st)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func lstatRetry(path string, st *unix.Stat_t) error {
	for {
		err := unix.Lstat(path, st)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}
