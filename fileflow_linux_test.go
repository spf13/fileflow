//go:build linux

package fileflow

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const (
	unprivSrcEnv = "FILEFLOW_UNPRIV_SRC"
	unprivDstEnv = "FILEFLOW_UNPRIV_DST"
)

// TestRenameNoReplaceUnprivileged runs renameNoReplace in a helper process
// as nobody, where Linux link restrictions apply, and checks that the rename
// is all-or-nothing: it never overwrites dst and never leaves dst as a hard
// link to a source it failed to remove.
func TestRenameNoReplaceUnprivileged(t *testing.T) {
	if src := os.Getenv(unprivSrcEnv); src != "" {
		err := renameNoReplace(src, os.Getenv(unprivDstEnv), false)
		fmt.Printf("exist=%v err=%v\n", errors.Is(err, fs.ErrExist), err)
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root to run a helper process as an unprivileged user")
	}

	t.Run("link not permitted", func(t *testing.T) {
		// With fs.protected_hardlinks=1, nobody may not link a file it can
		// only read, so link fails with EPERM.
		if b, err := os.ReadFile("/proc/sys/fs/protected_hardlinks"); err != nil || strings.TrimSpace(string(b)) != "1" {
			t.Skip("fs.protected_hardlinks is not enabled")
		}
		dir := unprivilegedDir(t)
		src := writeOwned(t, filepath.Join(dir, "src"), "new", 0644)
		dst := writeOwned(t, filepath.Join(dir, "dst"), "precious", 0644)
		out := runUnprivileged(t, dir, src, dst)
		assertContent(t, dst, "precious")
		assertContent(t, src, "new")
		if !strings.Contains(out, "exist=true") {
			t.Fatalf("want fs.ErrExist; helper output:\n%s", out)
		}
	})

	t.Run("source not removable", func(t *testing.T) {
		// nobody may link a world-writable file but, in a sticky directory,
		// may not remove it. A link+remove rename would leave dst as a hard
		// link to someone else's file.
		dir := unprivilegedDir(t)
		sticky := filepath.Join(dir, "sticky")
		if err := os.Mkdir(sticky, 0777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(sticky, 0777|os.ModeSticky); err != nil {
			t.Fatal(err)
		}
		src := writeOwned(t, filepath.Join(sticky, "src"), "theirs", 0666)
		dst := filepath.Join(dir, "dst")
		out := runUnprivileged(t, dir, src, dst)
		if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("failed rename left %s behind (%v); helper output:\n%s", dst, err, out)
		}
		assertContent(t, src, "theirs")
		if strings.Contains(out, "err=<nil>") {
			t.Fatalf("want an error; helper output:\n%s", out)
		}
	})
}

// unprivilegedDir returns a temporary directory the nobody user can write to.
// The parent only needs traverse permission (0711), and its original mode is
// restored so the helper cannot leave the test's temp directory altered.
func unprivilegedDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	parent := filepath.Dir(dir)
	info, err := os.Stat(parent)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0711); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(parent, info.Mode().Perm()|info.Mode()&os.ModeSticky); err != nil {
			t.Errorf("restoring %s mode: %v", parent, err)
		}
	})
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeOwned writes a file owned by a uid that is neither root nor nobody.
func writeOwned(t *testing.T, path, data string, mode fs.FileMode) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(path, 12345, 12345); err != nil {
		t.Fatal(err)
	}
	return path
}

// runUnprivileged runs renameNoReplace(src, dst) as nobody using a copy of
// the test binary placed in dir, and returns the helper's output.
func runUnprivileged(t *testing.T, dir, src, dst string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(dir, "helper.test")
	if err := os.WriteFile(helper, bin, 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(helper, "-test.run=^TestRenameNoReplaceUnprivileged$")
	cmd.Env = append(os.Environ(), unprivSrcEnv+"="+src, unprivDstEnv+"="+dst)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		// The helper never ran: noexec or unreachable temp dir, or uid
		// 65534 unavailable (e.g. in a user namespace).
		t.Skipf("cannot run helper as nobody: %v", err)
	}
	if err != nil {
		t.Fatalf("helper failed: %v\n%s", err, out)
	}
	return string(out)
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	if got, err := os.ReadFile(path); err != nil || string(got) != want {
		t.Fatalf("%s = %q, %v; want %q", path, got, err, want)
	}
}

// TestNormalizationSpellingsStayDistinct guards the Linux case: an NFC and an
// NFD name are two real files, so one may be deduplicated against the other
// when the bytes match. Only a share-like filesystem that identifies the two
// spellings as one file must refuse.
func TestNormalizationSpellingsStayDistinct(t *testing.T) {
	dir := t.TempDir()
	composed := filepath.Join(dir, "caf\u00e9.txt")
	decomposed := filepath.Join(dir, "cafe\u0301.txt")
	data := []byte("two real files")
	for _, p := range []string{composed, decomposed} {
		if err := os.WriteFile(p, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	a, err := os.Lstat(composed)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Lstat(decomposed)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(a, b) {
		t.Skip("filesystem identifies the two spellings as one file")
	}

	final, err := Move(composed, decomposed)
	if err != nil {
		t.Fatalf("Move() error = %v; want nil", err)
	}
	if final != decomposed {
		t.Errorf("Move() = %q; want %q", final, decomposed)
	}
	assertGone(t, composed)
	assertContents(t, decomposed, data)
}

func TestDeepestMount(t *testing.T) {
	// A bind mount of /tmp/x/one at /tmp/x/two: the mount's root field carries
	// the position of the bind source within its filesystem.
	mountinfo := []byte(
		"100 1 0:50 / / rw - overlay overlay rw\n" +
			"200 100 252:6 /tmp/x/one /tmp/x/two rw - ext4 /dev/sdb rw\n" +
			"300 100 252:7 /dir\\040with\\040space /mnt/space rw - ext4 /dev/sdc rw\n" +
			"400 100 252:8 /base /mnt/stack rw - ext4 /dev/sdd rw\n" +
			"500 400 252:9 /top /mnt/stack rw - ext4 /dev/sde rw\n" +
			"600 100 252:10 /back\\134slash /mnt/bs rw - ext4 /dev/sdf rw\n")

	tests := []struct {
		path, point, root string
	}{
		{"/tmp/x/one/f.txt", "/", "/"},
		{"/tmp/x/two/f.txt", "/tmp/x/two", "/tmp/x/one"},
		{"/mnt/space/f.txt", "/mnt/space", "/dir with space"},
		// Stacked mounts at one point: the last line is the top.
		{"/mnt/stack/f.txt", "/mnt/stack", "/top"},
		{"/mnt/bs/f.txt", "/mnt/bs", `/back\slash`},
	}
	for _, tt := range tests {
		point, root, ok := deepestMount(tt.path, mountinfo)
		if !ok || point != tt.point || root != tt.root {
			t.Errorf("deepestMount(%q) = %q, %q, %v; want %q, %q, true",
				tt.path, point, root, ok, tt.point, tt.root)
		}
	}
	if _, _, ok := deepestMount("/nowhere/f", []byte("garbage\n")); ok {
		t.Error("deepestMount matched a malformed table")
	}
}

// TestMountRelativeTwoMounts checks the positions mountRelative builds for one
// share reached through two mounts, with the mount table supplied: a mount of
// the share's root exposes the file at "photos/a.jpg" and a mount of the photos
// folder at "a.jpg", so the two positions must name one file.
func TestMountRelativeTwoMounts(t *testing.T) {
	root := t.TempDir()
	shareRoot := filepath.Join(root, "A")
	photos := filepath.Join(root, "B")
	bindPhotos := filepath.Join(root, "C")
	for _, p := range []string{filepath.Join(shareRoot, "photos"), photos, bindPhotos} {
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
	}
	viaRoot := filepath.Join(shareRoot, "photos", "a.jpg")
	viaPhotos := filepath.Join(photos, "a.jpg")
	viaBind := filepath.Join(bindPhotos, "a.jpg")
	for _, p := range []string{viaRoot, viaPhotos, viaBind} {
		if err := os.WriteFile(p, []byte("only copy"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// Spaces inside mount fields are escaped as \040.
	escape := func(p string) string { return strings.ReplaceAll(p, " ", `\040`) }
	mountinfo := []byte("1 1 0:1 / / rw - ext4 /dev/root rw\n" +
		"2 1 0:2 / " + escape(shareRoot) + " rw - nfs 10.0.0.1:/share rw\n" +
		"3 1 0:3 / " + escape(photos) + " rw - nfs 10.0.0.1:/share rw\n" +
		// A bind mount of the photos folder carries it as the mount's root.
		"4 1 0:4 /photos " + escape(bindPhotos) + " rw - ext4 /dev/sda rw\n")

	atRoot, ok := mountRelative(viaRoot, mountinfo)
	if !ok {
		t.Fatal("mountRelative could not locate the mount of the share's root")
	}
	atPhotos, ok := mountRelative(viaPhotos, mountinfo)
	if !ok {
		t.Fatal("mountRelative could not locate the mount of the photos folder")
	}
	atBind, ok := mountRelative(viaBind, mountinfo)
	if !ok {
		t.Fatal("mountRelative could not locate the bind mount")
	}
	if atRoot.rel != "photos/a.jpg" || atPhotos.rel != "a.jpg" {
		t.Errorf("positions = %q, %q; want %q, %q", atRoot.rel, atPhotos.rel, "photos/a.jpg", "a.jpg")
	}
	if atBind.rel != atRoot.rel {
		t.Errorf("bind mount position = %q; want %q", atBind.rel, atRoot.rel)
	}
	if !positionSuffix(atRoot.rel, atPhotos.rel) {
		t.Errorf("positionSuffix(%q, %q) = false; want true", atRoot.rel, atPhotos.rel)
	}
}

func TestUnescapeMount(t *testing.T) {
	// One pass: the kernel escapes a backslash as \134, so a name holding a
	// backslash followed by "134" arrives as \134134 and decodes once.
	tests := map[string]string{
		"/mnt/plain":            "/mnt/plain",
		`/dir\040with\040space`: "/dir with space",
		`/back\134slash`:        `/back\slash`,
		`/lit\134134x`:          `/lit\134x`,
	}
	for in, want := range tests {
		if got := unescapeMount(in); got != want {
			t.Errorf("unescapeMount(%q) = %q; want %q", in, got, want)
		}
	}
}
