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

package dedup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

type fileID struct {
	dev uint64
	ino uint64
}

func fileIDForPath(_ string, info fs.FileInfo) (fileID, bool) {
	if info == nil {
		return fileID{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil || st.Ino == 0 {
		return fileID{}, false
	}
	return fileID{
		dev: uint64(st.Dev),
		ino: uint64(st.Ino),
	}, true
}

// openRegularNoFollow opens path read-only without following symlinks and
// without blocking on FIFOs, then confirms via fstat that the opened
// descriptor refers to a regular file.
func openRegularNoFollow(path string) (*os.File, int64, error) {
	const flags = unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
	var (
		fd  int
		err error
	)
	for {
		fd, err = unix.Open(path, flags, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		break
	}
	if err != nil {
		return nil, 0, classifyUnixOpenError(path, err)
	}

	var st unix.Stat_t
	for {
		err = unix.Fstat(fd, &st)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		break
	}
	if err != nil {
		_ = unix.Close(fd)
		return nil, 0, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, 0, &os.PathError{
			Op:   "open",
			Path: path,
			Err:  fmt.Errorf("not a regular file: %w", fs.ErrInvalid),
		}
	}

	return os.NewFile(uintptr(fd), path), st.Size, nil
}

func classifyUnixOpenError(path string, err error) error {
	if errors.Is(err, unix.ELOOP) {
		return &os.PathError{
			Op:   "open",
			Path: path,
			Err:  fmt.Errorf("symlink not allowed: %w", fs.ErrInvalid),
		}
	}
	if errors.Is(err, unix.EISDIR) {
		return &os.PathError{
			Op:   "open",
			Path: path,
			Err:  fmt.Errorf("not a regular file: %w", fs.ErrInvalid),
		}
	}
	// Some BSDs return EMLINK or EFTYPE rather than ELOOP for O_NOFOLLOW on a
	// symlink; classify those consistently with fs.ErrInvalid as well.
	if info, lerr := os.Lstat(path); lerr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return &os.PathError{
				Op:   "open",
				Path: path,
				Err:  fmt.Errorf("symlink not allowed: %w", fs.ErrInvalid),
			}
		}
		if !info.Mode().IsRegular() {
			return &os.PathError{
				Op:   "open",
				Path: path,
				Err:  fmt.Errorf("not a regular file: %w", fs.ErrInvalid),
			}
		}
	}
	return &os.PathError{Op: "open", Path: path, Err: err}
}
