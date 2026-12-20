//go:build unix && !darwin

package fileflow

import "golang.org/x/sys/unix"

// syncDir fsyncs the directory at dir to ensure a newly created or
// renamed entry is durable on storage. Errors EINVAL, EBADF, ENOTSUP,
// EROFS, and ENOSYS are ignored (filesystems that do not support fsync).
func syncDir(dir string) error {
	var fd int
	var err error
	for {
		fd, err = unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if !isEINTR(err) {
			break
		}
	}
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
