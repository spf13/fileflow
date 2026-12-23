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

//go:build unix

package fileflow

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestRemoveVerifiedRefusesFIFOSource puts a named pipe at the source path in
// the moment between the proof and the delete. Opening a pipe for reading waits
// for a writer, so the last check must refuse the entry as not a regular file
// before it opens anything.
func TestRemoveVerifiedRefusesFIFOSource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source")
	dst := filepath.Join(dir, "copy")
	data := []byte("only copy")
	for _, path := range []string{src, dst} {
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	oldHook := testHookBeforeVerifiedRemove
	t.Cleanup(func() { testHookBeforeVerifiedRemove = oldHook })
	var hookErr error
	testHookBeforeVerifiedRemove = func() {
		pipe := filepath.Join(dir, "pipe")
		if hookErr = unix.Mkfifo(pipe, 0o600); hookErr != nil {
			return
		}
		hookErr = os.Rename(pipe, src)
	}

	done := make(chan error, 1)
	go func() { done <- RemoveVerified(src, dst) }()
	select {
	case err := <-done:
		if hookErr != nil {
			t.Fatalf("putting the pipe at the source: %v", hookErr)
		}
		if !errors.Is(err, ErrContentMismatch) {
			t.Fatalf("RemoveVerified() error = %v; want %v", err, ErrContentMismatch)
		}
		if _, err := os.Lstat(src); err != nil {
			t.Fatalf("the pipe at the source was removed: %v", err)
		}
		assertContents(t, dst, data)
	case <-time.After(5 * time.Second):
		t.Fatal("RemoveVerified waited on a named pipe instead of refusing it")
	}
}
