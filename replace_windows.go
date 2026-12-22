//go:build windows

package fileflow

import (
	"errors"
	"math/rand/v2"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

// replaceRetryBudget bounds how long a refused replace is retried, because
// another process may have src or dst open. Go's own tools wait about this long
// for the same reason (cmd/internal/robustio).
const replaceRetryBudget = 2 * time.Second

// replaceRetryMaxPause caps the growing pause, so a released file is noticed
// quickly and one long pause cannot use up the budget.
const replaceRetryMaxPause = 100 * time.Millisecond

// renameReplace intentionally replaces dst, but never enables cross-volume copy:
// the caller stages cross-volume content before publishing it atomically.
func renameReplace(src, dst string) error {
	linkErr := func(err error) error {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: err}
	}
	from, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return linkErr(err)
	}
	to, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return linkErr(err)
	}
	flags := uint32(windows.MOVEFILE_REPLACE_EXISTING | windows.MOVEFILE_WRITE_THROUGH)
	deadline := time.Now().Add(replaceRetryBudget)
	for pause := time.Millisecond; ; {
		err := windows.MoveFileEx(from, to, flags)
		if err == nil {
			return nil
		}
		// A read-only or directory destination, and a source that is gone, are
		// refused at once: waiting cannot change them.
		if !replaceBusy(err) || dstBlocksReplace(dst) {
			return linkErr(err)
		}
		if time.Now().Add(pause).After(deadline) {
			return linkErr(err)
		}
		time.Sleep(pause)
		pause = min(pause+time.Duration(rand.Int64N(int64(pause))), replaceRetryMaxPause)
	}
}

// replaceBusy reports whether err may mean that src or dst is in use. Access
// denied can also be permanent; Windows does not say which.
func replaceBusy(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}

// dstBlocksReplace reports whether dst itself makes the replace impossible: it
// is read-only, or it is a directory. It runs only after a try has already
// failed, so a replace that works costs no extra call.
func dstBlocksReplace(dst string) bool {
	info, err := os.Lstat(dst)
	return err == nil && (info.IsDir() || info.Mode().Perm()&0200 == 0)
}
