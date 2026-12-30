//go:build linux

package fileflow

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Magic numbers of the filesystems whose inode numbers come from a server or a
// protocol rather than a local disk, so they cannot show two names apart.
const (
	smb2Magic  = 0xfe534d42
	smbMagic   = 0x517b
	cifsMagic  = 0xff534d42
	nfsMagic   = 0x6969
	fuseMagic  = 0x65735546 // sshfs and other FUSE filesystems
	afsMagic   = 0x5346414f
	ninePMagic = 0x01021997
)

// identityWeak reports whether the filesystem holding path reports device and
// inode numbers that cannot be trusted to tell two directory entries apart.
// Local filesystems keep real inode numbers, where an NFC and an NFD name are
// two distinct files and must stay distinct; network filesystems may derive
// them from names.
func identityWeak(path string) identityState {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		// Unknown filesystem: prefer keeping a source over deleting it.
		return identityStateUnknown
	}
	switch uint32(st.Type) {
	case smb2Magic, smbMagic, cifsMagic, nfsMagic, fuseMagic, afsMagic, ninePMagic:
		return identityStateUnusable
	}
	return identityStateUsable
}

// identityUsable reports whether path's file identifiers can be trusted. Unix
// filesystems keep their own device and inode numbers, so they are used as is.
func identityUsable(string) identityState {
	return identityStateUsable
}

// identityUsableFile probes f's file identifiers for snapshot and entry
// matching. Unix filesystems keep their own device and inode numbers, so they
// are used as is.
func identityUsableFile(*os.File) (bool, identityState) {
	return true, identityStateUsable
}

// settleFileID has nothing to do off Windows: the identifier already belongs
// to the stat.
func settleFileID(os.FileInfo) {}

// weakFromUsable completes path's weak classification off Windows, where
// identityWeak is independent of the inode numbers.
func weakFromUsable(path string, _ identityState) identityState {
	return identityWeakFunc(path)
}

// expandEntryPath resolves no aliases off Windows; path is returned as given.
func expandEntryPath(path string) string {
	return path
}

// entryLocations locates src and dst within their own filesystems, reading the
// mount table once.
func entryLocations(src, dst string) (entryLocation, entryLocation, bool) {
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return entryLocation{}, entryLocation{}, false
	}
	a, ok := mountRelative(src, mountinfo)
	if !ok {
		return entryLocation{}, entryLocation{}, false
	}
	b, ok := mountRelative(dst, mountinfo)
	if !ok {
		return entryLocation{}, entryLocation{}, false
	}
	return a, b, true
}

// mountRelative returns path's device and its folded position from that device's
// root. The position comes from the mount table's root field, so the source of a
// bind mount of a subdirectory and the bind mount itself have one position.
func mountRelative(path string, mountinfo []byte) (entryLocation, bool) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return entryLocation{}, false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return entryLocation{}, false
	}
	resolved = filepath.Clean(resolved)

	var st unix.Stat_t
	if err := unix.Stat(resolved, &st); err != nil {
		return entryLocation{}, false
	}
	mountPoint, root, ok := deepestMount(resolved, mountinfo)
	if !ok {
		return entryLocation{}, false
	}
	suffix := strings.TrimPrefix(resolved, mountPoint)
	return entryLocation{
		fs:  strconv.FormatUint(uint64(st.Dev), 10),
		rel: foldRel(filepath.Join(root, suffix)),
	}, true
}

// deepestMount returns the mount point and the filesystem root of the mount
// holding path: the longest mount point that prefixes it, and the path's
// position within the filesystem that mount exposes.
func deepestMount(path string, mountinfo []byte) (mountPoint, root string, ok bool) {
	for _, line := range strings.Split(string(mountinfo), "\n") {
		// Fields are space-separated; spaces inside them are escaped as \040,
		// so a plain split is safe.
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		point := unescapeMount(fields[4])
		if point != "/" && point != path && !strings.HasPrefix(path, point+"/") {
			continue
		}
		// Equal-length points are one path mounted over another: the last line
		// is the top of the stack, the mount that holds the file.
		if !ok || len(point) >= len(mountPoint) {
			mountPoint, root, ok = point, unescapeMount(fields[3]), true
		}
	}
	return mountPoint, root, ok
}

// unescapeMount reverses the octal escapes the kernel uses in mountinfo for
// space, tab, newline, and backslash.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
