// Copyright © 2024 The FileFlow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build darwin

package fileflow

import (
	"os"

	"golang.org/x/sys/unix"
)

// noCache asks the kernel to read f past the page cache, so a proof, copy or
// read-back is not answered from pages an earlier read cached. Another computer
// can rewrite a file while this one still holds the old pages, and the modified
// time does not show it when the old time is put back or the rewrite lands
// within one clock tick. Best effort: the kernel may still return pages it
// already holds.
func noCache(f *os.File) {
	_, _ = unix.FcntlInt(f.Fd(), unix.F_NOCACHE, 1)
}
