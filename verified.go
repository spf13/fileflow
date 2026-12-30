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
	"fmt"
	"io"
	"io/fs"
	"os"
)

// ErrContentMismatch reports that a destination is not a distinct, unchanged,
// byte-identical copy of the source, that a path changed while being proven,
// or that a file could not be opened to check it. It never means the source is
// unusable: on any error the source is kept.
var ErrContentMismatch = errors.New("destination content does not match source")

// ErrNotRemoved reports a source that was fully proven but that the filesystem
// refused to delete.
var ErrNotRemoved = errors.New("could not remove original")

// verifyChunkSize is the read size for full-content proofs.
const verifyChunkSize = 1 << 20

// proveCopyFunc is the proof behind VerifyCopy and RemoveVerified, replaceable
// so tests can force a failed proof.
var proveCopyFunc = proveCopy

// Test seams: testHookAfterVerifyStat runs between the size check and the
// content compare, and testHookBeforeVerifiedRemove runs between the proof and
// the delete.
var (
	testHookAfterVerifyStat      = func() {}
	testHookBeforeVerifiedRemove = func() {}
)

// VerifyCopy returns nil only when src and dest are separate regular files,
// neither a symlink, holding exactly the same bytes, and neither changed while
// being read. On any error the caller must keep src. It does not catch a write
// after its last check, nor a same-size rewrite after its bytes were compared
// that leaves the modification time the same, whether the old time was put back
// or the rewrite landed within one tick of the filesystem's clock. On macOS the
// compare reads past the page cache, best effort; off macOS it may read from
// cache.
//
// A dest recognized as src itself is refused, including through two mounts of
// one share. A separate file at the same relative path on another share is
// refused too, because the two cases look the same. Not recognized: a share
// mounted on the machine that serves it, links or aliases on the server, and
// two mounts of one share on a filesystem or system FileFlow does not know. It
// knows SMB, CIFS, NFS, FUSE, AFS and 9p on Linux, and network filesystems on
// macOS; on Windows it uses the server's file IDs when they identify a file,
// and otherwise compares resolved, case-folded paths from the volume root.
func VerifyCopy(src, dest string) error {
	_, _, _, err := proveCopyFunc(src, dest)
	return err
}

// notProven wraps err so errors.Is(err, ErrContentMismatch) holds while the
// underlying cause stays reachable.
func notProven(err error) error {
	return fmt.Errorf("%w: %w", ErrContentMismatch, err)
}

func proveCopy(src, dest string) (srcInfo, destInfo os.FileInfo, srcUsable bool, err error) {
	srcFile, srcInfo, srcUsable, srcEntryUsable, err := openRegular(src)
	if err != nil {
		return nil, nil, false, err
	}
	defer func() { _ = srcFile.Close() }()
	destFile, destInfo, destUsable, destEntryUsable, err := openRegular(dest)
	if err != nil {
		return nil, nil, false, err
	}
	defer func() { _ = destFile.Close() }()

	// A hard link to the source is not a second copy, and neither is a second
	// spelling of its name on a filesystem whose inode numbers are derived
	// from names: deleting src would then delete the only copy.
	if sameEntryAtUsable(src, dest, srcInfo, destInfo, srcEntryUsable, destEntryUsable) {
		return nil, nil, false, fmt.Errorf("%w: %s is the same file as %s", ErrContentMismatch, dest, src)
	}
	if srcInfo.Size() != destInfo.Size() {
		return nil, nil, false, fmt.Errorf("%w: %s is %d bytes, %s is %d", ErrContentMismatch, src, srcInfo.Size(), dest, destInfo.Size())
	}
	testHookAfterVerifyStat()
	if err := compareBytes(srcFile, destFile, srcInfo.Size()); err != nil {
		return nil, nil, false, notProven(fmt.Errorf("verifying %s against %s: %w", dest, src, err))
	}
	if err := requireUnchanged(srcFile, srcInfo, srcUsable); err != nil {
		return nil, nil, false, err
	}
	if err := requireUnchanged(destFile, destInfo, destUsable); err != nil {
		return nil, nil, false, err
	}
	return srcInfo, destInfo, srcUsable, nil
}

// openRegular opens path only if the entry itself is a regular file. usable
// reports whether the opened file's identifiers can tell two files apart for
// snapshot checks; entryUsable carries the entry-matching evidence, where a
// failed probe is unknown so it cannot authorize a distinct verdict. Both come
// from one probe of the open handle.
func openRegular(path string) (*os.File, os.FileInfo, bool, identityState, error) {
	entry, err := os.Lstat(path)
	if err != nil {
		return nil, nil, false, identityStateUnknown, notProven(fmt.Errorf("verifying copy: %w", err))
	}
	if !entry.Mode().IsRegular() {
		return nil, nil, false, identityStateUnknown, fmt.Errorf("%w: %s is not a regular file", ErrContentMismatch, path)
	}
	settleFileID(entry)
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, false, identityStateUnknown, notProven(fmt.Errorf("verifying copy: %w", err))
	}
	noCache(f)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, false, identityStateUnknown, notProven(fmt.Errorf("verifying copy of %s: %w", path, err))
	}
	usable, entryUsable := identityUsableFileFunc(f)
	if !sameSnapshotAt(usable, entry, info) {
		_ = f.Close()
		return nil, nil, false, identityStateUnknown, fmt.Errorf("%w: %s changed while opening", ErrContentMismatch, path)
	}
	return f, info, usable, entryUsable, nil
}

// requireUnchanged proves f ends where the compare stopped and still matches
// the stat taken before it.
func requireUnchanged(f *os.File, before os.FileInfo, usable bool) error {
	var extra [1]byte
	if n, err := f.Read(extra[:]); n != 0 || err != io.EOF {
		return fmt.Errorf("%w: %s changed during compare", ErrContentMismatch, f.Name())
	}
	after, err := f.Stat()
	if err != nil {
		return notProven(fmt.Errorf("verifying copy of %s: %w", f.Name(), err))
	}
	if !sameSnapshotAt(usable, before, after) {
		return fmt.Errorf("%w: %s changed during compare", ErrContentMismatch, f.Name())
	}
	return nil
}

// SameSnapshot reports whether two stats describe one file at one size and
// modification time. It is the comparison used between a proof and the delete
// that relies on it.
func SameSnapshot(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// sameSnapshotAt reports whether a and b describe one file at one size and
// modification time. usable says whether the filesystem's file identifiers can
// tell two files apart; when they cannot (a Windows server answering file index
// 0 for every file), os.SameFile claims any pair is one file, so only the size
// and modification time are compared instead.
func sameSnapshotAt(usable bool, a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	if !usable {
		return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
	}
	return SameSnapshot(a, b)
}

// RemoveVerified deletes src only after comparing every byte of it with each
// dest. The compare is VerifyCopy's, with the same limits. Just before the
// delete it checks every file's identity, size and modification time again,
// from a handle opened then. A write after that check is not caught, and the
// copies are not synced, so it does not prove the bytes are on disk. Handles
// are closed before the delete because Windows cannot remove an open file. On
// any error src is kept, and the error matches ErrContentMismatch or
// ErrNotRemoved (the filesystem refused a proven delete).
//
// Destinations are compared with the source across two mounts of one share by
// position, so the same file through both is refused; two destinations at one
// position on two shares stay separate copies.
//
// Use it where deleting the original is only safe once a copy is known good:
// RemoveVerified turns that premise into a checked precondition instead of a
// convention.
//
// Opposite calls on one pair are serialized within one process; see [Move] for
// the limits.
func RemoveVerified(src string, dests ...string) error {
	if len(dests) == 0 {
		return fmt.Errorf("%w: no copy of %s to verify", ErrContentMismatch, src)
	}
	var srcInfo os.FileInfo
	destInfos := make([]os.FileInfo, len(dests))
	for i, dest := range dests {
		s, d, srcUsable, err := proveCopyFunc(src, dest)
		if err != nil {
			return err
		}
		if srcInfo != nil && !sameSnapshotAt(srcUsable, srcInfo, s) {
			return fmt.Errorf("%w: %s changed during verification", ErrContentMismatch, src)
		}
		srcInfo = s
		for j, earlier := range destInfos[:i] {
			// Two destinations that locate to one entry are one copy, but a
			// position that only matches across two shares is accepted: two
			// backups at one relative path on two shares are separate files.
			if m := entryMatchAt(dests[j], dest, earlier, d); m.same && !m.cross {
				return fmt.Errorf("%w: %s is not a separate copy", ErrContentMismatch, dest)
			}
		}
		destInfos[i] = d
	}
	// Claim the source and every destination across the checks and the delete:
	// two opposite calls that proved the same pair must not both delete, and a
	// Move deleting one of these files in this process must wait.
	paths := make([]string, 0, len(dests)+1)
	infos := make([]os.FileInfo, 0, len(dests)+1)
	paths = append(paths, src)
	infos = append(infos, srcInfo)
	for i, dest := range dests {
		paths = append(paths, dest)
		infos = append(infos, destInfos[i])
	}
	unlock, err := lockRemove(context.Background(), paths, infos)
	if err != nil {
		return err
	}
	defer unlock()
	testHookBeforeVerifiedRemove()
	for i, dest := range dests {
		if err := requireSamePath(dest, destInfos[i]); err != nil {
			return err
		}
	}
	if err := requireSamePath(src, srcInfo); err != nil {
		return err
	}
	if err := os.Remove(src); err != nil {
		return fmt.Errorf("%w: %w", ErrNotRemoved, err)
	}
	return nil
}

// requireSamePath proves path still names the file the proof took: the stat
// from a fresh open and the stat from the path both have to match it. The open
// is what asks a network server for current attributes rather than the ones
// the client cached before a write.
func requireSamePath(path string, proven os.FileInfo) error {
	f, now, usable, _, err := openRegular(path)
	if err != nil {
		return err
	}
	_ = f.Close()
	if !sameSnapshotAt(usable, proven, now) {
		return fmt.Errorf("%w: %s changed after it was read", ErrContentMismatch, path)
	}
	return nil
}

// VerifiedPrefix returns dest's size after proving that all of dest is the
// start of src. It returns ErrContentMismatch when dest holds anything else,
// when either file is not a regular file, or when both names are one file. It
// reads by offset, so neither file's position moves. Use it to prove that a
// partial destination is a resumable prefix rather than unrelated bytes.
func VerifiedPrefix(src, dest *os.File) (int64, error) {
	if src == nil || dest == nil {
		return 0, notProven(fs.ErrInvalid)
	}
	srcInfo, err := src.Stat()
	if err != nil {
		return 0, notProven(err)
	}
	destInfo, err := dest.Stat()
	if err != nil {
		return 0, notProven(err)
	}
	if !srcInfo.Mode().IsRegular() {
		return 0, fmt.Errorf("%w: %s is not a regular file", ErrContentMismatch, src.Name())
	}
	if !destInfo.Mode().IsRegular() {
		return 0, fmt.Errorf("%w: %s is not a regular file", ErrContentMismatch, dest.Name())
	}
	// These are open handles, so a name can be a symlink to the other file and
	// carry an unrelated last element. Resolve the names as every path is
	// resolved before comparing, and refuse a weak-filesystem name that cannot
	// be resolved.
	srcName, ok := resolvedName(src.Name())
	if !ok {
		return 0, fmt.Errorf("%w: %s cannot be located", ErrContentMismatch, src.Name())
	}
	destName, ok := resolvedName(dest.Name())
	if !ok {
		return 0, fmt.Errorf("%w: %s cannot be located", ErrContentMismatch, dest.Name())
	}
	if sameEntryAt(srcName, destName, srcInfo, destInfo) {
		return 0, fmt.Errorf("%w: %s is the same file as %s", ErrContentMismatch, dest.Name(), src.Name())
	}
	n := destInfo.Size()
	if n > srcInfo.Size() {
		return 0, fmt.Errorf("%w: %s is longer than %s", ErrContentMismatch, dest.Name(), src.Name())
	}
	if err := compareBytes(io.NewSectionReader(src, 0, n), io.NewSectionReader(dest, 0, n), n); err != nil {
		return 0, notProven(fmt.Errorf("checking %s against %s: %w", dest.Name(), src.Name(), err))
	}
	return n, nil
}

// compareBytes reads n bytes from each reader and returns ErrContentMismatch
// at the first difference. A short read is an error, never a match.
func compareBytes(a, b io.Reader, n int64) error {
	if n <= 0 {
		return nil
	}
	size := min(n, verifyChunkSize)
	bufA := make([]byte, size)
	bufB := make([]byte, size)
	for n > 0 {
		chunk := min(n, verifyChunkSize)
		if _, err := io.ReadFull(a, bufA[:chunk]); err != nil {
			return err
		}
		if _, err := io.ReadFull(b, bufB[:chunk]); err != nil {
			return err
		}
		if !bytes.Equal(bufA[:chunk], bufB[:chunk]) {
			return ErrContentMismatch
		}
		n -= chunk
	}
	return nil
}
