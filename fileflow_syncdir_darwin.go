//go:build darwin

package fileflow

import "os"

// syncDir fsyncs the directory at dir to ensure a newly created or
// renamed entry is durable on storage. On macOS (*os.File).Sync issues
// F_FULLFSYNC (with an fsync fallback where F_FULLFSYNC is unsupported),
// which is what makes a rename durable; plain fsync does not flush the
// drive cache. Errors EINVAL, EBADF, ENOTSUP, and EROFS are ignored
// (special filesystems that do not support fsync).
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	if err := f.Sync(); err != nil && !isIgnorableSyncErr(err) {
		return err
	}
	return nil
}
