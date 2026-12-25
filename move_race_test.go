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

package fileflow

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// raceData is the identical content two racing calls move between themselves.
func raceData(size int) []byte {
	return bytes.Repeat([]byte("made-up!"), size/8)
}

// gone reports whether path names nothing.
func gone(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist)
}

// oppositeRounds runs op(a, b) and op(b, a) at once on two identical files,
// rounds times, and counts the rounds that left no copy at all and the rounds
// where both calls reported success.
func oppositeRounds(t *testing.T, size, rounds int, late time.Duration, op func(src, dst string) error) (bothGone, bothOK int) {
	t.Helper()
	dir := t.TempDir()
	data := raceData(size)
	a, b := filepath.Join(dir, "a.bin"), filepath.Join(dir, "b.bin")
	for range rounds {
		writeFixture(t, a, data)
		writeFixture(t, b, data)
		var wg sync.WaitGroup
		var errs [2]error
		start := make(chan struct{})
		wg.Add(2)
		go func() { defer wg.Done(); <-start; errs[0] = op(a, b) }()
		go func() { defer wg.Done(); <-start; time.Sleep(late); errs[1] = op(b, a) }()
		close(start)
		wg.Wait()
		if gone(a) && gone(b) {
			bothGone++
			if errs[0] == nil && errs[1] == nil {
				bothOK++
			}
		}
	}
	return bothGone, bothOK
}

// TestMoveOpposite moves two identical files into each other at once. At most
// one call may delete its source, and only when the other copy is still there.
func TestMoveOpposite(t *testing.T) {
	bothGone, bothOK := oppositeRounds(t, 8<<20, 50, 0, func(src, dst string) error {
		_, err := Move(src, dst)
		return err
	})
	if bothGone > 0 {
		t.Fatalf("both copies gone in %d of 50 rounds; both calls returned nil in %d", bothGone, bothOK)
	}
}

// TestMoveOppositeLate starts the second move 5 ms after the first, so both
// comparisons overlap a larger file for longer.
func TestMoveOppositeLate(t *testing.T) {
	bothGone, bothOK := oppositeRounds(t, 64<<20, 10, 5*time.Millisecond, func(src, dst string) error {
		_, err := Move(src, dst)
		return err
	})
	if bothGone > 0 {
		t.Fatalf("both copies gone in %d of 10 rounds; both calls returned nil in %d", bothGone, bothOK)
	}
}

// hookCtx runs do on the at-th Err call, which fileflow makes between reads.
type hookCtx struct {
	context.Context
	done chan struct{}
	n    int
	at   int
	do   func()
}

func (c *hookCtx) Done() <-chan struct{} { return c.done }
func (c *hookCtx) Err() error {
	c.n++
	if c.n == c.at {
		c.do()
	}
	return nil
}

// TestMoveDstDeletedDuringCompare deletes the identical destination while the
// comparison is still reading it: the source holds the only remaining copy.
func TestMoveDstDeletedDuringCompare(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
	data := raceData(256 << 20)
	writeFixture(t, src, data)
	writeFixture(t, dst, data)
	var removeErr error
	ctx := &hookCtx{Context: context.Background(), done: make(chan struct{}), at: 100, do: func() { removeErr = os.Remove(dst) }}
	path, err := MoveContext(ctx, src, dst)
	t.Logf("path=%q err=%v srcGone=%v dstGone=%v", path, err, gone(src), gone(dst))
	if removeErr != nil || !gone(dst) {
		t.Skipf("the destination cannot be unlinked while open here: %v", removeErr)
	}
	if err == nil && gone(src) && gone(dst) {
		t.Fatal("Move reported success and no copy is left")
	}
	if err != nil {
		if path != "" {
			t.Fatalf("MoveContext returned path %q with an error; the file is still at the source", path)
		}
		if !errors.Is(err, ErrContentMismatch) {
			t.Fatalf("MoveContext error = %v; want ErrContentMismatch", err)
		}
		if gone(src) {
			t.Fatal("the source was deleted although the destination changed")
		}
	}
}

// holdRemoval blocks the removal of src inside the first call, which holds that
// call's removal claim, and returns the channel that releases it.
func holdRemoval(t *testing.T, src string) (entered, release chan struct{}) {
	t.Helper()
	entered = make(chan struct{})
	release = make(chan struct{})
	var once sync.Once
	previous := testHookBeforeRemove
	testHookBeforeRemove = func(path string) {
		if path != src {
			return
		}
		once.Do(func() { close(entered) })
		<-release
	}
	t.Cleanup(func() { testHookBeforeRemove = previous })
	return entered, release
}

// TestMoveOppositeWaitsForRemoval starts the opposite move while the first call
// holds its removal: it must wait, then keep its source, because the first call
// deleted the other copy.
func TestMoveOppositeWaitsForRemoval(t *testing.T) {
	dir := t.TempDir()
	data := raceData(8 << 10)
	a, b := filepath.Join(dir, "a.bin"), filepath.Join(dir, "b.bin")
	writeFixture(t, a, data)
	writeFixture(t, b, data)

	entered, release := holdRemoval(t, a)
	first := make(chan error, 1)
	go func() {
		_, err := Move(a, b)
		first <- err
	}()
	<-entered

	second := make(chan struct {
		r   Result
		err error
	}, 1)
	go func() {
		var f Flow
		r, err := f.MoveResult(context.Background(), b, a)
		second <- struct {
			r   Result
			err error
		}{r, err}
	}()
	select {
	case got := <-second:
		t.Fatalf("the opposite move finished while the first held its removal: %+v", got)
	case <-time.After(2 * time.Second):
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("Move(a, b) = %v; want nil", err)
	}
	got := <-second
	var moveErr *ErrFailedMovingFile
	if !errors.As(got.err, &moveErr) || !errors.Is(got.err, ErrContentMismatch) {
		t.Fatalf("the opposite move = %v; want *ErrFailedMovingFile wrapping ErrContentMismatch", got.err)
	}
	if got.r.Path != "" {
		t.Fatalf("the opposite move reported path %q; the source was kept", got.r.Path)
	}
	if !gone(a) {
		t.Fatal("the first move did not delete its source")
	}
	if assert := readFixture(t, b); !bytes.Equal(assert, data) {
		t.Fatal("the surviving copy lost bytes")
	}
}

// TestMoveContextCancelWhileWaiting releases a waiting MoveContext when its
// context ends: it holds no claim and leaves both files alone.
func TestMoveContextCancelWhileWaiting(t *testing.T) {
	dir := t.TempDir()
	data := raceData(8 << 10)
	a, b := filepath.Join(dir, "a.bin"), filepath.Join(dir, "b.bin")
	writeFixture(t, a, data)
	writeFixture(t, b, data)

	entered, release := holdRemoval(t, a)
	first := make(chan error, 1)
	go func() {
		_, err := Move(a, b)
		first <- err
	}()
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	path, err := MoveContext(ctx, b, a)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting MoveContext = %v; want context.DeadlineExceeded", err)
	}
	if path != "" {
		t.Fatalf("waiting MoveContext reported path %q with an error", path)
	}
	if got := readFixture(t, b); !bytes.Equal(got, data) {
		t.Fatal("the waiting move changed its source")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("Move(a, b) = %v; want nil", err)
	}
}

// TestMoveUnrelatedNotBlocked moves unrelated files while a removal is held:
// the claim covers only its own files.
func TestMoveUnrelatedNotBlocked(t *testing.T) {
	dir := t.TempDir()
	data := raceData(8 << 10)
	a, b := filepath.Join(dir, "a.bin"), filepath.Join(dir, "b.bin")
	c, d := filepath.Join(dir, "c.bin"), filepath.Join(dir, "d.bin")
	writeFixture(t, a, data)
	writeFixture(t, b, data)
	writeFixture(t, c, data)
	// d holds the same bytes, so the unrelated move deduplicates and claims
	// {c, d}: without that claim the test would pass on a guard that
	// serializes every removal.
	writeFixture(t, d, data)

	entered, release := holdRemoval(t, a)
	first := make(chan error, 1)
	go func() {
		_, err := Move(a, b)
		first <- err
	}()
	<-entered

	unrelated := make(chan error, 1)
	go func() {
		_, err := Move(c, d)
		unrelated <- err
	}()
	select {
	case err := <-unrelated:
		if err != nil {
			t.Fatalf("unrelated Move = %v; want nil", err)
		}
		if !gone(c) {
			t.Fatal("the unrelated move did not delete its source")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("an unrelated move waited on a held removal")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("Move(a, b) = %v; want nil", err)
	}
}

// TestMoveRing moves three identical files into each other in a cycle. The
// claims are taken one at a time, so nothing deadlocks and one copy survives.
func TestMoveRing(t *testing.T) {
	dir := t.TempDir()
	data := raceData(8 << 10)
	a, b, c := filepath.Join(dir, "a.bin"), filepath.Join(dir, "b.bin"), filepath.Join(dir, "c.bin")
	writeFixture(t, a, data)
	writeFixture(t, b, data)
	writeFixture(t, c, data)

	pairs := [][2]string{{a, b}, {b, c}, {c, a}}
	errs := make([]error, len(pairs))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, pair := range pairs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = Move(pair[0], pair[1])
		}()
	}
	close(start)
	wg.Wait()

	survivors := 0
	for _, path := range []string{a, b, c} {
		if got, err := os.ReadFile(path); err == nil {
			if !bytes.Equal(got, data) {
				t.Fatalf("%s lost bytes", path)
			}
			survivors++
		}
	}
	if survivors == 0 {
		t.Fatalf("the ring left no copy; errors were %v", errs)
	}
}

// TestMoveByCopyDedupDstDeletedDuringCompare deletes an identical destination
// while the copy path compares it: the source is the only copy left, so the
// move must report no path and keep it.
func TestMoveByCopyDedupDstDeletedDuringCompare(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
	data := raceData(256 << 20)
	writeFixture(t, src, data)
	writeFixture(t, dst, data)
	var removeErr error
	ctx := &hookCtx{Context: context.Background(), done: make(chan struct{}), at: 100, do: func() { removeErr = os.Remove(dst) }}
	var f Flow
	r, err := f.moveByCopy(ctx, src, dst)
	if removeErr != nil || !gone(dst) {
		t.Skipf("the destination cannot be unlinked while open here: %v", removeErr)
	}
	if err == nil {
		t.Fatal("moveByCopy reported success after the destination was deleted")
	}
	if r.Path != "" {
		t.Fatalf("moveByCopy reported path %q with an error; the file is still at the source", r.Path)
	}
	if !errors.Is(err, ErrContentMismatch) {
		t.Fatalf("moveByCopy error = %v; want ErrContentMismatch", err)
	}
	if gone(src) {
		t.Fatal("the source was deleted although the destination changed")
	}
}

// TestMoveByCopyRetryDedupKeepsCopy covers a destination name taken by an
// identical file while the copy is staged: the retry deduplicates, and the
// call's own claim must not deadlock its dedup delete.
func TestMoveByCopyRetryDedupKeepsCopy(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
	data := raceData(1 << 10)
	writeFixture(t, src, data)
	previous := testHookAfterStaging
	testHookAfterStaging = func(srcPath, _ string) {
		if srcPath != src {
			return
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Errorf("taking the destination name: %v", err)
		}
	}
	t.Cleanup(func() { testHookAfterStaging = previous })

	type outcome struct {
		r   Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		var f Flow
		r, err := f.moveByCopy(context.Background(), src, dst)
		done <- outcome{r, err}
	}()
	select {
	case got := <-done:
		if got.err != nil || got.r.Path != dst {
			t.Fatalf("moveByCopy = %q, %v; want %q, nil", got.r.Path, got.err, dst)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("moveByCopy waited on its own removal claim")
	}
	if !gone(src) {
		t.Fatal("the source was not deleted after the destination was proven")
	}
	if got := readFixture(t, dst); !bytes.Equal(got, data) {
		t.Fatal("the surviving copy lost bytes")
	}
}

// TestMoveByCopyPublishClaim holds a cross-filesystem move's source removal
// after its copy is published, and starts the opposite move: the publish-window
// claim must keep it waiting, so the published copy survives.
func TestMoveByCopyPublishClaim(t *testing.T) {
	dir := t.TempDir()
	data := raceData(8 << 10)
	src, dst := filepath.Join(dir, "src.bin"), filepath.Join(dir, "dst.bin")
	writeFixture(t, src, data)

	entered, release := holdRemoval(t, src)
	copied := make(chan error, 1)
	go func() {
		var f Flow
		_, err := f.moveByCopy(context.Background(), src, dst)
		copied <- err
	}()
	<-entered

	type outcome struct {
		r   Result
		err error
	}
	second := make(chan outcome, 1)
	go func() {
		var f Flow
		r, err := f.MoveResult(context.Background(), dst, src)
		second <- outcome{r, err}
	}()
	select {
	case got := <-second:
		t.Fatalf("the opposite move finished while the copy held its removal: %+v", got)
	case <-time.After(2 * time.Second):
	}
	close(release)
	if err := <-copied; err != nil {
		t.Fatalf("moveByCopy = %v; want nil", err)
	}
	got := <-second
	var moveErr *ErrFailedMovingFile
	if !errors.As(got.err, &moveErr) || !errors.Is(got.err, ErrContentMismatch) {
		t.Fatalf("the opposite move = %v; want *ErrFailedMovingFile wrapping ErrContentMismatch", got.err)
	}
	if got.r.Path != "" {
		t.Fatalf("the opposite move reported path %q; its source was kept", got.r.Path)
	}
	if got := readFixture(t, dst); !bytes.Equal(got, data) {
		t.Fatal("the published copy lost bytes")
	}
	if !gone(src) {
		t.Fatal("the copy did not delete its source")
	}
}
