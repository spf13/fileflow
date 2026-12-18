//go:build unix && !darwin

package fileflow

import "golang.org/x/sys/unix"

// openRetry opens path, retrying while the call is interrupted by a signal.
func openRetry(path string, flag int) (int, error) {
	for {
		fd, err := unix.Open(path, flag, 0)
		if !isEINTR(err) {
			return fd, err
		}
	}
}

// syncDir fsyncs the directory at dir to ensure a newly created or
// renamed entry is durable on storage. Errors EINVAL, EBADF, ENOTSUP,
// and EROFS are ignored (special filesystems that do not support fsync).
func syncDir(dir string) error {
	fd, err := openRetry(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	if err != nil {
		return nil
	}
	var syncErr error
	for {
		syncErr = unix.Fsync(fd)
		if !isEINTR(syncErr) {
			break
		}
	}
	// Close is not retried on EINTR: Linux closes the descriptor even when
	// close reports EINTR, so a retry could close an unrelated descriptor.
	_ = unix.Close(fd)
	if syncErr != nil && !isIgnorableSyncErr(syncErr) {
		return syncErr
	}
	return nil
}
