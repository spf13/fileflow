<p align="center">
  <a href="https://fileflow.spf13.com">
    <picture>
      <source media="(prefers-color-scheme: dark)" srcset=".github/fileflow-logo-dark.svg">
      <source media="(prefers-color-scheme: light)" srcset=".github/fileflow-logo-light.svg">
      <img src=".github/fileflow-logo-dark.svg" alt="FileFlow" width="260" height="56">
    </picture>
  </a>
</p>

<p align="center">File moves and copies that keep existing files, and atomic replacement when you ask for it.</p>

<p align="center">
  <a href="https://fileflow.spf13.com">Website</a> ·
  <a href="https://fileflow.spf13.com/docs/">Docs</a> ·
  <a href="https://pkg.go.dev/github.com/spf13/fileflow">Go Reference</a> ·
  <a href="https://github.com/sponsors/spf13">Sponsor</a>
</p>

<p align="center">
  <a href="https://github.com/spf13/fileflow/actions/workflows/test.yml"><img alt="CI" src="https://img.shields.io/github/actions/workflow/status/spf13/fileflow/test.yml?branch=main&amp;style=flat-square&amp;label=CI"></a>
  <a href="https://pkg.go.dev/github.com/spf13/fileflow"><img alt="Go Reference" src="https://img.shields.io/badge/Go%20Reference-pkg.go.dev-00ADD8?style=flat-square"></a>
  <img alt="Go Version" src="https://img.shields.io/github/go-mod/go-version/spf13/fileflow?style=flat-square">
  <img alt="License" src="https://img.shields.io/github/license/spf13/fileflow?style=flat-square">
</p>

## Quickstart

```sh
go get github.com/spf13/fileflow
```

```go
package main

import (
	"log"

	"github.com/spf13/fileflow"
)

func main() {
	moved, err := fileflow.Move("IMG_0001.CR2", "photos/IMG_0001.CR2") // a different file at dst becomes IMG_0001-1.CR2
	if err != nil {
		log.Fatal(err)
	}
	if err := fileflow.ReplaceBytes("photos/index.json", []byte(moved+"\n"), 0o644); err != nil {
		log.Fatal(err)
	}
}
```

`Move` returns the final path after any conflict resolution; `ReplaceBytes` publishes bytes at exactly `dst` through a synced staging file. Import it as `github.com/spf13/fileflow`.

## Features

| Capability | Guarantee |
| --- | --- |
| `Move`, `Copy`, `Rename` | Never overwrite a non-identical file; a conflict gets `-1`, `-2`, … from the naming strategy |
| Identical-file dedup | A byte-identical destination is detected, so no redundant copy is written |
| Destination paths | Missing parent directories are created (`DirMode`, default `0755`); any existing entry counts as occupied |
| `Replace` | Publishes at exactly `dst` by rename, staging a synced copy in the destination directory across filesystems |
| `ReplaceBytes`, `ReplaceFunc` | Write or stream content through a `0600` staging file, chmod-ed to `perm` before the rename |
| `RemoveVerified` | Deletes an original only after comparing every byte with each copy and checking that nothing changed just before the delete |
| `Flow.Verify` | SHA-256 verification of the synced copy before anything is published |
| `Flow.CopyExclusive` | Writes exactly the named file on a disk with no safe rename, then reads it back past the cache on macOS and compares size and digest |
| Custom naming | `FindAvailableNameInc` (default), `FindAvailableNameCont`, `FindAvailableNameAuto`, `FindAvailableNameTS`, or your own `func(string) (string, error)` |
| `deleteguard` | Fails a test on any use of a listed delete function outside an allowlist |
| `lock` | Cross-process advisory locks (`flock`, `LockFileEx`) that never delete the lockfile |

### OS primitives behind the no-overwrite guarantee

| Platform | Primitive | Behavior |
| --- | --- | --- |
| Linux | `renameat2` + `RENAME_NOREPLACE` | Atomic create-or-fail rename |
| macOS | `renamex_np` + `RENAME_EXCL` | Atomic create-or-fail rename |
| Windows | `MoveFileEx` without `MOVEFILE_REPLACE_EXISTING` | Atomic create-or-fail rename |
| Other Unix | `link` + `remove` | No-replace publish where the atomic call is unavailable |
| FAT, exFAT, SMB, FUSE | none | Fails with `ErrNoReplaceUnsupported`, or reserves the name with an empty file and renames over it when `Flow.AllowOverwriteFallback` is set (best-effort) |

A file created by a concurrent process between conflict resolution and the rename is still safe: FileFlow detects the collision, resolves a new name, and retries.

## Safety guarantees

`Move`, `Copy`, and `Rename` never overwrite a non-identical file. Renames use no-replace primitives (`renameat2` with `RENAME_NOREPLACE` on Linux, `renamex_np` with `RENAME_EXCL` on macOS, `MoveFileEx` without `MOVEFILE_REPLACE_EXISTING` on Windows, link+remove on other Unix systems or where the atomic call is unsupported), so even a file created by a concurrent process between conflict resolution and the rename is safe: FileFlow detects the collision, resolves a new name, and retries. Where neither an atomic no-replace rename nor a hard link is possible (e.g. exFAT or SMB on macOS), they fail by default with `ErrNoReplaceUnsupported`; the [package documentation](https://pkg.go.dev/github.com/spf13/fileflow#hdr-Disks_without_a_safe_rename) says what to use instead. Copies are written to a temporary file in the destination directory, set to the source file's mode, synced, given (by default, best-effort) its modification and access times, and renamed into place with the same no-replace primitive, so a failed copy does not leave a partial or truncated destination. If the destination is a separate file with the same bytes, Move and Rename then delete the source and leave the destination as it is; the source's mode, times and other metadata are lost. Copy writes nothing. If the source changed after the comparison, it is kept and the destination is returned with an `*ErrFailedRemovingOriginal`. Any existing entry counts as an occupied name: a directory, a symlink (never followed), or a special file at the destination is a conflict resolved by `FindAvailableName`, like a file with different content, so a directory named `photos` yields `photos-1`. FileFlow never moves a file *into* a directory; pass the full destination file path. A destination that ends in a path separator or whose last element is `.` or `..` is rejected with an `*ErrFailedMovingFile` matching `fs.ErrInvalid`. On network and FUSE filesystems the server may not enforce `RENAME_NOREPLACE` atomically, so the no-overwrite guarantee there is best-effort.

Across filesystems, `src` is checked before the copy is published and again before `src` is deleted. If its identity, size or modification time changed, `src` is kept. Before publishing, `dst` is untouched and the error is an `*ErrFailedMovingFile`; after publishing, the destination path is returned with an `*ErrFailedRemovingOriginal`. Both match `ErrContentMismatch`. A write after the last check, or a same-size rewrite that leaves the modification time unchanged, is not detected.

`Replace` is the explicit exception: it intentionally overwrites the exact destination, without conflict naming or a delete-then-move window. On a weak filesystem a destination at the same relative position on another share is the same file only when its bytes match, so a different file at that position is still replaced. A destination symlink is replaced, not followed. On the same filesystem it publishes by rename; across filesystems it first copies and syncs a temporary file in the destination directory, publishes that file, and then removes the source. The destination receives the source file's permissions. Atomic visibility requires filesystem rename support; this is not a promise of power-loss durability. Sync and close your staged source before calling `Replace` when durability matters. On Windows, a refused replace is retried for up to about two seconds, because the file may only be in use. Missing permission looks the same, so it also takes that long to fail. A read-only or directory destination fails at once. The old destination is never deleted to make a replace succeed. The same holds for `ReplaceBytes` and `ReplaceFunc`.

## Usage
### Move
Moves a file from src to dst and returns the final destination path, which may differ from dst after conflict resolution. Move uses an atomic rename when possible and falls back to copy and delete across filesystems or drives, including on Windows. If src and dst refer to the same file through different paths, Move returns `ErrSameFile` rather than risking data loss. That includes one file whose name is spelled two ways on a network share, where the client may report a different inode number for each spelling, and one folder reached by two prefixes that are not symlinks (a bind mount, or the data volume path of a mount on macOS): a source is removed only once the two paths are shown to be different entries. On a case-sensitive share, two real files whose names fold to one name (case, case folding such as ß and SS, or accent form) cannot be shown to be separate entries, so both are kept. Two mounts of one share are recognized as one tree by position: a file seen through both, including a mount that exposes a subfolder of the other, is the same file, while identical files at the same relative path on two different shares are both kept with `ErrSameFile`. The cases that comparison cannot settle are listed under [Proof-gated deletion](#proof-gated-deletion). Across filesystems the source is checked before the copy is published and again before it is deleted; see [Safety guarantees](#safety-guarantees).

```go
finalPath, err := fileflow.Move("source.txt", "destination.txt")
if err != nil {
    log.Fatal(err)
}
fmt.Println("File moved to:", finalPath)
```
### Rename
Renames src to dst, creates missing destination directories using `DirMode`, and returns the final destination path. Rename fails across filesystems; use Move if you want the copy fallback. If dst is a separate file with the same bytes, src is deleted and dst stays as it is; src's mode, times and other metadata are lost. If src changed after the comparison, it is kept and dst is returned with an `*ErrFailedRemovingOriginal`.

```go
destination, err := fileflow.Rename("source.txt", "destination.txt")
if err != nil {
    log.Fatal(err)
}
fmt.Println("File renamed to:", destination)
```

### Copy
Copies src to dst and returns the final destination path, which may differ from dst after conflict resolution. If dst exists with different content, the returned path contains the conflict suffix. If dst is identical, Copy is a no-op and returns dst. Missing destination directories are created automatically. A copy carries content, permission mode and, where the filesystem allows, modification and access times. Nothing else is copied: extended attributes, ACLs, ownership, creation time and alternate data streams are lost when Move or Replace crosses filesystems.

```go
finalPath, err := fileflow.Copy("source.txt", "backup/source.txt")
if err != nil {
    log.Fatal(err)
}
fmt.Println("File copied to:", finalPath)
```

### Cancellation and progress
`CopyContext` and `MoveContext` (package-level and on `Flow`) take a `context.Context`. A context that is already done returns its error before anything is touched. During a copy the context is checked while comparing against an existing destination, between 1 MiB chunks, and once more before publishing; on cancellation the temporary file is removed, no destination is created, and the source is left intact. The error wraps `ctx.Err()` in `*ErrFailedMovingFile`, so `errors.Is(err, context.Canceled)` works. A same-filesystem `MoveContext` is a single rename, so it is checked only at entry and while comparing against an existing destination. Once the destination is published, ctx is no longer checked.

Set `Flow.Progress` to observe copies. It is called synchronously from the copying goroutine after each chunk is written, with `total` taken from the source's pre-copy stat; the last call has `done` equal to the bytes copied. It is not called when nothing is copied (same-filesystem rename, identical-destination dedup), and must not block for long. `Replace` also honours `Progress` across filesystems.

```go
ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
defer cancel()
f := fileflow.Flow{Progress: func(done, total int64) {
    fmt.Printf("\r%d/%d bytes", done, total)
}}
finalPath, err := f.MoveContext(ctx, "/mnt/usb/video.mkv", "videos/video.mkv")
if errors.Is(err, context.DeadlineExceeded) {
    log.Fatal("move timed out; source left in place")
}
```

Zero-value `Copy` and `Move` (no `Progress`, uncancellable context) keep using `io.Copy`, so kernel fast paths such as Linux `copy_file_range` still apply. A cancellable context or a `Progress` callback switches to the chunked loop.

### Verified copies and digests
Set `Flow.Verify` (off by default) to verify copies with SHA-256. `Copy`, and `Move`/`Replace` across filesystems, hash the source while copying, sync the temporary file, re-read and hash it, and publish only when the digests match. A mismatch returns an error wrapping `ErrDigestMismatch` (inside `*ErrFailedMovingFile`), removes the temporary file, publishes nothing, and leaves the source intact; a cross-filesystem `Move` never removes its source unless verification passed. Verify routes the copy through the hash, so kernel fast paths such as `copy_file_range` do not apply.

`Flow.CopyResult` and `Flow.MoveResult` return a `Result` with the final `Path` and, when `Verify` is set, the content's `Digest` (a `[32]byte` with a hex `String` method), so callers can journal it without reading the file again. `CopyContext` and `MoveContext` return the same `Path`. Without `Verify` the digest is zero.

- Identical-destination dedup hashes the source during the byte comparison; no extra read.
- A same-filesystem `MoveResult` is a rename, so it hashes the file once at its final path afterwards. If that read fails, `MoveResult` returns the final `Path` together with the error. As with `*ErrFailedRemovingOriginal`, a non-empty `Path` alongside an error means the file is already at `Path`.
- `Replace` honours `Verify` across filesystems (a mismatch leaves the old destination and the source intact) and still returns only the path. `Rename` ignores `Verify`.

The re-read may be served from the page cache: verification catches short writes and corruption in the copy path, not media faults below the cache.

```go
f := fileflow.Flow{Verify: true}
r, err := f.MoveResult(ctx, "/mnt/card/IMG_0001.CR3", "photos/IMG_0001.CR3")
if err != nil {
    // errors.Is(err, fileflow.ErrDigestMismatch): nothing published, source left in place.
    // A non-empty r.Path alongside an error means the file already moved there.
    log.Fatal(err)
}
journal(r.Path, r.Digest.String())
```

### Proof-gated deletion
Deleting an original is only safe once a copy is known good. `VerifyCopy` proves that one path is a distinct, regular, byte-identical copy of another; `RemoveVerified` turns that proof into a precondition: it deletes the original only after comparing every byte of it with each destination, each a separate regular file. The proof does not catch a write after its last check, nor a same-size rewrite after its bytes were compared that leaves the modification time the same, whether the old time was put back or the rewrite landed within one tick of the filesystem's clock. On macOS the compare reads past the page cache, best effort; off macOS it may read from cache. `RemoveVerified` checks every file again just before the delete, from a handle opened then; a write after that check is not caught either. It does not sync the copies, so it does not prove the bytes are on disk.

```go
if err := fileflow.RemoveVerified("/mnt/card/IMG_0001.CR3", "photos/IMG_0001.CR3", "backup/IMG_0001.CR3"); err != nil {
    // errors.Is(err, fileflow.ErrContentMismatch): not proven; the original is kept.
    // errors.Is(err, fileflow.ErrNotRemoved): proven, but the filesystem refused.
    log.Fatal(err)
}
```

The proof requires separate files: two names for one file (including a hard link) or a symlink are rejected as copies, and duplicate destinations are rejected. Handles are closed before the delete, because Windows cannot remove an open file. On any error the original is untouched.

Some cases are beyond the proof: a share mounted on the machine that serves it, links or aliases on the server, and two mounts of one share on a filesystem or system FileFlow does not know. FileFlow knows SMB, CIFS, NFS, FUSE, AFS and 9p on Linux, and network filesystems on macOS; on Windows it uses the server's file IDs when they identify a file, and otherwise compares resolved, case-folded paths from the volume root, so a server that reports index 0 (or volume serial 0) for every file falls back to path identity instead of treating all files as one. A destination recognized as the source itself is refused, including through two mounts of one share; a separate file at the same relative path on another share is refused too, because the two cases look the same. `VerifiedPrefix(src, dst *os.File)` returns `dst`'s size after proving that all of `dst` is the start of `src`, the check a resumable partial copy needs; `SameSnapshot(a, b os.FileInfo)` reports whether two stats describe one file at one size and modification time.

### Delete-path guard
`github.com/spf13/fileflow/deleteguard` fails a test on any use of a listed delete function outside an allowlist. It does not see other ways to lose a file, such as `os.Root.Remove`, `os.Truncate` or an overwriting `os.Rename`. It is a separate package, so importing `fileflow` never links the Go parser into a binary.

```go
import "github.com/spf13/fileflow/deleteguard"

func TestDeletesAreProofGated(t *testing.T) {
    deleteguard.Assert(t, deleteguard.Config{
        Root: "..",
        Dirs: []string{"media", "importer"},
        Allow: deleteguard.Allow{
            "media/compare.go": {"RemoveVerified": true},
            "media/util.go":    {"cleanupTemp": true},
        },
    })
}
```

The guard checks `os.Remove`, `os.RemoveAll`, `syscall.Unlink` and the `golang.org/x/sys` delete entry points (`unix.Unlink`, `unix.Unlinkat`, `windows.DeleteFile`, `windows.RemoveDirectory`) by default; `Config.Rules` replaces that set. References are resolved through each file's imports, so aliased imports and aliased functions (`var rm = os.Remove`) are caught, and a package-level function literal is attributed to the variable that holds it. A method named `Remove` on an unrelated value, the `delete` builtin, and `_test.go` files (unless `Config.IncludeTests` is set) are not. A function may opt in with `//deleteguard:allow <reason>` in its doc comment or body, and a package doc comment with that directive covers the whole file. Violations report `file:line:column`, the enclosing function, and the offending reference.

### File locking
`github.com/spf13/fileflow/lock` provides cross-process exclusive advisory file locking using `flock(2)` on Unix and `LockFileEx` on Windows. Never delete the lockfile while anyone may be using it. This package never does. On Unix, deleting a held lockfile lets a second process take the lock.

```go
import "github.com/spf13/fileflow/lock"

l, err := lock.Acquire(ctx, "/var/run/myapp/sync.lock")
if err != nil {
    log.Fatal(err)
}
defer func() { _ = l.Unlock() }()
```

Lockfiles are intentionally **never unlinked** on `Unlock`. On POSIX systems, removing a lockfile while another process waits on `flock` creates a mutual-exclusion race: the waiting process acquires the lock on the unlinked inode while a new process creates and locks a second inode at the same path. Leaving the zero-byte sentinel file in place ensures every contender locks the same inode across lock/unlock cycles. On Unix, each acquisition also checks that the locked descriptor still matches the live inode at the path and retries if an external actor unlinked or replaced it.

- `Acquire(ctx, path, opts...)` retries with bounded jittered backoff until acquired, a permanent error occurs, or `ctx` is done (zero leaked goroutines).
- `TryAcquire(path, opts...)` attempts once without blocking and returns an error matching `lock.ErrLocked` when held.
- `Unlock()` is idempotent, safe for concurrent callers, and guarantees the OS lock is released before returning.
- Symlinks, directories, FIFOs, and other non-regular files are rejected with an error matching `fs.ErrInvalid`; handles are marked close-on-exec (and non-inheritable on Windows) so child processes never inherit held locks.
- Options: `WithFileMode` (default `0600`, ignored on Windows), `WithDirMode` (default `0755`), `WithNoCreateDirs`, and `WithBackoff(initial, max)`.

### Replace
Use `Replace` when updating a canonical file such as `config.toml`, where a conflict-suffixed filename would leave readers using the old content. This is a move: on success the source is consumed and the returned path is exactly `dst`, including when creating the destination for the first time.

```go
// Write, sync, and close stagedPath before publishing it.
flow := fileflow.Flow{NoCreateDirs: true}
finalPath, err := flow.Replace(stagedPath, "config.toml")
if err != nil {
    log.Fatal(err)
}
fmt.Println("Published:", finalPath)
```

`Flow.Replace` respects `DirMode` and `NoCreateDirs`; `FindAvailableName` is ignored. The source must be a regular file and the destination must not be directory-shaped (empty, trailing separator, `.` or `..`); invalid sources or destinations return an error matching `fs.ErrInvalid`. A destination symlink is replaced, not followed. Paths identifying the same file return `ErrSameFile`, leaving it untouched.

Before publication, failure preserves the existing destination and source and cleans up destination-side staging. If a cross-filesystem publication succeeds but source removal fails, the returned path is `dst` together with `*ErrFailedRemovingOriginal`; the new destination is already committed.

### ReplaceBytes and ReplaceFunc
`ReplaceBytes` and `ReplaceFunc` are the content-writing forms of `Replace`: they publish new bytes at exactly `dst` without a staged source file. `ReplaceFunc` streams the content through your writer instead of holding it in memory.

```go
if err := fileflow.ReplaceBytes("config.toml", cfg, 0640); err != nil {
    log.Fatal(err)
}

err := flow.ReplaceFunc("config.toml", 0640, func(w io.Writer) error {
    _, err := io.Copy(w, reader)
    return err
})
```

The content goes to a temporary file created with mode `0600` in `dst`'s directory, is chmod-ed to `perm`, synced, closed, and only then renamed onto `dst`, so a crash after the sync cannot publish the staging mode; the directory is synced once the rename succeeds (a no-op on Windows). The destination therefore never exists with the staging mode or partial content, and an interrupted write leaves the old file intact. On an error the staging file is removed. If the process is killed or the machine stops before the rename, dst is unchanged and a `.fileflow-*` file can stay in its directory. Errors wrap the underlying cause for `errors.Is`. If `dst` is a symlink, the link itself is replaced and its target is untouched. On Windows the rename overwrites an existing file (`MoveFileEx` with `MOVEFILE_REPLACE_EXISTING`) and `perm` only controls the read-only attribute. `Flow.ReplaceBytes` and `Flow.ReplaceFunc` respect `DirMode` and `NoCreateDirs`.

### Exists
Reports whether an accessible entry other than a directory exists at the specified path, following symlinks. It returns false for directories, missing paths, and dangling symlinks.

```go
exists := fileflow.Exists("path/to/file.txt")
if exists {
    fmt.Println("File exists.")
}
```

### Equal
Compares two files byte by byte to check if they are identical.

```go
identical, err := fileflow.Equal("file1.txt", "file2.txt")
if err != nil {
    log.Fatal(err)
}
if identical {
    fmt.Println("Files are identical.")
}
```

### FindAvailableName
FileFlow provides four naming strategies for handling conflicts. The default preserves the complete requested name before appending a counter; the continuation strategy treats a trailing `-N` as an existing counter. FileFlow cannot know whether trailing digits are a counter or meaningful data, so choose the behavior that fits your filenames.

#### FindAvailableNameInc (Default)
The default implementation always appends `-1`, `-2`, and so on. It tries up to 100 candidates, then returns `ErrMaxAttemptsReached`. Existing numeric endings are preserved, the suffix goes before the last extension only, and a leading dot belongs to the name:
- For "document.txt", generates "document-1.txt", "document-2.txt", etc.
- For "report-2024.txt", generates "report-2024-1.txt", not "report-1.txt".
- For "file-1.txt", generates "file-1-1.txt".
- For "archive.tar.gz", generates "archive.tar-1.gz".
- For ".bashrc", generates ".bashrc-1"; for ".config.json", ".config-1.json".

#### FindAvailableNameCont
This implementation treats a trailing `-N` suffix as a counter and continues from `N+1`. If "file-1.txt", "file-2.txt", and "file-3.txt" exist, requesting "file-1.txt" yields "file-4.txt". A name without a trailing `-N` behaves like `FindAvailableNameInc`.

This is useful for downloaded files: if one batch contains "file-1.txt", "file-2.txt", and "file-3.txt", a second batch can land as "file-4.txt", "file-5.txt", and "file-6.txt" instead of "file-1-1.txt", "file-2-1.txt", and "file-3-1.txt".

Do not use this strategy when filenames end in meaningful digits. For example, "report-2024.txt" would continue as "report-2025.txt".

#### FindAvailableNameAuto
This implementation picks between the two strategies by inspecting the trailing digits. A trailing `-N` counter of one or two digits is continued like `FindAvailableNameCont`, while three or more trailing digits (years, zero-padded sequence numbers) are treated as meaningful and preserved like `FindAvailableNameInc`.
- For "file-1.txt" when "file-1.txt" through "file-3.txt" exist, yields "file-4.txt".
- For "report-2024.txt", yields "report-2024-1.txt", not "report-2025.txt".

#### FindAvailableNameTS
An alternative implementation that appends one nanosecond-precision timestamp using the format `20060102-150405.000000000`:
- For "document.txt", generates a name such as "document-20230615-143022.123456789.txt".

If that exact timestamped candidate already exists, it falls back to `FindAvailableNameInc` on the candidate.

You can customize the naming strategy by providing your own implementation:

```go
// Example of a custom naming strategy that adds a random suffix
func customNamingStrategy(baseName string) (string, error) {
    ext := filepath.Ext(baseName)
    nameWOExt := baseName[:len(baseName)-len(ext)]

    // Generate a random 6-character string
    const charset = "abcdefghijklmnopqrstuvwxyz0123456789"
    suffix := make([]byte, 6)
    for i := range suffix {
        suffix[i] = charset[rand.Intn(len(charset))]
    }

    newName := fmt.Sprintf("%s-%s%s", nameWOExt, string(suffix), ext)
    // Any existing entry (file, directory, symlink) makes a name unavailable.
    if _, err := os.Lstat(newName); errors.Is(err, fs.ErrNotExist) {
        return newName, nil
    }
    return "", fileflow.ErrMaxAttemptsReached
}

f := fileflow.Flow{FindAvailableName: customNamingStrategy}
finalPath, err := f.Move("source.txt", "destination.txt")
```

### Configuration with Flow

`Flow` provides per-instance configuration for file operations:

```go
type Flow struct {
    FindAvailableName      func(string) (string, error)
    DirMode                fs.FileMode
    NoCreateDirs           bool
    AllowOverwriteFallback bool
    NoPreserveTimes        bool
    Progress               func(done, total int64)
    Verify                 bool
}
```

On disks without a safe rename, `AllowOverwriteFallback` reserves the destination name with an empty file and renames over it. Another program's file can still be overwritten in between; see [`RenameReserved`](https://pkg.go.dev/github.com/spf13/fileflow#RenameReserved).

The zero value is ready to use. A nil `FindAvailableName` uses `FindAvailableNameInc`, and a zero `DirMode` uses `0755`. `Flow` has `Move`, `MoveContext`, `Rename`, `Copy`, `CopyContext`, `Replace`, `ReplaceBytes`, and `ReplaceFunc` methods with the same signatures and behavior as the package-level functions, plus `CopyResult`, `MoveResult`, and `CopyExclusive` (Flow-only, since `Verify` is off in the zero value and `CopyExclusive` is the no-rename path); `Replace` ignores the naming strategy and deliberately overwrites the exact destination.

FileFlow creates missing destination directories by default — a deliberate departure from `os.Rename` and OS defaults, which fail when the directory doesn't exist. Set `NoCreateDirs: true` to get standard-library behavior: operations then fail with the underlying `fs.ErrNotExist` instead of creating the directory. This is useful when, for example, the destination is a mount point that must already exist, so files can't be written to an accidentally-created directory on the wrong volume.

Copies preserve the source's modification and access times by default: `Copy`, and `Move`/`Replace` across filesystems, set the destination's times to the source's (same-filesystem renames keep them anyway, since no copy happens). Preservation is best-effort: errors setting times are ignored, and precision is limited by the destination filesystem (FAT: 2 s mtime, date-only atime; exFAT: 10 ms). Set `NoPreserveTimes: true` to leave copies with the time of the copy. This default is the one zero-value behavior change introduced with this field; earlier releases left copies with copy-time timestamps.

Configure a `Flow` before first use; do not mutate it concurrently with calls to its methods.

```go
f := fileflow.Flow{
    FindAvailableName: fileflow.FindAvailableNameCont,
    DirMode:           0700,
}

finalPath, err := f.Move("source.txt", "destination.txt")
if err != nil {
    log.Fatal(err)
}
fmt.Println("File moved to:", finalPath)
```

The package-level `Move`, `MoveContext`, `Rename`, `Copy`, `CopyContext`, `Replace`, `ReplaceBytes`, and `ReplaceFunc` functions remain available for simple usage and use the zero-value defaults. Per-instance `Flow` configuration replaces the mutable package globals from earlier versions; this is a breaking change.

The maximum number of incrementing candidates is an internal constant of 100 and is not configurable.

## Error Handling
The package exposes sentinel errors for `errors.Is`:

* `ErrSameFile`: The source and destination refer to the same underlying file, including through different paths, two prefixes to one folder, and two mounts of one share, or are spellings that cannot be shown to be different entries on a filesystem whose inode numbers do not identify a file (network shares, and names that fold to one name on a case-sensitive share). Identical files at the same relative path on two different shares are both kept. The source is kept.
* `ErrMaxAttemptsReached`: A naming strategy found no free candidate (the counter strategies try 100), or `Move`, `Copy`, or `Rename` lost the race for a chosen name 100 times in a row.
* `ErrDigestMismatch`: With `Flow.Verify`, the synced copy did not read back with the source's SHA-256 digest. Nothing was published and the source is intact. `CopyExclusive` returns it too and leaves `dst` in place.
* `ErrContentMismatch`: A destination was not a distinct, regular, unchanged, byte-identical copy, or a path changed while being proven, or it cannot be shown to be a separate entry from the source (including the same file through two mounts of one share). The original is kept.
* `ErrNotRemoved`: A source was fully proven, but the filesystem refused to delete it.
* `ErrNoReplaceUnsupported`: A rename was refused because the destination's filesystem has neither an atomic no-replace rename nor hard links. Nothing was changed. The underlying link error stays matchable.
* `ErrRenameUncertain`: A rename failed after the destination name was, or may have been, created. It may or may not have been applied, and an empty file may be left at the destination. Look at both paths before removing or retrying anything. The system error is in the message but is not wrapped.

It also exposes structured errors for `errors.As`; both unwrap their underlying cause:

* `ErrFailedRemovingOriginal`: The destination is in place but the original was kept, because it could not be removed or because it changed. Exposes `File` (the kept original) and `Err` (the failed remove, or the proof that `File` changed since it was read). If the error matches `ErrContentMismatch`, `File` may hold newer content than the destination: do not delete it.
* `ErrFailedMovingFile`: Indicates failure to rename a file from the source to the destination, including a missing source (matches `fs.ErrNotExist`), a non-regular source, and a destination shaped like a directory (both match `fs.ErrInvalid`). Exposes `Src`, `Dst`, and `Err`.

## Example

```go
package main

import (
    "fmt"
    "log"
    "github.com/spf13/fileflow"
)

func main() {
    src := "example.txt"
    dst := "new_location/example.txt"

    movedFile, err := fileflow.Move(src, dst)
    if err != nil {
        log.Fatalf("Failed to move file: %v", err)
    }

    fmt.Printf("File successfully moved to %s\n", movedFile)
}
```

## Works together · spf13 Go ecosystem

| Project | What it gives you |
| --- | --- |
| [Cobra](https://cobra.dev) | CLI framework: commands, flags, and shell completions |
| [Viper](https://viper.spf13.com) | Configuration from files, environment, flags, and remote stores |
| [pflag](https://pflag.spf13.com) | POSIX/GNU-style `--long` and `-s` flags, a drop-in `flag` replacement |
| [Afero](https://afero.spf13.com) | Filesystem abstraction that makes file code testable |
| [FileFlow](https://fileflow.spf13.com) | Safe, atomic move, copy, and replace primitives (this repo) |
| [Pathologize](https://pathologize.spf13.com) | Safe file names and paths from untrusted input, on every OS |
| [Molt](https://molt.spf13.com) | Signed self-updates for Go programs |

## License

This package is open-source and available under the Apache 2.0 License.

---

<p align="center">
  <a href="https://fileflow.spf13.com">fileflow.spf13.com</a> ·
  <a href="https://github.com/sponsors/spf13">Sponsor FileFlow</a>
</p>
