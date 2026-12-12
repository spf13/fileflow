//go:build !unix && !windows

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
)

type fileID struct{}

func fileIDForPath(_ string, _ fs.FileInfo) (fileID, bool) {
	return fileID{}, false
}

func openRegularNoFollow(path string) (*os.File, int64, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, 0, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, 0, &os.PathError{
			Op:   "open",
			Path: path,
			Err:  fmt.Errorf("not a regular file: %w", fs.ErrInvalid),
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	finfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		_ = f.Close()
		return nil, 0, &os.PathError{
			Op:   "open",
			Path: path,
			Err:  fmt.Errorf("file changed while opening: %w", fs.ErrInvalid),
		}
	}
	return f, finfo.Size(), nil
}
