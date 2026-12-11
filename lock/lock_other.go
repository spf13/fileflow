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

package lock

import (
	"errors"
	"io/fs"
	"os"
)

type lockHandle struct{}

func tryAcquirePlatform(path string, _ fs.FileMode) (lockHandle, bool, error) {
	return lockHandle{}, false, &os.PathError{Op: "lock", Path: path, Err: errors.ErrUnsupported}
}

func (h *lockHandle) unlock(string) error { return nil }
