//go:build windows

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

	"golang.org/x/sys/windows"
)

type lockHandle struct {
	handle windows.Handle
}

// tryAcquirePlatform opens path without following reparse points (symlinks or
// junctions) and acquires a non-blocking exclusive LockFileEx lock on byte 0.
func tryAcquirePlatform(path string, _ fs.FileMode) (lockHandle, bool, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return lockHandle{}, false, &os.PathError{Op: "lock", Path: path, Err: err}
	}

	// Share read and write so other processes can open handles to contend via
	// LockFileEx, but omit FILE_SHARE_DELETE so the lockfile cannot be unlinked
	// while held. A nil SecurityAttributes keeps the handle non-inheritable.
	const (
		access = windows.GENERIC_READ | windows.GENERIC_WRITE
		share  = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE
		flags  = windows.FILE_ATTRIBUTE_NORMAL | windows.FILE_FLAG_OPEN_REPARSE_POINT
	)
	h, err := windows.CreateFile(p, access, share, nil, windows.OPEN_ALWAYS, flags, 0)
	if err != nil {
		return lockHandle{}, false, classifyCreateError(path, err)
	}

	if fileType, err := windows.GetFileType(h); err != nil || fileType != windows.FILE_TYPE_DISK {
		_ = windows.CloseHandle(h)
		if err != nil {
			return lockHandle{}, false, &os.PathError{Op: "lock", Path: path, Err: err}
		}
		return lockHandle{}, false, &os.PathError{
			Op:   "lock",
			Path: path,
			Err:  fmt.Errorf("not a regular file: %w", fs.ErrInvalid),
		}
	}

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		_ = windows.CloseHandle(h)
		return lockHandle{}, false, &os.PathError{Op: "lock", Path: path, Err: err}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = windows.CloseHandle(h)
		return lockHandle{}, false, &os.PathError{
			Op:   "lock",
			Path: path,
			Err:  fmt.Errorf("symlink not allowed: %w", fs.ErrInvalid),
		}
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		_ = windows.CloseHandle(h)
		return lockHandle{}, false, &os.PathError{
			Op:   "lock",
			Path: path,
			Err:  fmt.Errorf("not a regular file: %w", fs.ErrInvalid),
		}
	}

	var ol windows.Overlapped
	const lockFlags = windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY
	if err := windows.LockFileEx(h, lockFlags, 0, 1, 0, &ol); err != nil {
		_ = windows.CloseHandle(h)
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return lockHandle{}, false, &os.PathError{Op: "lock", Path: path, Err: ErrLocked}
		}
		return lockHandle{}, false, &os.PathError{Op: "lock", Path: path, Err: err}
	}

	return lockHandle{handle: h}, false, nil
}

// unlock releases the LockFileEx byte-range lock and closes the handle without
// deleting the lockfile.
func (h *lockHandle) unlock(path string) error {
	if h.handle == 0 || h.handle == windows.InvalidHandle {
		return nil
	}
	handle := h.handle
	h.handle = 0

	var ol windows.Overlapped
	unlockErr := windows.UnlockFileEx(handle, 0, 1, 0, &ol)
	closeErr := windows.CloseHandle(handle)
	if err := errors.Join(unlockErr, closeErr); err != nil {
		return &os.PathError{Op: "unlock", Path: path, Err: err}
	}
	return nil
}

// classifyCreateError maps CreateFile failures on symlinks and other
// non-regular entries to fs.ErrInvalid so callers get consistent classification
// even when write-opening a reparse point fails before handle inspection.
func classifyCreateError(path string, err error) error {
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
