//go:build !windows

package fileflow

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
)

// TestRenameLink covers the link+remove fallback directly, since platforms
// with an atomic no-replace rename never reach it in normal operation.
func TestRenameLink(t *testing.T) {
	testRenameNoReplace(t, renameLink)
}

func TestIsIgnorableSyncErr(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"EINVAL", syscall.EINVAL, true},
		{"ENOTSUP", syscall.ENOTSUP, true},
		{"EROFS", syscall.EROFS, true},
		{"ENOSYS", syscall.ENOSYS, true},
		{"EBADF", syscall.EBADF, true},
		{"wrapped EINVAL", fmt.Errorf("syncing directory: %w", syscall.EINVAL), true},
		{"wrapped EROFS", fmt.Errorf("syncing directory: %w", syscall.EROFS), true},
		{"EIO", syscall.EIO, false},
		{"ENOSPC", syscall.ENOSPC, false},
		{"other", errors.New("other"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isIgnorableSyncErr(tt.err); got != tt.want {
				t.Errorf("isIgnorableSyncErr(%v) = %v; want %v", tt.err, got, tt.want)
			}
		})
	}
}
