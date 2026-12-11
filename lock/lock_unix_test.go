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

package lock_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/spf13/fileflow/lock"
)

func statInode(t *testing.T, path string) (dev uint64, ino uint64) {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		t.Fatalf("Lstat(%q): %v", path, err)
	}
	return uint64(st.Dev), st.Ino
}

func TestLockfileInodePreservedAcrossCycles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stable.lock")

	first, err := lock.TryAcquire(path)
	if err != nil {
		t.Fatalf("initial TryAcquire: %v", err)
	}
	wantDev, wantIno := statInode(t, path)
	if err := first.Unlock(); err != nil {
		t.Fatalf("initial Unlock: %v", err)
	}

	// Verify inode remains untouched immediately after Unlock.
	gotDev, gotIno := statInode(t, path)
	if gotDev != wantDev || gotIno != wantIno {
		t.Fatalf("after Unlock inode = (%d, %d); want (%d, %d)", gotDev, gotIno, wantDev, wantIno)
	}

	// Repeat acquire/unlock cycles and verify the exact same inode is locked every time.
	for i := range 10 {
		l, err := lock.Acquire(context.Background(), path)
		if err != nil {
			t.Fatalf("cycle %d Acquire: %v", i, err)
		}
		gotDev, gotIno = statInode(t, path)
		if gotDev != wantDev || gotIno != wantIno {
			_ = l.Unlock()
			t.Fatalf("cycle %d inode = (%d, %d); want (%d, %d)", i, gotDev, gotIno, wantDev, wantIno)
		}
		if err := l.Unlock(); err != nil {
			t.Fatalf("cycle %d Unlock: %v", i, err)
		}
		gotDev, gotIno = statInode(t, path)
		if gotDev != wantDev || gotIno != wantIno {
			t.Fatalf("cycle %d post-unlock inode = (%d, %d); want (%d, %d)", i, gotDev, gotIno, wantDev, wantIno)
		}
	}
}

func TestRejectsFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe.lock")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := lock.TryAcquire(fifo)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, fs.ErrInvalid) {
			t.Fatalf("TryAcquire(FIFO) = %v; want fs.ErrInvalid", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TryAcquire(FIFO) blocked instead of rejecting immediately")
	}
}

func TestExternalUnlinkReacquiresLiveInode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "external-unlink.lock")

	first, err := lock.TryAcquire(path)
	if err != nil {
		t.Fatalf("first TryAcquire: %v", err)
	}
	defer func() { _ = first.Unlock() }()
	oldDev, oldIno := statInode(t, path)

	// Simulate an external tool removing the lockfile while first holds the
	// old inode. A fresh acquisition must lock the newly created live inode
	// and exclude any third contender on that live path.
	if err := os.Remove(path); err != nil {
		t.Fatalf("external remove: %v", err)
	}

	second, err := lock.Acquire(context.Background(), path)
	if err != nil {
		t.Fatalf("second Acquire after external unlink: %v", err)
	}
	defer func() { _ = second.Unlock() }()

	newDev, newIno := statInode(t, path)
	if newDev == oldDev && newIno == oldIno {
		t.Logf("filesystem reused inode (%d, %d); continuing exclusion check", newDev, newIno)
	}

	if _, err := lock.TryAcquire(path); !errors.Is(err, lock.ErrLocked) {
		t.Fatalf("third TryAcquire while second holds live inode = %v; want ErrLocked", err)
	}
}
