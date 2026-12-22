package fileflow

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// testHookReplaceSync, when non-nil, replaces the temporary file's Sync call.
// It is set only by tests to exercise sync failures; it runs after the staging
// mode has been applied.
var testHookReplaceSync func(*os.File) error

// testHookReplaceRename, when non-nil, is called with the staging file's path
// and the destination after the file is closed and synced and before the
// rename. A non-nil error aborts the replacement.
var testHookReplaceRename func(tmpName, dst string) error

// testHookReplaceSyncDir, when non-nil, replaces the parent-directory sync
// after a successful rename. It is set only by tests to exercise a sync
// failure that returns an error while the new content is already published.
var testHookReplaceSyncDir func(dir string) error

// ReplaceBytes writes data to exactly dst, atomically replacing any existing
// file there. It is the content-writing counterpart of [Replace]: nothing is
// read from an existing destination, and no suffixed name is ever chosen.
//
// The content is written to a temporary file created with mode 0600 in dst's
// directory, chmod-ed to perm, synced, closed, and only then renamed onto dst,
// so the destination is never briefly readable with staging-file permissions or
// partial content, a crash after the sync cannot publish the staging mode, and
// a mid-write crash leaves the old file intact. The directory is synced after
// the rename (a no-op on Windows, which cannot sync a directory). If dst is a
// symlink, the link itself is replaced, never the file it points to. On
// Windows the rename overwrites an existing file via
// MoveFileEx(MOVEFILE_REPLACE_EXISTING), and perm only controls the read-only
// attribute. A refused replace is retried there for up to about two seconds,
// because the file may only be in use. Missing permission looks the same, so it
// also takes that long to fail.
//
// Missing parent directories are created according to [Flow.NoCreateDirs] and
// [Flow.DirMode]. On an error the staging file is removed. If the process is
// killed or the machine stops before the rename, dst is unchanged and a
// .fileflow-* file can stay in its directory. Errors wrap the underlying
// cause, so errors.Is(err, fs.ErrPermission) and friends work. A failure to sync
// the directory after a successful rename returns an error even though the new
// content is already published.
func ReplaceBytes(dst string, data []byte, perm fs.FileMode) error {
	var f Flow
	return f.ReplaceBytes(dst, data, perm)
}

// ReplaceBytes writes data to exactly dst with the semantics of [ReplaceBytes].
func (f *Flow) ReplaceBytes(dst string, data []byte, perm fs.FileMode) error {
	return f.ReplaceFunc(dst, perm, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

// ReplaceFunc writes to dst with the semantics of [ReplaceBytes], streaming the
// content through write instead of holding it in memory. write is called once
// with the staging file; an error from it aborts the replacement and leaves dst
// untouched. On an error the staging file is removed; if the process is killed
// or the machine stops before the rename, dst is unchanged and a .fileflow-*
// file can stay in its directory.
func ReplaceFunc(dst string, perm fs.FileMode, write func(io.Writer) error) error {
	var f Flow
	return f.ReplaceFunc(dst, perm, write)
}

// ReplaceFunc writes to dst with the semantics of [ReplaceFunc].
func (f *Flow) ReplaceFunc(dst string, perm fs.FileMode, write func(io.Writer) error) error {
	if write == nil || !isFilePath(dst) {
		return &os.PathError{Op: "replace", Path: dst, Err: fs.ErrInvalid}
	}
	if err := f.ensureDir(dst); err != nil {
		return &os.PathError{Op: "replace", Path: dst, Err: err}
	}

	// CreateTemp uses mode 0600, so secrets are never briefly readable by
	// others, and readers of dst never see partial content: only the rename
	// makes the new bytes visible.
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".fileflow-*")
	if err != nil {
		return &os.PathError{Op: "replace", Path: dst, Err: err}
	}
	tmpName := tmp.Name()
	published := false
	defer func() {
		if !published {
			_ = tmp.Close()
			removeTemp(tmpName)
		}
	}()

	if err := write(tmp); err != nil {
		return &os.PathError{Op: "replace", Path: dst, Err: err}
	}

	// Permission is set on the open file before the sync so the fsync records
	// the mode too, and before the rename so the published path never exists
	// with the staging mode. A read-only perm denies reopening the file by
	// path, so nothing after this point writes through tmpName.
	if err := tmp.Chmod(perm); err != nil {
		return &os.PathError{Op: "replace", Path: dst, Err: err}
	}

	sync := tmp.Sync
	if testHookReplaceSync != nil {
		sync = func() error { return testHookReplaceSync(tmp) }
	}
	if err := sync(); err != nil {
		return &os.PathError{Op: "replace", Path: dst, Err: err}
	}
	if err := tmp.Close(); err != nil {
		return &os.PathError{Op: "replace", Path: dst, Err: err}
	}

	if testHookReplaceRename != nil {
		if err := testHookReplaceRename(tmpName, dst); err != nil {
			return &os.PathError{Op: "replace", Path: dst, Err: err}
		}
	}
	if err := renameReplace(tmpName, dst); err != nil {
		return &os.PathError{Op: "replace", Path: dst, Err: err}
	}
	published = true

	dir := filepath.Dir(dst)
	syncParent := syncDir
	if testHookReplaceSyncDir != nil {
		syncParent = func(string) error { return testHookReplaceSyncDir(dir) }
	}
	if err := syncParent(dir); err != nil {
		return &os.PathError{Op: "replace", Path: dst, Err: err}
	}
	return nil
}
