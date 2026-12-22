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

package fileflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// CopyExclusive copies src to exactly dst, for disks without a safe rename. It
// never replaces an existing file, and never deletes dst.
//
// If dst exists, nothing is written to it and the error matches fs.ErrExist,
// except on Windows when dst is a directory. After any other error dst may be
// missing, partial, or another program's file: check it before removing it.
//
// On success the copy and its folder are synced, and dst was read back and
// matched the SHA-256 of what was read from src. The read bypasses the cache on
// macOS only. Permissions are copied; times are copied where the disk allows,
// unless NoPreserveTimes is set. [Copy] says what else a copy does not carry.
// DirMode, NoCreateDirs, NoPreserveTimes and Progress apply; other Flow
// settings do not.
//
// To move a file, call CopyExclusive and then RemoveVerified. RemoveVerified
// does not sync, so if the program stopped before CopyExclusive returned, sync
// the copy and its folder first.
func (f *Flow) CopyExclusive(ctx context.Context, src, dst string) (Digest, error) {
	// sum is the zero Digest returned with every error below. The computed
	// digest reaches it only on the success path, after dst is saved.
	var sum Digest
	if err := ctx.Err(); err != nil {
		return sum, &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}
	if err := f.validateRegularFile(src, dst); err != nil {
		return sum, err
	}

	sourceFile, err := os.Open(src)
	if err != nil {
		return sum, &ErrFailedMovingFile{Err: fmt.Errorf("opening source file: %w", err), Src: src, Dst: dst}
	}
	defer func() { _ = sourceFile.Close() }() // read-only; nothing to flush

	// Stat the open source before copying so the captured access time is the
	// pre-copy value, not one bumped by reading the file.
	sourceInfo, err := sourceFile.Stat()
	if err != nil {
		return sum, &ErrFailedMovingFile{Err: fmt.Errorf("getting source file info: %w", err), Src: src, Dst: dst}
	}

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil && errors.Is(err, fs.ErrNotExist) && !f.NoCreateDirs && !taken(filepath.Dir(dst)) {
		// The parent is missing: create it and retry once, as Copy does. A
		// dangling symlink at the parent is taken, so it fails with the
		// create error instead of a misleading directory-creation error.
		if testHookExclusiveBeforeMakeDir != nil {
			testHookExclusiveBeforeMakeDir(dst)
		}
		// A parent that appears or vanishes concurrently decides nothing: only
		// the create below can report a taken destination name. Its fs.ErrExist
		// is the one case where nothing was written; swallowing a directory
		// error here and retrying keeps that true even if another program put a
		// dangling symlink or a file at the parent in this gap.
		if mkErr := f.makeDir(filepath.Dir(dst)); mkErr != nil &&
			!errors.Is(mkErr, fs.ErrExist) && !errors.Is(mkErr, fs.ErrNotExist) {
			return sum, &ErrFailedMovingFile{Err: mkErr, Src: src, Dst: dst}
		}
		out, err = os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	}
	if err != nil {
		// Only this create decides the error. fs.ErrExist means the
		// destination name is taken and nothing was written to it; any other
		// create error may have left an empty file.
		return sum, &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}
	// From here dst exists and is never removed, on any path.

	h := sha256.New()
	if _, err := copyChunked(ctx, out, io.TeeReader(sourceFile, h), sourceInfo.Size(), f.Progress); err != nil {
		_ = out.Close()
		return sum, &ErrFailedMovingFile{Err: fmt.Errorf("copying file content: %w", err), Src: src, Dst: dst}
	}
	if err := ctx.Err(); err != nil {
		_ = out.Close()
		return sum, &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}

	if err := out.Sync(); err != nil {
		_ = out.Close()
		return sum, &ErrFailedMovingFile{Err: fmt.Errorf("syncing destination file: %w", err), Src: src, Dst: dst}
	}
	// The digest is kept in want until the last return: a failed read-back or a
	// failed sync below must not publish it.
	var want Digest
	h.Sum(want[:0])

	// Read back before setting the source's mode: that mode may deny the owner
	// read, where an ACL or a group let the caller read the source.
	if testHookExclusiveBeforeVerify != nil {
		testHookExclusiveBeforeVerify(dst)
	}
	if err := verifyExclusive(ctx, dst, sourceInfo.Size(), want); err != nil {
		_ = out.Close()
		return sum, &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}

	// A source that changed size or modified time after it was read means the
	// copy is no longer known to be its content.
	after, err := os.Stat(src)
	if err != nil {
		_ = out.Close()
		return sum, &ErrFailedMovingFile{Err: fmt.Errorf("reading the source after the copy: %w", err), Src: src, Dst: dst}
	}
	if after.Size() != sourceInfo.Size() || !after.ModTime().Equal(sourceInfo.ModTime()) {
		_ = out.Close()
		return sum, &ErrFailedMovingFile{Err: fmt.Errorf("source changed during the copy: size %d then %d, modified %v then %v",
			sourceInfo.Size(), after.Size(), sourceInfo.ModTime(), after.ModTime()), Src: src, Dst: dst}
	}

	if err := out.Chmod(sourceInfo.Mode()); err != nil {
		_ = out.Close()
		return sum, &ErrFailedMovingFile{Err: fmt.Errorf("setting destination file mode: %w", err), Src: src, Dst: dst}
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return sum, &ErrFailedMovingFile{Err: fmt.Errorf("syncing destination file mode: %w", err), Src: src, Dst: dst}
	}
	if err := out.Close(); err != nil {
		return sum, &ErrFailedMovingFile{Err: fmt.Errorf("closing destination file: %w", err), Src: src, Dst: dst}
	}
	// Set times after Close, which can update mtime on some platforms, as
	// copyToTemp does. If another program replaced dst in this moment, its file
	// gets our times and nothing else.
	if !f.NoPreserveTimes {
		_ = os.Chtimes(dst, atime(sourceInfo), sourceInfo.ModTime())
	}
	if err := syncDir(filepath.Dir(dst)); err != nil {
		return sum, &ErrFailedMovingFile{Err: fmt.Errorf("syncing destination directory: %w", err), Src: src, Dst: dst}
	}
	sum = want
	return sum, nil
}

// verifyExclusive reads dst back by path, past the page cache where the system
// allows, and compares its size and digest with what was read from src.
func verifyExclusive(ctx context.Context, path string, size int64, want Digest) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("opening the copy for verification: %w", err)
	}
	defer func() { _ = file.Close() }()

	// Best-effort: a system without the control simply reads through its
	// cache, which the docs state.
	_ = noCache(file)

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("reading the copy's size: %w", err)
	}
	if info.Size() != size {
		return fmt.Errorf("%w: destination is %d bytes, want %d", ErrDigestMismatch, info.Size(), size)
	}
	h := sha256.New()
	reader := io.Reader(file)
	if testHookExclusiveReadBack != nil {
		reader = testHookExclusiveReadBack(reader)
	}
	if _, err := copyChunked(ctx, h, reader, size, nil); err != nil {
		return fmt.Errorf("reading the copy back: %w", err)
	}
	if !bytes.Equal(h.Sum(nil), want[:]) {
		return ErrDigestMismatch
	}
	return nil
}
