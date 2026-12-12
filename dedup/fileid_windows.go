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

package dedup

import (
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

type fileID struct {
	vol   uint32
	idxHi uint32
	idxLo uint32
}

func fileIDForPath(path string, _ fs.FileInfo) (fileID, bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fileID{}, false
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	h, err := windows.CreateFile(p, 0, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return fileID{}, false
	}
	defer func() { _ = windows.CloseHandle(h) }()

	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return fileID{}, false
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		return fileID{}, false
	}
	if info.VolumeSerialNumber == 0 && info.FileIndexHigh == 0 && info.FileIndexLow == 0 {
		return fileID{}, false
	}
	return fileID{
		vol:   info.VolumeSerialNumber,
		idxHi: info.FileIndexHigh,
		idxLo: info.FileIndexLow,
	}, true
}

// openRegularNoFollow opens path read-only without following reparse points
// (symlinks/junctions) and verifies that the handle refers to a regular disk file.
func openRegularNoFollow(path string) (*os.File, int64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, 0, &os.PathError{Op: "open", Path: path, Err: err}
	}
	const (
		access = windows.GENERIC_READ
		share  = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
		flags  = windows.FILE_FLAG_OPEN_REPARSE_POINT | windows.FILE_FLAG_SEQUENTIAL_SCAN
	)
	h, err := windows.CreateFile(p, access, share, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return nil, 0, &os.PathError{Op: "open", Path: path, Err: err}
	}

	if ft, err := windows.GetFileType(h); err != nil || ft != windows.FILE_TYPE_DISK {
		_ = windows.CloseHandle(h)
		if err != nil {
			return nil, 0, &os.PathError{Op: "open", Path: path, Err: err}
		}
		return nil, 0, &os.PathError{
			Op:   "open",
			Path: path,
			Err:  fmt.Errorf("not a regular file: %w", fs.ErrInvalid),
		}
	}

	var byHandle windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &byHandle); err != nil {
		_ = windows.CloseHandle(h)
		return nil, 0, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if byHandle.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = windows.CloseHandle(h)
		return nil, 0, &os.PathError{
			Op:   "open",
			Path: path,
			Err:  fmt.Errorf("symlink not allowed: %w", fs.ErrInvalid),
		}
	}
	if byHandle.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		_ = windows.CloseHandle(h)
		return nil, 0, &os.PathError{
			Op:   "open",
			Path: path,
			Err:  fmt.Errorf("not a regular file: %w", fs.ErrInvalid),
		}
	}

	size := int64(byHandle.FileSizeHigh)<<32 | int64(byHandle.FileSizeLow)
	return os.NewFile(uintptr(h), path), size, nil
}
