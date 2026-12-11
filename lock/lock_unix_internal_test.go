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
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStaleInodeRetryInTryAcquireAndAcquire(t *testing.T) {
	t.Run("TryAcquire recovers from transient external unlink", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "stale-try.lock")
		attempts := 0
		testHookAfterFlock = func() {
			attempts++
			if attempts == 1 {
				_ = os.Remove(path)
			}
		}
		t.Cleanup(func() { testHookAfterFlock = nil })

		l, err := TryAcquire(path)
		if err != nil {
			t.Fatalf("TryAcquire after transient unlink: %v", err)
		}
		defer func() { _ = l.Unlock() }()
		if attempts != 2 {
			t.Fatalf("attempts = %d; want 2", attempts)
		}
	})

	t.Run("TryAcquire bounds retries on persistent external unlink", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "stale-loop.lock")
		attempts := 0
		testHookAfterFlock = func() {
			attempts++
			_ = os.Remove(path)
		}
		t.Cleanup(func() { testHookAfterFlock = nil })

		_, err := TryAcquire(path)
		if !errors.Is(err, errStaleLock) {
			t.Fatalf("TryAcquire = %v; want errStaleLock", err)
		}
		if attempts != maxTryStaleRetries {
			t.Fatalf("attempts = %d; want %d", attempts, maxTryStaleRetries)
		}
	})

	t.Run("Acquire recovers from repeated external unlinks", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "stale-acquire.lock")
		attempts := 0
		testHookAfterFlock = func() {
			attempts++
			if attempts <= 2 {
				_ = os.Remove(path)
			}
		}
		t.Cleanup(func() { testHookAfterFlock = nil })

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		l, err := Acquire(ctx, path, WithBackoff(time.Millisecond, 5*time.Millisecond))
		if err != nil {
			t.Fatalf("Acquire after external unlinks: %v", err)
		}
		defer func() { _ = l.Unlock() }()
		if attempts != 3 {
			t.Fatalf("attempts = %d; want 3", attempts)
		}
	})
}
