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

// Package fileflow safely moves, copies, and renames files, including
// across filesystems. Move, Copy, and Rename never overwrite a non-identical
// file: renames use no-replace primitives, copies land atomically via a
// temporary file, and naming conflicts are resolved by configurable strategies
// (see Flow and the FindAvailableName functions). Destinations identical to
// the source are deduplicated rather than rewritten. Replace is the explicit
// opt-in operation for atomically overwriting an exact destination path;
// ReplaceBytes and ReplaceFunc do the same for content you already hold.
// RemoveVerified deletes an original only after comparing it with its copies;
// the deleteguard package fails a test on delete calls outside an allowlist.
//
// The lock package provides cross-process advisory file locking.
// Unlike the standard library, FileFlow creates missing destination directories
// by default; set Flow.NoCreateDirs to require existing directories instead.
//
// # Disks without a safe rename
//
// On a filesystem that has neither an atomic no-replace rename nor hard links
// (exFAT, SMB, and the like), Move, Copy, and Rename to a new name fail by
// default with ErrNoReplaceUnsupported; Copy has already written the whole
// temporary file by then. RenameNoReplace is the bare primitive. Use
// RenameReserved to rename there, or Flow.CopyExclusive to copy onto it; see
// their documentation for what a failure leaves behind.
package fileflow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

const (
	// DefaultDirMode is the default permission mode for new directories.
	DefaultDirMode = 0755

	// copyChunkSize is the buffer size of the cancellable, progress-reporting
	// copy loop, and so the granularity of cancellation and Progress calls.
	copyChunkSize = 1 << 20

	// maxIncrementAttempts is the maximum number of candidate names tried
	// when resolving a naming conflict by incrementing a counter.
	maxIncrementAttempts = 100
)

var (
	ErrSameFile           = errors.New("source and destination are the same")
	ErrMaxAttemptsReached = errors.New("maximum increment attempts reached")

	// ErrDigestMismatch reports that a copy did not read back with the source's
	// digest. A copy made with Flow.Verify publishes nothing and leaves the
	// source intact; CopyExclusive returns it too and leaves dst in place.
	ErrDigestMismatch = errors.New("copy verification failed: digest mismatch")

	// ErrNoReplaceUnsupported reports that a rename was refused because the
	// destination's filesystem has neither an atomic no-replace rename nor
	// hard links, so nothing was changed. The underlying link error is
	// wrapped and stays matchable with errors.Is. See "Disks without a safe
	// rename" in the package documentation.
	ErrNoReplaceUnsupported = errors.New("no-replace rename is not supported on this filesystem")

	// ErrRenameUncertain reports that a rename failed after the destination
	// name was, or may have been, created: the rename may or may not have
	// been applied, or a failed request may have left an empty file at the
	// destination. The system error is in the message but is not wrapped,
	// because "exists" or "not found" here does not prove that nothing
	// happened. The caller must look at both paths before removing or
	// retrying anything; see RenameReserved.
	ErrRenameUncertain = errors.New("rename outcome is unknown")
)

// testHookBeforeVerify, when non-nil, is called with the temporary file's
// path once its content is written and before the source mode is applied and
// the file is re-read for verification.
var testHookBeforeVerify func(tmpName string)

// testHookCopySync, when non-nil, replaces the staging file's Sync call in
// copyToTemp. It is set only by tests to exercise sync failures and to observe
// the staging file; it runs after the source mode has been applied.
var testHookCopySync func(*os.File) error

// renamePublish is the no-replace rename publishWithRetry uses. It is a
// variable only so tests can inject a rename outcome on every platform.
var renamePublish = renameNoReplace

// testHookExclusiveBeforeVerify, when non-nil, is called with the finished
// destination of CopyExclusive before it is read back for verification.
var testHookExclusiveBeforeVerify func(dst string)

// testHookExclusiveBeforeMakeDir, when non-nil, is called with the destination
// of CopyExclusive after its first create reported a missing folder and before
// the folder is created. It is a test seam for what appears in that gap.
var testHookExclusiveBeforeMakeDir func(dst string)

// testHookExclusiveReadBack, when non-nil, wraps the reader CopyExclusive
// hashes during the read-back, so a test can observe its read requests.
var testHookExclusiveReadBack func(io.Reader) io.Reader

// testHookAfterStaging, when non-nil, is called with the source path and the
// staging file's path once the copy is staged, before the source is checked
// again. Tests use it to change the source in between.
var testHookAfterStaging func(src, tmpName string)

// testHookBeforeRemove, when non-nil, is called with the source path in the
// removal step, before the final check and the delete. Tests use it to change
// the source in between.
var testHookBeforeRemove func(src string)

// Digest is a SHA-256 content digest.
type Digest [sha256.Size]byte

// String returns d as lowercase hex.
func (d Digest) String() string {
	return hex.EncodeToString(d[:])
}

// Result describes a completed Copy or Move.
type Result struct {
	Path   string // final destination path (may differ from dst after conflict resolution)
	Digest Digest // SHA-256 of the content at Path when Flow.Verify is set; zero otherwise
}

// Flow provides per-instance configuration for file operations.
// The zero value is ready to use. Configure a Flow before first use;
// do not mutate it concurrently with calls to its methods.
// Syncing the destination directory after an atomic publish is best-effort
// for Copy, Move, Rename, and Replace: its errors are ignored, and the
// publish still reports success. ReplaceBytes and ReplaceFunc instead return
// a non-ignorable directory-sync error after the replacement is published.
type Flow struct {
	// FindAvailableName resolves naming conflicts when a destination
	// already exists with different content.
	// Nil means FindAvailableNameInc.
	FindAvailableName func(string) (string, error)

	// DirMode is the permission mode used when creating destination
	// directories. Zero means 0755.
	DirMode fs.FileMode

	// NoCreateDirs, when true, disables automatic creation of missing
	// destination directories: operations fail with the underlying
	// ErrNotExist instead, matching os.Rename semantics. The zero value
	// (false) creates missing directories, which departs from the standard
	// library; see the package documentation.
	NoCreateDirs bool

	// AllowOverwriteFallback, when true, publishes on filesystems that have
	// neither an atomic no-replace rename nor hard links by reserving the
	// destination name with an empty file and renaming over it. This can
	// still overwrite another program's file; see RenameReserved for the
	// window, the empty file, and what a failure means. An empty
	// destination is then never treated as a duplicate, on any disk, so
	// copying the same empty file again adds a numbered empty file each
	// time.
	AllowOverwriteFallback bool

	// NoPreserveTimes, when true, leaves copied files with the times of the
	// copy. When false (the default), copies made by Copy, and by Move and
	// Replace across filesystems, set the destination's modification and
	// access times to the source's. Preservation is best-effort: errors
	// setting times are ignored, and precision is limited by the destination
	// filesystem (FAT: 2 s mtime, date-only atime; exFAT: 10 ms).
	// Same-filesystem renames always keep times because no copy happens.
	NoPreserveTimes bool

	// Progress, when non-nil, is called synchronously from the copying
	// goroutine after each chunk (up to 1 MiB) is written to the temporary
	// file. total is the source size from the pre-copy stat; the last call
	// has done equal to the bytes copied. It is not called when no bytes are
	// copied (same-filesystem rename, identical-destination dedup). It runs
	// on the copy path and must not block for long.
	Progress func(done, total int64)

	// Verify, when true, makes copies verified: Copy, and Move and Replace
	// across filesystems, hash the source with SHA-256 while copying, sync
	// the temporary file, re-read and hash it, and publish only if the
	// digests match. A mismatch returns an error wrapping ErrDigestMismatch,
	// removes the temporary file, and leaves the source intact. CopyResult
	// and MoveResult return the digest. Identical-destination dedup hashes
	// the source during the byte comparison, and a same-filesystem Move
	// hashes the file once after the rename. Rename ignores Verify.
	//
	// The re-read may be served from the page cache, so verification catches
	// short writes and corruption in the copy path, not media faults below
	// the cache. Verify disables the io.Copy kernel fast path.
	Verify bool
}

// findAvailableName resolves the configured naming strategy, defaulting to
// FindAvailableNameInc when none is set.
func (f *Flow) findAvailableName(baseName string) (string, error) {
	if f.FindAvailableName != nil {
		return f.FindAvailableName(baseName)
	}
	return FindAvailableNameInc(baseName)
}

// dirMode resolves the directory permission mode, defaulting to DefaultDirMode
// when unset.
func (f *Flow) dirMode() fs.FileMode {
	if f.DirMode != 0 {
		return f.DirMode
	}
	return DefaultDirMode
}

// splitExt splits name into everything before the extension and the
// extension itself. A leading dot marks a hidden file, not an extension, so
// ".bashrc" has none.
func splitExt(name string) (stem, ext string) {
	ext = filepath.Ext(name)
	if ext == filepath.Base(name) {
		ext = ""
	}
	return name[:len(name)-len(ext)], ext
}

// findAvailable generates candidate names by calling next with incrementing
// counters starting at 1 and returns the first path that nothing occupies.
func findAvailable(baseName string, next func(stem, ext string, i int) string) (string, error) {
	stem, ext := splitExt(baseName)
	for i := 1; i <= maxIncrementAttempts; i++ {
		cand := next(stem, ext, i)
		if !taken(cand) {
			return cand, nil
		}
	}
	return "", ErrMaxAttemptsReached
}

// ensureDir creates the parent directory of dst when NoCreateDirs is false.
func (f *Flow) ensureDir(dst string) error {
	if f.NoCreateDirs {
		return nil
	}
	return f.makeDir(filepath.Dir(dst))
}

// makeDir creates dir and any missing parents, unless NoCreateDirs is set.
func (f *Flow) makeDir(dir string) error {
	if f.NoCreateDirs {
		return nil
	}
	if err := os.MkdirAll(dir, f.dirMode()); err != nil {
		return fmt.Errorf("creating destination directory: %w", err)
	}
	return nil
}

// validateRegularFile checks that src is a regular file via Lstat.
// Symlinks, directories, and other non-regular files return fs.ErrInvalid
// wrapped in *ErrFailedMovingFile, as does a dst that names a directory by
// shape (see isFilePath).
func (f *Flow) validateRegularFile(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}
	if !info.Mode().IsRegular() {
		return &ErrFailedMovingFile{Err: fs.ErrInvalid, Src: src, Dst: dst}
	}
	if !isFilePath(dst) {
		return &ErrFailedMovingFile{Err: fs.ErrInvalid, Src: src, Dst: dst}
	}
	return nil
}

// isFilePath reports whether dst names a file rather than a directory by
// shape: it must not end in a path separator or have a final element of
// "." or "..". Without this check, conflict naming would turn "photos/"
// into "photos/-1", writing into the directory.
func isFilePath(dst string) bool {
	if dst == "" || os.IsPathSeparator(dst[len(dst)-1]) {
		return false
	}
	base := filepath.Base(dst)
	return base != "." && base != ".."
}

// parseContSuffix parses a trailing "-N" suffix from s.
// It returns base (s without suffix), the numeric value, and whether a
// suffix was found. Used by FindAvailableNameCont/Auto without regexp.
func parseContSuffix(s string) (base string, n int, ok bool) {
	dash := -1
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '-' {
			dash = i
			break
		}
		if s[i] < '0' || s[i] > '9' {
			return s, 0, false
		}
	}
	if dash == -1 || dash == len(s)-1 {
		return s, 0, false
	}
	n, err := strconv.Atoi(s[dash+1:])
	if err != nil {
		return s, 0, false
	}
	return s[:dash], n, true
}

// ErrFailedRemovingOriginal reports that the destination is in place but the
// original was kept, because it could not be removed or because it changed. If
// the error matches ErrContentMismatch, File may hold newer content than the
// destination: do not delete it.
type ErrFailedRemovingOriginal struct {
	// Err is the underlying error: the failed remove, or the proof that File
	// changed since it was read.
	Err error
	// File is the path of the original file that was kept.
	File string
}

func (e *ErrFailedRemovingOriginal) Error() string {
	return fmt.Sprintf("failed removing original file %q: %v", e.File, e.Err)
}

func (e *ErrFailedRemovingOriginal) Unwrap() error {
	return e.Err
}

// ErrFailedMovingFile occurs when a file move operation fails
type ErrFailedMovingFile struct {
	// Err is the underlying error from the rename operation.
	Err error
	// Src and Dst are the source and destination paths of the failed move.
	Src, Dst string
}

func (e *ErrFailedMovingFile) Error() string {
	return fmt.Sprintf("failed moving file %q to %q: %v", e.Src, e.Dst, e.Err)
}

func (e *ErrFailedMovingFile) Unwrap() error {
	return e.Err
}

// RenameNoReplace renames src to dst and fails with an error satisfying
// errors.Is(err, fs.ErrExist) if dst exists. It never replaces a file: it
// makes no identical-file check, copies nothing, resolves no name conflict,
// creates no directory, and never removes src because dst holds the same
// bytes. On a filesystem with neither an atomic no-replace rename nor hard
// links it fails with an error satisfying errors.Is(err,
// ErrNoReplaceUnsupported) and changes nothing; use RenameReserved there.
//
// Where the rename works by link and remove, the link can succeed and the
// remove fail: it then returns *ErrFailedRemovingOriginal and the file is there
// under both names. The remove takes the name, not the file that was linked: a
// program that saves src by renaming a new file over it between the link and
// the remove loses that save, and the old content stays at dst. A system with
// an atomic no-replace rename has no such step.
func RenameNoReplace(src, dst string) error {
	return renameNoReplace(src, dst, false)
}

// RenameReserved renames src to dst on a filesystem that has neither an atomic
// no-replace rename nor hard links (exFAT, SMB, and the like), where nothing
// can rename and refuse to replace at once. It creates dst as an empty file
// with O_CREATE|O_EXCL, closes it, and renames src over it. A name taken before
// the reservation is an ordinary fs.ErrExist and changes nothing; the window in
// which another program's file can be lost shrinks to the moment between
// creating the reservation and the rename. That moment is usually short, but on
// a network share it can occasionally last over half a second, and the window
// does not close: a program that renames onto, or writes over, the reserved
// name can still have its file replaced, with no error.
//
// src must be a file on the same disk as dst. A missing source, or a source
// that is a directory, is returned before anything is created, so no empty file
// is left behind; a symlink is renamed as the link itself. A source on another
// disk creates the empty file and then wraps ErrRenameUncertain.
//
// When creating dst fails, only a taken name (fs.ErrExist), a missing folder
// (fs.ErrNotExist), and a denied permission (fs.ErrPermission) are returned as
// they are; every other failure, including a directory at dst on Windows, wraps
// ErrRenameUncertain. It never removes the empty file, on any path, because
// another program may have replaced it and the filesystem cannot show whose file
// it is.
//
// After ErrRenameUncertain a caller looks at both paths: if src is still there
// with its contents, your file is safe; an empty dst is a leftover reservation,
// and a dst with contents is not yours to touch. If src is gone, dst is the
// file, so never delete it; if the disk is offline, touch nothing until both
// paths can be read.
//
// A later Move or Rename with Flow.AllowOverwriteFallback off, the default, can
// take a leftover empty file for a copy of an empty source and remove that
// source.
func RenameReserved(src, dst string) error {
	return renameReserved(src, dst, os.Rename)
}

// reserveName creates the empty destination name and closes it. It is the
// first half of renameReserved, split out so a test can stop a process
// between the two.
func reserveName(dst string) error {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

// renameReserved is RenameReserved with an injectable rename for tests.
func renameReserved(src, dst string, rename func(string, string) error) error {
	// Check the source before the reservation, so a missing source or a
	// directory leaves no empty file behind.
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("renaming %q: %w", src, fs.ErrInvalid)
	}
	if err := reserveName(dst); err != nil {
		// A taken name, a missing folder, or a denied permission is let
		// through as it is; any other failure, including a close after the
		// name was created, may have left the name behind.
		if errors.Is(err, fs.ErrExist) || errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			return err
		}
		return fmt.Errorf("%w: %v", ErrRenameUncertain, err)
	}
	if err := rename(src, dst); err != nil {
		// The rename may have been applied, may not have been, or may have
		// left the empty reservation in place.
		return fmt.Errorf("%w: %v", ErrRenameUncertain, err)
	}
	return nil
}

// sameFile reports whether src and dst refer to the same underlying file,
// even when the paths are spelled differently (e.g. "./a" vs "a", symlinks,
// or case differences on case-insensitive filesystems). It reads device and
// inode numbers, which a network filesystem may derive from names; sameEntry
// adds the path comparison that covers that case.
func sameFile(src, dst string) bool {
	if src == dst {
		return true
	}
	srcName, ok := resolvedName(src)
	if !ok {
		return false
	}
	dstName, ok := resolvedName(dst)
	if !ok {
		return false
	}
	srcInfo, err := os.Stat(srcName)
	if err != nil {
		return false
	}
	dstInfo, err := os.Stat(dstName)
	if err != nil {
		return false
	}
	return sameEntryAt(srcName, dstName, srcInfo, dstInfo)
}

// Move tries to move a file atomically using rename if possible,
// falling back to copy+delete if files are on different filesystems.
//
// Across filesystems, src is checked before the copy is published and again
// before src is deleted. If its identity, size or modification time changed,
// src is kept. Before publishing, dst is untouched and the error is an
// *ErrFailedMovingFile; after publishing, the destination path is returned
// with an *ErrFailedRemovingOriginal. Both match ErrContentMismatch. A write
// after the last check, or a same-size rewrite that leaves the modification
// time unchanged, is not detected.
//
// If dst is a separate file with the same bytes, src is deleted and dst stays
// as it is; src's mode, times and other metadata are lost. If src changed
// after the comparison, it is kept and dst is returned with an
// *ErrFailedRemovingOriginal. If dst changed or vanished, src is kept and the
// path is empty with an *ErrFailedMovingFile matching ErrContentMismatch: the
// copy the delete relied on is gone.
//
// Within one process, opposite calls on one pair (src to dst and dst to src)
// are serialized by this package's removal guard, so at most one of them
// deletes. Two processes, or two mounts of one share, can still both delete in
// a very small window; use the lock package across processes. Where the system
// has no atomic no-replace rename (old kernels, other Unix systems, Linux NFS),
// a program that saves over src while the move runs can lose that save; see
// RenameNoReplace.
//
// A copy carries content, permission mode and, where the filesystem allows,
// modification and access times. Nothing else is copied: extended attributes,
// ACLs, ownership, creation time and alternate data streams are lost when Move
// or Replace crosses filesystems.
func Move(src, dst string) (string, error) {
	var f Flow
	return f.Move(src, dst)
}

// MoveContext is like [Move] but honours ctx; see [Flow.MoveContext].
func MoveContext(ctx context.Context, src, dst string) (string, error) {
	var f Flow
	return f.MoveContext(ctx, src, dst)
}

// Move tries to move a file atomically using rename if possible,
// falling back to copy+delete if files are on different filesystems.
// Conflicts are handled as in Rename. A source that changed during the move is
// kept, as described at [Move].
func (f *Flow) Move(src, dst string) (string, error) {
	return f.MoveContext(context.Background(), src, dst)
}

// MoveContext is like Move but honours ctx. It returns ctx's error, wrapped
// in *ErrFailedMovingFile, if ctx is done before the move starts or while
// comparing against an existing destination; src is left intact. The rename
// itself is not interrupted. Across filesystems the copy is
// cancelled between chunks and its temporary file removed, leaving src
// intact. Once the destination is published, ctx is no longer checked. A source
// that changed during the move is kept, as described at [Move].
func (f *Flow) MoveContext(ctx context.Context, src, dst string) (string, error) {
	r, err := f.MoveResult(ctx, src, dst)
	return r.Path, err
}

// MoveResult is like MoveContext but returns a Result, which carries the
// moved content's digest when f.Verify is set. A same-filesystem move is a
// rename, so with Verify the file is hashed once at its final path after the
// rename; if that read fails, MoveResult returns the final Path together
// with the error. As with *ErrFailedRemovingOriginal, a non-empty Path
// alongside an error means the file is already at Path.
func (f *Flow) MoveResult(ctx context.Context, src, dst string) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}
	if err := f.validateRegularFile(src, dst); err != nil {
		return Result{}, err
	}

	r, renamed, err := f.rename(ctx, src, dst, f.Verify)
	if err != nil {
		if errors.Is(err, ErrRenameUncertain) {
			// The destination name was, or may have been, created: never
			// copy or retry, which could publish under another name or
			// remove the only copy. r is empty here.
			return r, err
		}
		if isCrossDeviceError(err) {
			// If the file is on a different drive, copy it instead
			return f.moveByCopy(ctx, src, dst)
		}
		// A committed destination keeps its path: the rename landed but the
		// original could not be removed (*ErrFailedRemovingOriginal). Every
		// other failure leaves r empty.
		return r, err
	}
	if f.Verify && renamed {
		// The move is committed, so hash regardless of ctx.
		d, herr := hashFile(context.Background(), r.Path)
		if herr != nil {
			return r, fmt.Errorf("hashing moved file %q: %w", r.Path, herr)
		}
		r.Digest = d
	}
	return r, nil
}

// dstEntry describes what occupies a destination path, as seen by Lstat.
// same is set only for a regular file that is the same file as src; a
// symlink is left to the caller, which resolves it only when it matters.
type dstEntry struct {
	exists  bool
	regular bool
	symlink bool
	same    bool
	size    int64
}

// published is what publishWithRetry produced: the Result, the opened source's
// Stat taken before its first byte was read (nil when src itself was renamed),
// an identical destination's Stat, and the removal claim taken just before the
// publish, for a caller that deletes src.
type published struct {
	result  Result
	src     os.FileInfo
	dst     os.FileInfo
	release func()
}

// resolveDst decides where an operation on src may write. srcInfo and dstInfo
// are the Stats of the two opened files when dst held a regular file to
// compare, so a caller that deduplicates and then deletes src can check both
// first.
func (f *Flow) resolveDst(ctx context.Context, src, dst string, verify bool) (path string, identical bool, sum Digest, srcInfo, dstInfo os.FileInfo, err error) {
	if src == dst {
		return "", false, sum, nil, nil, ErrSameFile
	}
	// One Lstat of dst decides the common cases: an absent destination is
	// free and cannot be the same file, a regular file reuses that stat for
	// the identity check, and only a symlink at dst is resolved with Stat.
	// A symlink is an occupied name for dedup unless it points back at src,
	// so Move cannot delete src because a link points at a copy.
	d := lstatDstFunc(src, dst)
	if !d.exists {
		// Missing or inaccessible: nothing to dedup against or name around.
		return dst, false, sum, nil, nil, nil
	}
	if d.same || (d.symlink && sameFile(src, dst)) {
		return "", false, sum, nil, nil, ErrSameFile
	}
	if d.regular {
		var h hash.Hash
		if verify {
			h = sha256.New()
		}
		same, srcInfo, dstInfo, err := compare(ctx, src, dst, h)
		if err != nil {
			return "", false, sum, nil, nil, fmt.Errorf("checking file identity: %w", err)
		}
		if same {
			// With AllowOverwriteFallback on, an empty destination is never a
			// duplicate: it may be the empty file an interrupted reservation
			// left behind. Treat the name as occupied. With the option off a
			// later run can still take such a file for a copy of an empty
			// source and remove that source.
			emptyMayBeReservation := f.AllowOverwriteFallback && d.size == 0
			if !emptyMayBeReservation {
				// Identical bytes are a reason to keep dst and drop src only
				// if the two paths are shown to be different entries. Where
				// inode numbers cannot show that (a share spelling one name
				// two ways), removing src would remove the only copy. The
				// opened pair decides, not the Lstat above: a destination
				// replaced since then is a different entry, and the pair the
				// deletion is checked against is the one the bytes came from.
				if sameEntryAt(src, dst, srcInfo, dstInfo) {
					return "", false, sum, nil, nil, ErrSameFile
				}
				if h != nil {
					h.Sum(sum[:0])
				}
				return dst, true, sum, srcInfo, dstInfo, nil
			}
		}
	}
	// dst holds different content, a directory, a dangling symlink, or a
	// special file: an occupied name for FindAvailableName to resolve.
	path, err = f.findAvailableName(dst)
	if err != nil {
		return "", false, sum, nil, nil, fmt.Errorf("finding available name: %w", err)
	}
	return path, false, sum, nil, nil, nil
}

// Rename attempts to rename a file from src to dst, handling naming conflicts.
// It returns the final destination path.
func Rename(src, dst string) (string, error) {
	var f Flow
	return f.Rename(src, dst)
}

// publishWithRetry resolves naming conflicts, stages the source if needed, and
// publishes to the resolved destination with no-replace retry on fs.ErrExist.
// stage receives the resolved destination, so a copy stages inside the
// directory it is about to publish into. When verify is set, the Result's
// digest comes from the identical-destination comparison or from stage.
//
// claim, when non-nil, is called with the resolved destination and the source's
// Stat immediately before each publish attempt, and returns the function that
// releases the claim. The claim is released before a retry and on every error;
// on success it travels in published.release for the caller to drop once the
// source is gone. Taking it here, after conflict resolution, keeps a claim off
// the caller's FindAvailableName and Progress calls.
func (f *Flow) publishWithRetry(
	ctx context.Context,
	src, dst string,
	verify bool,
	stage func(dst string) (stagedPath string, sum Digest, info os.FileInfo, cleanup func(), err error),
	claim func(dst string, info os.FileInfo) (release func(), err error),
) (p published, err error) {
	var staged string
	var sum Digest
	var info os.FileInfo
	var cleanup func()
	var held func()
	defer func() {
		if cleanup != nil {
			cleanup()
		}
		if held != nil {
			// Not handed to the caller: the claim must not outlive this call.
			held()
		}
	}()

	for range maxIncrementAttempts {
		path, identical, dupSum, dupInfo, dupDstInfo, rerr := f.resolveDst(ctx, src, dst, verify)
		if rerr != nil {
			if errors.Is(rerr, ErrSameFile) {
				return published{}, rerr
			}
			return published{}, &ErrFailedMovingFile{Err: rerr, Src: src, Dst: dst}
		}
		if identical {
			return published{result: Result{Path: dst, Digest: dupSum}, src: dupInfo, dst: dupDstInfo}, nil
		}
		if staged == "" {
			staged, sum, info, cleanup, err = stage(path)
			if err != nil {
				return published{}, &ErrFailedMovingFile{Err: err, Src: src, Dst: path}
			}
		}
		if claim != nil {
			held, err = claim(path, info)
			if err != nil {
				return published{}, &ErrFailedMovingFile{Err: err, Src: src, Dst: path}
			}
		}

		err = renamePublish(staged, path, f.AllowOverwriteFallback)
		if err != nil && !errors.Is(err, ErrRenameUncertain) && !f.NoCreateDirs && errors.Is(err, fs.ErrNotExist) {
			// A FindAvailableName may route the conflict into a directory
			// that does not exist yet. Create it and retry once, but only
			// when the parent is what is missing: a vanished source or
			// staging file does not get a retry loop. An uncertain outcome
			// is never retried.
			if dir := filepath.Dir(path); !taken(dir) {
				if mkErr := f.makeDir(dir); mkErr != nil {
					return published{}, &ErrFailedMovingFile{Err: mkErr, Src: src, Dst: path}
				}
				err = renamePublish(staged, path, f.AllowOverwriteFallback)
			}
		}
		if errors.Is(err, ErrRenameUncertain) {
			// Whether or not the retry above ran, the destination name was,
			// or may have been, created. The caller gets the source and the
			// exact name used, never the staged temporary file.
			return published{}, &ErrFailedMovingFile{Err: err, Src: src, Dst: path}
		}
		if err == nil {
			// The entry is published; syncing the parent is best-effort
			// durability that cannot be rolled back. A failure here must not
			// report a completed publish as failed.
			_ = syncDir(filepath.Dir(path))
			p = published{result: Result{Path: path, Digest: sum}, src: info, release: held}
			held = nil
			return p, nil
		}
		var rmErr *ErrFailedRemovingOriginal
		if errors.As(err, &rmErr) {
			// The file landed at path but src could not be removed. renameNoReplace
			// reports this where its link and remove are two steps.
			return published{result: Result{Path: path, Digest: sum}, src: info}, err
		}
		if errors.Is(err, fs.ErrExist) {
			// A concurrent writer took the name; resolve again. A staged copy
			// is reused, so no second source check runs here: the check before
			// the delete covers a source that changed after it was staged.
			// Nothing may wait on the claim while the conflict is resolved
			// again, so it is released first.
			if held != nil {
				held()
				held = nil
			}
			continue
		}
		return published{}, &ErrFailedMovingFile{Err: err, Src: src, Dst: path}
	}

	return published{}, &ErrFailedMovingFile{Err: ErrMaxAttemptsReached, Src: src, Dst: dst}
}

// Rename attempts to rename a file from src to dst, handling naming conflicts.
// It returns the final destination path. The rename never replaces an
// existing file: if a concurrent writer claims the chosen name between
// conflict resolution and the rename, Rename re-resolves and retries.
// Anything at dst, including a directory, is an occupied name resolved by
// FindAvailableName; Rename never renames into a directory. Move and Copy
// behave the same way.
//
// If dst is a separate file with the same bytes, src is deleted and dst stays
// as it is; src's mode, times and other metadata are lost. If src changed
// after the comparison, it is kept and dst is returned with an
// *ErrFailedRemovingOriginal. If dst changed or vanished, src is kept as
// [Move] describes.
//
// Opposite calls are serialized within one process; see [Move] for the limits,
// including a save over src where the system has no atomic no-replace rename.
func (f *Flow) Rename(src, dst string) (string, error) {
	r, _, err := f.rename(context.Background(), src, dst, false)
	return r.Path, err
}

// rename is Rename, honouring ctx while comparing against an existing
// destination. renamed reports that src was renamed rather than deduplicated
// against an identical destination; when verify is set the dedup Result
// carries src's digest. Deduplication deletes src, so it proves both files
// first: the destination, then the source, as a move across filesystems does.
func (f *Flow) rename(ctx context.Context, src, dst string, verify bool) (Result, bool, error) {
	if err := f.validateRegularFile(src, dst); err != nil {
		return Result{}, false, err
	}
	p, err := f.publishWithRetry(ctx, src, dst, verify, func(string) (string, Digest, os.FileInfo, func(), error) {
		return src, Digest{}, nil, nil, nil
	}, nil)
	if err != nil {
		return p.result, true, err
	}
	if p.src != nil {
		r, err := removeDedupSource(ctx, p.result, src, p.src, p.dst)
		return r, false, err
	}
	return p.result, true, nil
}

// removeSource deletes src after checking that it still is the file that was
// read: same identity, same size, same modification time. info is the Stat of
// the opened source, and only a caller that read the source calls this.
//
// A changed source is kept and reported as *ErrFailedRemovingOriginal wrapping
// an error that matches ErrContentMismatch: it may hold content the destination
// does not, so deleting it could lose data. Handles are closed by now, because
// Windows cannot remove an open file. The test seam sits before the check,
// where a real change in the window between the publish and the delete would
// land.
func removeSource(src string, info os.FileInfo) error {
	if testHookBeforeRemove != nil {
		testHookBeforeRemove(src)
	}
	if err := requireSamePath(src, info); err != nil {
		return &ErrFailedRemovingOriginal{Err: err, File: src}
	}
	if err := os.Remove(src); err != nil {
		return &ErrFailedRemovingOriginal{Err: err, File: src}
	}
	return nil
}

// removeDedupSource deletes src, whose bytes dst already holds, after proving
// dst still names the file the comparison read. Both files are claimed first;
// see [Move] for what the guard covers. res is the path to report when only the
// source could not be removed; a destination that no longer holds the copy
// empties it, because nothing is committed.
func removeDedupSource(ctx context.Context, res Result, src string, srcInfo, dstInfo os.FileInfo) (Result, error) {
	unlock, err := lockRemove(ctx, []string{src, res.Path}, []os.FileInfo{srcInfo, dstInfo})
	if err != nil {
		return Result{}, &ErrFailedMovingFile{Err: err, Src: src, Dst: res.Path}
	}
	defer unlock()
	if err := requireSamePath(res.Path, dstInfo); err != nil {
		return Result{}, &ErrFailedMovingFile{Err: err, Src: src, Dst: res.Path}
	}
	if err := removeSource(src, srcInfo); err != nil {
		return res, err
	}
	return res, nil
}

// fileMove moves a file across filesystems by copy + remove; see moveByCopy.
func (f *Flow) fileMove(ctx context.Context, src, dst string) (string, error) {
	r, err := f.moveByCopy(ctx, src, dst)
	return r.Path, err
}

// moveByCopy moves a file across filesystems by copy + remove. src is removed
// only after the copy, verified when f.Verify is set, is published, and only if
// it is still the file that was read. src is claimed from just before each
// publish attempt until it is removed, so an opposite call in this process
// cannot delete the published copy in between; the claim is released before a
// retry and while the caller's own code runs. A destination that already held
// the bytes is proved again before src is deleted, as the same-filesystem
// rename does.
func (f *Flow) moveByCopy(ctx context.Context, src, dst string) (Result, error) {
	p, err := f.copyResult(ctx, src, dst, func(info os.FileInfo) error {
		return requireSamePath(src, info)
	}, func(_ string, info os.FileInfo) (func(), error) {
		return lockRemove(ctx, []string{src}, []os.FileInfo{info})
	})
	if err != nil {
		// p.result carries the destination path whenever the copy is in place,
		// and is empty for every error before publishing.
		return p.result, err
	}
	if p.release != nil {
		// The publish is committed: hold the claim until the source is gone.
		defer p.release()
	}
	if p.dst != nil {
		// No claim was taken: an identical destination answered before the
		// publish step, and the dedup delete claims the pair itself.
		return removeDedupSource(ctx, p.result, src, p.src, p.dst)
	}
	if err := removeSource(src, p.src); err != nil {
		return p.result, err
	}
	return p.result, nil
}

// taken reports whether anything, including a directory or a dangling
// symlink, occupies path. Naming strategies use it so they never pick a
// candidate that the no-replace rename would refuse.
func taken(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Exists reports whether an accessible entry other than a directory exists at
// path, following symlinks. It returns false for directories, missing or
// inaccessible paths, and dangling symlinks.
func Exists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// FindAvailableNameInc returns an available filename by incrementing a counter
func FindAvailableNameInc(baseName string) (string, error) {
	return findAvailable(baseName, func(stem, ext string, i int) string {
		return fmt.Sprintf("%s-%d%s", stem, i, ext)
	})
}

// FindAvailableNameCont returns an available filename by treating a
// trailing -N suffix as a counter and continuing the sequence from N+1.
// A name without a trailing -N behaves like FindAvailableNameInc.
// Do not use this strategy when filenames end in meaningful digits
// (e.g. years): "report-2024.txt" would continue as "report-2025.txt".
func FindAvailableNameCont(baseName string) (string, error) {
	stem, ext := splitExt(baseName)
	base := stem
	start := 1
	if b, n, ok := parseContSuffix(stem); ok {
		base = b
		start = n + 1
	}
	return findAvailable(baseName, func(_, _ string, i int) string {
		return fmt.Sprintf("%s-%d%s", base, start+i-1, ext)
	})
}

// FindAvailableNameAuto chooses between the Inc and Cont strategies based
// on the trailing suffix. A trailing -N counter of one or two digits
// (e.g. "file-1", "file-42") is treated as a counter and continued from
// N+1, like FindAvailableNameCont. Three or more trailing digits
// (e.g. "report-2024", "img-001") are assumed to be meaningful and are
// preserved, appending a new counter like FindAvailableNameInc.
func FindAvailableNameAuto(baseName string) (string, error) {
	stem, _ := splitExt(baseName)
	if b, _, ok := parseContSuffix(stem); ok {
		digits := stem[len(b)+1:]
		if len(digits) <= 2 {
			return FindAvailableNameCont(baseName)
		}
	}
	return FindAvailableNameInc(baseName)
}

// FindAvailableNameTS returns an available filename by appending a timestamp.
func FindAvailableNameTS(baseName string) (string, error) {
	stem, ext := splitExt(baseName)
	candidate := fmt.Sprintf("%s-%s%s", stem, time.Now().Format("20060102-150405.000000000"), ext)
	if !taken(candidate) {
		return candidate, nil
	}
	return FindAvailableNameInc(candidate)
}

// Equal reports whether two files have identical content by comparing them byte for byte.
func Equal(file1, file2 string) (bool, error) {
	return equal(context.Background(), file1, file2)
}

// equal is Equal but stops reading when ctx is done.
func equal(ctx context.Context, file1, file2 string) (bool, error) {
	same, _, _, err := compare(ctx, file1, file2, nil)
	return same, err
}

// compare is equal, additionally writing the bytes read from file1 to h when
// h is non-nil. When the files are identical, h has seen all of file1. It
// returns the Stat of each opened file, taken before its first byte was read,
// so a caller that deletes one can check both first. Both are nil when the
// sizes answered the question before either file was opened.
//
// The path stats answer a differing size before anything is opened: a
// destination that cannot be read still gets a conflict name instead of a
// permission error, and a FIFO of another size is never opened, which would
// block. Both sizes are then compared again on the open files, because the
// path stats can go stale when a file is replaced between the stat and the
// open, and the open source's Stat is the reference the caller checks.
func compare(ctx context.Context, file1, file2 string, h hash.Hash) (same bool, file1Info, file2Info os.FileInfo, err error) {
	pathStat1, err := os.Stat(file1)
	if err != nil {
		return false, nil, nil, fmt.Errorf("stat file1: %w", err)
	}
	pathStat2, err := os.Stat(file2)
	if err != nil {
		return false, nil, nil, fmt.Errorf("stat file2: %w", err)
	}
	if pathStat1.Size() != pathStat2.Size() {
		return false, nil, nil, nil
	}

	f1, err := os.Open(file1)
	if err != nil {
		return false, nil, nil, fmt.Errorf("opening first file: %w", err)
	}
	defer func() { _ = f1.Close() }() // read-only; nothing to flush
	noCache(f1)

	f2, err := os.Open(file2)
	if err != nil {
		return false, nil, nil, fmt.Errorf("opening second file: %w", err)
	}
	defer func() { _ = f2.Close() }()
	noCache(f2)

	f1Info, err := f1.Stat()
	if err != nil {
		return false, nil, nil, fmt.Errorf("stat file1: %w", err)
	}
	f2Info, err := f2.Stat()
	if err != nil {
		return false, nil, nil, fmt.Errorf("stat file2: %w", err)
	}
	if f1Info.Size() != f2Info.Size() {
		return false, f1Info, f2Info, nil
	}

	// The bytes decide: a same-file shortcut would let a filesystem whose
	// identity answers cannot be trusted (a Windows server reporting file
	// index 0 for every file) pass any two same-size files as identical.
	var r1, r2 io.Reader = f1, f2
	if ctx.Done() != nil {
		r1, r2 = ctxReader{ctx, f1}, ctxReader{ctx, f2}
	}
	if h != nil {
		r1 = io.TeeReader(r1, h)
	}
	same, err = readersEqual(r1, r2, f1Info.Size())
	return same, f1Info, f2Info, err
}

// ctxReader fails reads with ctx's error once ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// equalChunk is the largest number of bytes compared per read round. It is
// large enough to keep the two read syscalls per round amortised and small
// enough that the working set stays in the CPU's caches. A smaller pair of
// files gets exactly-sized buffers instead, so a short comparison never pays
// for scratch space it will not use.
const equalChunk = 64 * 1024

// equalBufferPool recycles the two comparison buffers, so a comparison of
// equalChunk-sized rounds costs no per-call scratch allocation. Each pooled
// entry holds both buffers in one backing array; only its address travels
// through the pool.
var equalBufferPool = sync.Pool{
	New: func() any {
		b := make([]byte, 2*equalChunk)
		return &b
	},
}

// readersEqual compares r1 and r2 byte for byte. hint is the byte size both
// readers are known to hold (they were size-checked before the call); it only
// sizes the buffers, never the comparison, which always runs to EOF.
func readersEqual(r1, r2 io.Reader, hint int64) (bool, error) {
	chunk := equalChunk
	if hint > 0 && hint < int64(chunk) {
		chunk = int(hint)
	}

	var b1, b2 []byte
	if chunk == equalChunk {
		bufp := equalBufferPool.Get().(*[]byte)
		defer equalBufferPool.Put(bufp)
		buf := *bufp
		b1, b2 = buf[:equalChunk], buf[equalChunk:]
	} else {
		// Small files: one right-sized allocation beats zeroing a full chunk.
		buf := make([]byte, 2*chunk)
		b1, b2 = buf[:chunk], buf[chunk:]
	}

	for {
		// ReadFull fills each buffer unless the reader ends, so short reads
		// from either side cannot misalign the comparison.
		n1, err1 := io.ReadFull(r1, b1)
		if err1 != nil && err1 != io.EOF && err1 != io.ErrUnexpectedEOF {
			return false, fmt.Errorf("reading first file: %w", err1)
		}
		n2, err2 := io.ReadFull(r2, b2)
		if err2 != nil && err2 != io.EOF && err2 != io.ErrUnexpectedEOF {
			return false, fmt.Errorf("reading second file: %w", err2)
		}
		if !bytes.Equal(b1[:n1], b2[:n2]) {
			return false, nil
		}
		if err1 != nil || err2 != nil {
			// At least one reader ended; equal only if both did.
			return err1 != nil && err2 != nil, nil
		}
	}
}

// Copy performs an efficient copy of a file from src to dst.
// If the destination file exists and is identical, it returns early.
// If the destination exists and is different, it finds an available name.
// It returns the final destination path written, which may differ from dst
// when a naming conflict was resolved. On error it returns an empty path.
func Copy(src, dst string) (string, error) {
	var f Flow
	return f.Copy(src, dst)
}

// CopyContext is like [Copy] but honours ctx; see [Flow.CopyContext].
func CopyContext(ctx context.Context, src, dst string) (string, error) {
	var f Flow
	return f.CopyContext(ctx, src, dst)
}

// Copy performs an efficient copy of a file from src to dst.
// It creates missing destination directories by default, using DirMode;
// set Flow.NoCreateDirs to require an existing directory instead.
// If the destination file exists and is identical, it returns early.
// If the destination exists and is different, it finds an available name.
// It returns the final destination path written, which may differ from dst
// when a naming conflict was resolved. On error it returns an empty path.
// The final rename never replaces an existing file: if a concurrent writer
// claims the chosen name, Copy re-resolves and retries.
//
// A copy carries content, permission mode and, where the filesystem allows,
// modification and access times. Nothing else is copied: extended attributes,
// ACLs, ownership, creation time and alternate data streams are lost when Move
// or Replace crosses filesystems.
func (f *Flow) Copy(src, dst string) (string, error) {
	return f.CopyContext(context.Background(), src, dst)
}

// CopyContext is like Copy but honours ctx. It checks ctx before starting,
// while comparing against an existing destination,
// between 1 MiB chunks of the copy, and once more before publishing; on
// cancellation it removes the temporary file and returns ctx's error wrapped
// in *ErrFailedMovingFile, leaving no destination. Once the destination is
// published the copy completes.
func (f *Flow) CopyContext(ctx context.Context, src, dst string) (string, error) {
	r, err := f.CopyResult(ctx, src, dst)
	return r.Path, err
}

// CopyResult is like CopyContext but returns a Result, which carries the
// copied content's digest when f.Verify is set.
func (f *Flow) CopyResult(ctx context.Context, src, dst string) (Result, error) {
	p, err := f.copyResult(ctx, src, dst, nil, nil)
	return p.result, err
}

// copyResult is CopyResult, also reporting what publishWithRetry produced.
// check, when non-nil, runs at the end of staging while the source is still
// open; an error removes the staging file and publishes nothing. Copy passes
// nil for check and claim: a copy leaves its source alone whatever happens to
// it.
func (f *Flow) copyResult(ctx context.Context, src, dst string, check func(os.FileInfo) error, claim func(dst string, info os.FileInfo) (func(), error)) (published, error) {
	if err := ctx.Err(); err != nil {
		return published{}, &ErrFailedMovingFile{Err: err, Src: src, Dst: dst}
	}
	if err := f.validateRegularFile(src, dst); err != nil {
		return published{}, err
	}
	return f.publishWithRetry(ctx, src, dst, f.Verify, func(dst string) (string, Digest, os.FileInfo, func(), error) {
		tmpName, sum, info, err := f.copyToTemp(ctx, src, filepath.Dir(dst), check)
		if err != nil {
			return "", sum, nil, nil, err
		}
		if err := ctx.Err(); err != nil {
			removeTemp(tmpName)
			return "", sum, nil, nil, err
		}
		return tmpName, sum, info, func() { removeTemp(tmpName) }, nil
	}, claim)
}

// copyToTemp copies src to a new temporary file in dir, preserving src's
// permission mode and, unless f.NoPreserveTimes is set, its modification and
// access times (best-effort). It reports progress to f.Progress and stops
// between chunks when ctx is done. When f.Verify is set it hashes src while
// copying, re-reads the synced temporary file, and fails with
// ErrDigestMismatch if the digests differ. It returns the temporary file's
// path, with Verify its digest, and the Stat of the opened source taken before
// its first byte was read.
//
// check, when non-nil, runs once the copy is staged and while the source is
// still open; an error removes the staging file and publishes nothing. An open
// file keeps its inode number on filesystems that make numbers up from names,
// so the check compares the identity the copy read.
func (f *Flow) copyToTemp(ctx context.Context, src, dir string, check func(os.FileInfo) error) (string, Digest, os.FileInfo, error) {
	var sum Digest
	sourceFile, err := os.Open(src)
	if err != nil {
		return "", sum, nil, fmt.Errorf("opening source file: %w", err)
	}
	defer func() { _ = sourceFile.Close() }() // read-only; nothing to flush
	noCache(sourceFile)

	// Stat the open source before io.Copy so the captured access time is the
	// pre-copy value, not one bumped by reading the file, and so the copy has
	// one reference the caller can check the source against afterwards.
	sourceInfo, err := sourceFile.Stat()
	if err != nil {
		return "", sum, nil, fmt.Errorf("getting source file info: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".fileflow-*")
	if err != nil && errors.Is(err, fs.ErrNotExist) && !f.NoCreateDirs && !taken(dir) {
		// The parent is missing: create it and retry once, so a copy into
		// an existing directory never pays for a directory check. A
		// dangling symlink at dir is taken, so it fails with the create
		// error instead of a misleading directory-creation error.
		if mkErr := f.makeDir(dir); mkErr != nil {
			return "", sum, nil, mkErr
		}
		tmp, err = os.CreateTemp(dir, ".fileflow-*")
	}
	if err != nil {
		return "", sum, nil, fmt.Errorf("creating temporary destination file: %w", err)
	}
	tmpName := tmp.Name()
	success := false
	defer func() {
		if !success {
			// Best-effort cleanup; the original error is what matters.
			_ = tmp.Close()
			removeTemp(tmpName)
		}
	}()

	var r io.Reader = sourceFile
	var h hash.Hash
	if f.Verify {
		h = sha256.New()
		r = io.TeeReader(sourceFile, h)
	}
	if _, err := copyData(ctx, tmp, r, sourceInfo.Size(), f.Progress); err != nil {
		return "", sum, nil, fmt.Errorf("copying file content: %w", err)
	}

	if h != nil {
		h.Sum(sum[:0])
		if testHookBeforeVerify != nil {
			testHookBeforeVerify(tmpName)
		}
	}

	// Apply the mode before Sync so the metadata is durable too. A read-only
	// mode can deny writing through tmpName (Windows read-only attribute,
	// 0444 permissions), so nothing writes by path after this point:
	// verification reads the open file instead.
	if err := tmp.Chmod(sourceInfo.Mode()); err != nil {
		return "", sum, nil, fmt.Errorf("setting destination file mode: %w", err)
	}

	sync := tmp.Sync
	if testHookCopySync != nil {
		sync = func() error { return testHookCopySync(tmp) }
	}
	if err := sync(); err != nil {
		return "", sum, nil, fmt.Errorf("syncing file: %w", err)
	}

	if h != nil {
		got, err := hashOpenFile(ctx, tmp)
		if err != nil {
			return "", sum, nil, fmt.Errorf("verifying copy: %w", err)
		}
		if got != sum {
			return "", sum, nil, ErrDigestMismatch
		}
	}

	if err := tmp.Close(); err != nil {
		return "", sum, nil, fmt.Errorf("closing temporary destination file: %w", err)
	}

	// Set times after Close, which can update mtime on some platforms.
	// Best-effort: some filesystems (SMB, FUSE, FAT drivers) reject or cannot
	// represent the times, and that must not fail an otherwise good copy.
	if !f.NoPreserveTimes {
		_ = os.Chtimes(tmpName, atime(sourceInfo), sourceInfo.ModTime())
	}

	if testHookAfterStaging != nil {
		testHookAfterStaging(src, tmpName)
	}
	if check != nil {
		if err := check(sourceInfo); err != nil {
			return "", sum, nil, err
		}
	}

	success = true
	return tmpName, sum, sourceInfo, nil
}

// copyData copies src to dst and returns the number of bytes copied. When ctx
// can never be cancelled and progress is nil it uses io.Copy, keeping kernel
// fast paths such as copy_file_range. Otherwise it copies in chunks of
// copyChunkSize, checking ctx before each read and calling progress after
// each write.
func copyData(ctx context.Context, dst io.Writer, src io.Reader, total int64, progress func(done, total int64)) (int64, error) {
	if ctx.Done() == nil && progress == nil {
		return io.Copy(dst, src)
	}
	return copyChunked(ctx, dst, src, total, progress)
}

// copyChunked copies with copyChunkSize reads and writes, checking ctx before
// each read and calling progress after each write. It always uses its own
// buffer, so a reader or writer with WriteTo or ReadFrom cannot shrink the
// requests: that matters on a network filesystem, where each request is a round
// trip.
//
// total sizes the buffer when the file is smaller than a chunk: one byte more
// than the file, so a read that fills it shows that total was too small. The
// rest then gets full chunks, as does a total of 0 or less, which some
// filesystems report for a file that has content.
func copyChunked(ctx context.Context, dst io.Writer, src io.Reader, total int64, progress func(done, total int64)) (int64, error) {
	size := int64(copyChunkSize)
	if total > 0 && total < copyChunkSize {
		size = total + 1
	}
	buf := make([]byte, size)
	var done int64
	for {
		if err := ctx.Err(); err != nil {
			return done, err
		}
		n, rerr := src.Read(buf)
		if n > 0 {
			w, werr := dst.Write(buf[:n])
			done += int64(w)
			if werr != nil {
				return done, werr
			}
			if w != n {
				return done, io.ErrShortWrite
			}
			if progress != nil {
				progress(done, total)
			}
		}
		if rerr == io.EOF {
			return done, nil
		}
		if rerr != nil {
			return done, rerr
		}
		if n == len(buf) && n < copyChunkSize {
			buf = make([]byte, copyChunkSize)
		}
	}
}

// hashFile returns the SHA-256 digest of the file at path, stopping between
// reads when ctx is done.
func hashFile(ctx context.Context, path string) (Digest, error) {
	file, err := os.Open(path)
	if err != nil {
		return Digest{}, err
	}
	defer func() { _ = file.Close() }()
	return hashOpenFile(ctx, file)
}

// hashOpenFile returns the SHA-256 digest of the open file f from its start,
// stopping between reads when ctx is done. Reading through the open handle
// keeps verification working after the destination mode has been applied,
// which can deny reopening the file by path, and avoids a reopen race with a
// writer. It does not notice an external rename over the temporary file's
// name before publish: the handle still refers to the verified content while
// that name may now refer to another file.
func hashOpenFile(ctx context.Context, f *os.File) (Digest, error) {
	var sum Digest
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return sum, err
	}
	var r io.Reader = f
	if ctx.Done() != nil {
		r = ctxReader{ctx, f}
	}
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return sum, err
	}
	h.Sum(sum[:0])
	return sum, nil
}
