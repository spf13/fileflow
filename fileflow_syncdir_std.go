//go:build darwin || (!unix && !windows)

package fileflow

import "os"

// syncDir fsyncs the directory at dir to ensure a newly created or
// renamed entry is durable on storage. On macOS (*os.File).Sync issues
// F_FULLFSYNC (with an fsync fallback where F_FULLFSYNC is unsupported),
// which is what makes a rename durable; plain fsync does not flush the
// drive cache. On platforms without directory fsync the call fails with one
// of the errors isIgnorableSyncErr ignores, so a good write is not failed.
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
