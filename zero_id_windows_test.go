//go:build windows

package fileflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// TestZeroIDShare is opt-in: set FILEFLOW_TEST_ZERO_ID to a directory on a
// writable share whose server reports unusable file identifiers (a zero or
// all-ones file index, or a zero volume serial for every file). Set
// FILEFLOW_TEST_ZERO_ID_ALIAS to a second spelling of that same directory (a
// mapped drive beside the UNC path) to check cross-representation identity. It
// skips on any other share. It creates its fixtures in a fresh directory under
// the share and removes only that directory.
func TestZeroIDShare(t *testing.T) {
	root := os.Getenv("FILEFLOW_TEST_ZERO_ID")
	if root == "" {
		t.Skip("FILEFLOW_TEST_ZERO_ID not set")
	}
	aliasRoot := os.Getenv("FILEFLOW_TEST_ZERO_ID_ALIAS")
	dir, err := os.MkdirTemp(root, "fileflow-zero-id-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Logf("removing share fixtures: %v", err)
		}
	})

	probe := filepath.Join(dir, "probe.xmp")
	if err := os.WriteFile(probe, []byte("probe"), 0666); err != nil {
		t.Fatal(err)
	}
	vol, idx, err := fileIdentity(probe)
	if err != nil {
		t.Fatal(err)
	}
	usable := usableFileID(vol, idx)
	if usable {
		t.Skipf("%s reports usable file identifiers (vol=%d index=%#x); nothing to test", root, vol, idx)
	}
	t.Logf("%s reports unusable file identifiers: vol=%d index=%#x", root, vol, idx)

	write := func(t *testing.T, path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0666); err != nil {
			t.Fatal(err)
		}
	}
	assertNoStaging := func(t *testing.T) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".fileflow-") {
				t.Errorf("staging file left behind: %s", e.Name())
			}
		}
	}
	assertSameFileErr := func(t *testing.T, op string, err error) {
		t.Helper()
		if !errors.Is(err, ErrSameFile) {
			t.Fatalf("%s error = %v; want %v", op, err, ErrSameFile)
		}
	}

	t.Run("Replace", func(t *testing.T) {
		t.Run("existing different content", func(t *testing.T) {
			src := filepath.Join(dir, "replace-src.tmp")
			dst := filepath.Join(dir, "replace-dst.xmp")
			write(t, src, "new sidecar")
			write(t, dst, "old sidecar")
			final, err := Replace(src, dst)
			if err != nil {
				t.Fatalf("Replace() error = %v; want success", err)
			}
			if final != dst {
				t.Errorf("Replace() = %q; want %q", final, dst)
			}
			assertContents(t, dst, []byte("new sidecar"))
			assertGone(t, src)
			assertNoStaging(t)
		})
		t.Run("missing destination", func(t *testing.T) {
			src := filepath.Join(dir, "replace-new-src.tmp")
			dst := filepath.Join(dir, "replace-new-dst.xmp")
			write(t, src, "created sidecar")
			if _, err := Replace(src, dst); err != nil {
				t.Fatalf("Replace() error = %v; want success", err)
			}
			assertContents(t, dst, []byte("created sidecar"))
			assertGone(t, src)
			assertNoStaging(t)
		})
		t.Run("same path", func(t *testing.T) {
			path := filepath.Join(dir, "replace-same.xmp")
			write(t, path, "only copy")
			_, err := Replace(path, path)
			assertSameFileErr(t, "Replace", err)
			assertContents(t, path, []byte("only copy"))
			assertNoStaging(t)
		})
		t.Run("case-different spelling", func(t *testing.T) {
			path := filepath.Join(dir, "replace-case.xmp")
			alias := filepath.Join(dir, "REPLACE-CASE.XMP")
			write(t, path, "only copy")
			if _, err := os.Stat(alias); err != nil {
				t.Skipf("server does not resolve a case-different spelling: %v", err)
			}
			_, err := Replace(alias, path)
			assertSameFileErr(t, "Replace", err)
			assertContents(t, path, []byte("only copy"))
			assertNoStaging(t)
		})
	})

	t.Run("Move", func(t *testing.T) {
		t.Run("missing destination", func(t *testing.T) {
			src := filepath.Join(dir, "move-new-src.bin")
			dst := filepath.Join(dir, "move-new-dst.bin")
			write(t, src, "payload")
			final, err := Move(src, dst)
			if err != nil {
				t.Fatalf("Move() error = %v; want success", err)
			}
			if final != dst {
				t.Errorf("Move() = %q; want %q", final, dst)
			}
			assertContents(t, dst, []byte("payload"))
			assertGone(t, src)
		})
		t.Run("existing different bytes", func(t *testing.T) {
			src := filepath.Join(dir, "move-diff-src.bin")
			dst := filepath.Join(dir, "move-diff-dst.bin")
			write(t, src, "source bytes")
			write(t, dst, "destination bytes")
			final, err := Move(src, dst)
			if err != nil {
				t.Fatalf("Move() error = %v; want success", err)
			}
			if final == dst {
				t.Fatalf("Move() = %q; want an available name beside %q", final, dst)
			}
			assertContents(t, dst, []byte("destination bytes"))
			assertContents(t, final, []byte("source bytes"))
			assertGone(t, src)
		})
		t.Run("existing identical bytes", func(t *testing.T) {
			src := filepath.Join(dir, "move-same-src.bin")
			dst := filepath.Join(dir, "move-same-dst.bin")
			write(t, src, "same bytes")
			write(t, dst, "same bytes")
			final, err := Move(src, dst)
			if err != nil {
				t.Fatalf("Move() error = %v; want success", err)
			}
			if final != dst {
				t.Errorf("Move() = %q; want %q", final, dst)
			}
			assertContents(t, dst, []byte("same bytes"))
			assertGone(t, src)
		})
		t.Run("same path", func(t *testing.T) {
			path := filepath.Join(dir, "move-samepath.bin")
			write(t, path, "only copy")
			_, err := Move(path, path)
			assertSameFileErr(t, "Move", err)
			assertContents(t, path, []byte("only copy"))
		})
		t.Run("case-different spelling", func(t *testing.T) {
			path := filepath.Join(dir, "move-case.bin")
			alias := filepath.Join(dir, "MOVE-CASE.BIN")
			write(t, path, "only copy")
			if _, err := os.Stat(alias); err != nil {
				t.Skipf("server does not resolve a case-different spelling: %v", err)
			}
			_, err := Move(alias, path)
			assertSameFileErr(t, "Move", err)
			assertContents(t, path, []byte("only copy"))
		})
	})

	t.Run("Rename", func(t *testing.T) {
		t.Run("existing different bytes", func(t *testing.T) {
			src := filepath.Join(dir, "rename-src.bin")
			dst := filepath.Join(dir, "rename-dst.bin")
			write(t, src, "rename source")
			write(t, dst, "rename destination")
			final, err := Rename(src, dst)
			if err != nil {
				t.Fatalf("Rename() error = %v; want success", err)
			}
			if final == dst {
				t.Fatalf("Rename() = %q; want an available name beside %q", final, dst)
			}
			assertContents(t, dst, []byte("rename destination"))
			assertContents(t, final, []byte("rename source"))
			assertGone(t, src)
		})
		t.Run("identical bytes", func(t *testing.T) {
			src := filepath.Join(dir, "rename-same-src.bin")
			dst := filepath.Join(dir, "rename-same-dst.bin")
			write(t, src, "same")
			write(t, dst, "same")
			if final, err := Rename(src, dst); err != nil || final != dst {
				t.Fatalf("Rename(identical) = %q, %v; want %q, nil", final, err, dst)
			}
			assertContents(t, dst, []byte("same"))
			assertGone(t, src)
		})
		t.Run("case-different spelling", func(t *testing.T) {
			path := filepath.Join(dir, "rename-case.bin")
			alias := filepath.Join(dir, "RENAME-CASE.BIN")
			write(t, path, "only copy")
			if _, err := os.Stat(alias); err != nil {
				t.Skipf("server does not resolve a case-different spelling: %v", err)
			}
			_, err := Rename(alias, path)
			assertSameFileErr(t, "Rename", err)
			assertContents(t, path, []byte("only copy"))
		})
	})

	t.Run("Copy", func(t *testing.T) {
		src := filepath.Join(dir, "copy-src.bin")
		dst := filepath.Join(dir, "copy-dst.bin")
		write(t, src, "copy source")
		write(t, dst, "copy destination")
		final, err := Copy(src, dst)
		if err != nil {
			t.Fatalf("Copy() error = %v; want success", err)
		}
		if final == dst {
			t.Fatalf("Copy() = %q; want an available name beside %q", final, dst)
		}
		assertContents(t, dst, []byte("copy destination"))
		assertContents(t, final, []byte("copy source"))
		assertContents(t, src, []byte("copy source"))

		_, err = Copy(src, src)
		assertSameFileErr(t, "Copy", err)
		assertContents(t, src, []byte("copy source"))
	})

	t.Run("Equal", func(t *testing.T) {
		a := filepath.Join(dir, "equal-a.bin")
		b := filepath.Join(dir, "equal-b.bin")
		c := filepath.Join(dir, "equal-c.bin")
		write(t, a, "AAAA")
		write(t, b, "BBBB")
		write(t, c, "AAAA")
		if got, err := Equal(a, b); err != nil || got {
			t.Errorf("Equal(different same size) = %v, %v; want false, nil", got, err)
		}
		if got, err := Equal(a, c); err != nil || !got {
			t.Errorf("Equal(identical) = %v, %v; want true, nil", got, err)
		}
		if got, err := Equal(a, a); err != nil || !got {
			t.Errorf("Equal(same path) = %v, %v; want true, nil", got, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "EQUAL-A.BIN")); err == nil {
			if got, err := Equal(a, filepath.Join(dir, "EQUAL-A.BIN")); err != nil || !got {
				t.Errorf("Equal(case-different spelling) = %v, %v; want true, nil", got, err)
			}
		}
	})

	t.Run("VerifyCopy", func(t *testing.T) {
		src := filepath.Join(dir, "verify-src.bin")
		same := filepath.Join(dir, "verify-same.bin")
		diff := filepath.Join(dir, "verify-diff.bin")
		write(t, src, "verify payload")
		write(t, same, "verify payload")
		write(t, diff, "other payload!")
		if err := VerifyCopy(src, same); err != nil {
			t.Errorf("VerifyCopy(different identical) error = %v; want nil", err)
		}
		if err := VerifyCopy(src, diff); !errors.Is(err, ErrContentMismatch) {
			t.Errorf("VerifyCopy(different bytes) error = %v; want %v", err, ErrContentMismatch)
		}
		if err := VerifyCopy(src, src); !errors.Is(err, ErrContentMismatch) {
			t.Errorf("VerifyCopy(same path) error = %v; want %v", err, ErrContentMismatch)
		}
		if alias := filepath.Join(dir, "VERIFY-SRC.BIN"); samePath(alias, src) {
			if err := VerifyCopy(alias, src); !errors.Is(err, ErrContentMismatch) {
				t.Errorf("VerifyCopy(case-different spelling) error = %v; want %v", err, ErrContentMismatch)
			}
		}
	})

	t.Run("VerifiedPrefix", func(t *testing.T) {
		srcPath := filepath.Join(dir, "prefix-src.bin")
		prefixPath := filepath.Join(dir, "prefix-short.bin")
		write(t, srcPath, "0123456789")
		write(t, prefixPath, "0123")
		src, err := os.Open(srcPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = src.Close() }()
		second, err := os.Open(srcPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := VerifiedPrefix(src, second); !errors.Is(err, ErrContentMismatch) {
			t.Errorf("VerifiedPrefix(same file) error = %v; want %v", err, ErrContentMismatch)
		}
		_ = second.Close()
		if alias := filepath.Join(dir, "PREFIX-SRC.BIN"); samePath(alias, srcPath) {
			aliasFile, err := os.Open(alias)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := VerifiedPrefix(src, aliasFile); !errors.Is(err, ErrContentMismatch) {
				t.Errorf("VerifiedPrefix(case-different spelling) error = %v; want %v", err, ErrContentMismatch)
			}
			_ = aliasFile.Close()
		}
		prefix, err := os.Open(prefixPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = prefix.Close() }()
		n, err := VerifiedPrefix(src, prefix)
		if err != nil || n != 4 {
			t.Errorf("VerifiedPrefix(prefix) = %d, %v; want 4, nil", n, err)
		}
	})

	t.Run("RemoveVerified", func(t *testing.T) {
		t.Run("different identical files", func(t *testing.T) {
			src := filepath.Join(dir, "remove-src.bin")
			dst := filepath.Join(dir, "remove-dst.bin")
			write(t, src, "remove payload")
			write(t, dst, "remove payload")
			if err := RemoveVerified(src, dst); err != nil {
				t.Fatalf("RemoveVerified() error = %v; want nil", err)
			}
			assertGone(t, src)
			assertContents(t, dst, []byte("remove payload"))
		})
		t.Run("same path", func(t *testing.T) {
			path := filepath.Join(dir, "remove-same.bin")
			write(t, path, "only copy")
			if err := RemoveVerified(path, path); !errors.Is(err, ErrContentMismatch) {
				t.Fatalf("RemoveVerified(same path) error = %v; want %v", err, ErrContentMismatch)
			}
			assertContents(t, path, []byte("only copy"))
		})
		t.Run("case-different spelling", func(t *testing.T) {
			path := filepath.Join(dir, "remove-case.bin")
			alias := filepath.Join(dir, "REMOVE-CASE.BIN")
			write(t, path, "only copy")
			if _, err := os.Stat(alias); err != nil {
				t.Skipf("server does not resolve a case-different spelling: %v", err)
			}
			if err := RemoveVerified(alias, path); !errors.Is(err, ErrContentMismatch) {
				t.Fatalf("RemoveVerified(case spelling) error = %v; want %v", err, ErrContentMismatch)
			}
			assertContents(t, path, []byte("only copy"))
		})
	})

	t.Run("SameSnapshot", func(t *testing.T) {
		one := filepath.Join(dir, "snapshot-one.bin")
		two := filepath.Join(dir, "snapshot-two-longer.bin")
		write(t, one, "snapshot")
		write(t, two, "snapshot plus more bytes")
		infoOne, err := os.Stat(one)
		if err != nil {
			t.Fatal(err)
		}
		infoTwo, err := os.Stat(two)
		if err != nil {
			t.Fatal(err)
		}
		if !sameSnapshotAt(usable, infoOne, infoOne) {
			t.Error("sameSnapshotAt of one path = false")
		}
		if sameSnapshotAt(usable, infoOne, infoTwo) {
			t.Errorf("sameSnapshotAt treated files with different sizes as one: %d vs %d",
				infoOne.Size(), infoTwo.Size())
		}
		if !SameSnapshot(infoOne, infoOne) {
			t.Error("SameSnapshot of one stat = false")
		}
	})

	if aliasRoot != "" {
		aliasDir := filepath.Join(aliasRoot, filepath.Base(dir))
		t.Run("Cross representation", func(t *testing.T) {
			if info, err := os.Stat(aliasDir); err != nil || !info.IsDir() {
				t.Fatalf("alias directory %q = %v, %v; want the fixture directory", aliasDir, info, err)
			}
			uncPath := filepath.Join(dir, "cross-file.xmp")
			aliasPath := filepath.Join(aliasDir, "cross-file.xmp")
			write(t, uncPath, "only copy")
			assertContents(t, aliasPath, []byte("only copy"))

			if _, err := Replace(aliasPath, uncPath); !errors.Is(err, ErrSameFile) {
				t.Errorf("Replace(alias, UNC) error = %v; want %v", err, ErrSameFile)
			}
			assertContents(t, uncPath, []byte("only copy"))
			if _, err := Move(aliasPath, uncPath); !errors.Is(err, ErrSameFile) {
				t.Errorf("Move(alias, UNC) error = %v; want %v", err, ErrSameFile)
			}
			assertContents(t, uncPath, []byte("only copy"))

			upperAlias := filepath.Join(aliasDir, "CROSS-FILE.XMP")
			if _, err := os.Stat(upperAlias); err == nil {
				if _, err := Replace(upperAlias, uncPath); !errors.Is(err, ErrSameFile) {
					t.Errorf("Replace(alias case spelling, UNC) error = %v; want %v", err, ErrSameFile)
				}
				if _, err := Move(upperAlias, uncPath); !errors.Is(err, ErrSameFile) {
					t.Errorf("Move(alias case spelling, UNC) error = %v; want %v", err, ErrSameFile)
				}
				assertContents(t, uncPath, []byte("only copy"))
			}
		})
	}
}

func TestUsableFileID(t *testing.T) {
	tests := []struct {
		name       string
		vol        uint32
		idx        uint64
		wantUsable bool
	}{
		{"normal", 0xabc, 0x1234, true},
		{"high index bit", 1, 1 << 63, true},
		{"zero volume serial", 0, 0x1234, false},
		{"zero file index", 0xabc, 0, false},
		{"all-ones file index", 0xabc, ^uint64(0), false},
		{"empty identifier", 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := usableFileID(tt.vol, tt.idx); got != tt.wantUsable {
				t.Errorf("usableFileID(%#x, %#x) = %v; want %v", tt.vol, tt.idx, got, tt.wantUsable)
			}
		})
	}
}

// TestIdentityUsableOpenError checks that a path that cannot be opened is
// reported as unknown for entry matching: callers then treat the files as one
// instead of trusting os.SameFile's distinct verdict.
func TestIdentityUsableOpenError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if got := identityUsable(missing); got != identityStateUnknown {
		t.Errorf("identityUsable(missing) = %v; want unknown so entry matching treats the files as one", got)
	}
	if _, _, err := fileIdentity(missing); err == nil {
		t.Error("fileIdentity(missing) error = nil; want the open error")
	}
}

// TestEntryMatchProbeErrorTreatsSame checks that a failed identity probe does
// not authorize a distinct verdict: the two paths mark one entry, so Move
// returns ErrSameFile instead of deleting src.
func TestEntryMatchProbeErrorTreatsSame(t *testing.T) {
	dir := t.TempDir()
	statFile := filepath.Join(dir, "probe.txt")
	if err := os.WriteFile(statFile, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(statFile)
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "album", "foo.xmp")
	dst := filepath.Join(dir, "album", "FOO.XMP")
	oldLoc, oldSame := entryLocationsFunc, sameInodeFunc
	entryLocationsFunc = func(string, string) (entryLocation, entryLocation, bool) {
		return entryLocation{fs: "y:", rel: "album/foo.xmp"},
			entryLocation{fs: `\\server\share`, rel: "album/foo.xmp"}, true
	}
	sameInodeFunc = func(os.FileInfo, os.FileInfo) bool { return false }
	t.Cleanup(func() { entryLocationsFunc, sameInodeFunc = oldLoc, oldSame })

	if got := identityUsable(dst); got != identityStateUnknown {
		t.Fatalf("identityUsable(dst) = %v; want unknown so the probe error is not read as usable", got)
	}
	if m := entryMatchAt(src, dst, info, info); !m.same {
		t.Errorf("entryMatchAt after a probe error = %+v; want same", m)
	}
	if !sameEntryAt(src, dst, info, info) {
		t.Error("sameEntryAt after a probe error = false; want true")
	}
}

// TestSettleFileIDLoadsIdentifierNow checks that settleFileID loads the Lstat
// identifier eagerly: os.SameFile loads a deferred identifier by reopening the
// path, so a path removed afterwards would make it report a different file.
func TestSettleFileIDLoadsIdentifierNow(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	entry, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	settleFileID(entry)

	// A stat from an open handle carries its identifier eagerly, so only
	// entry's can still be deferred.
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.Stat()
	if err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(entry, other) {
		t.Error("settleFileID left the Lstat identifier deferred; os.SameFile reopened the removed path")
	}
}

// TestFixLongPath pins the forms fixLongPath must produce so file probes keep
// working in deep directory trees on shares.
func TestFixLongPath(t *testing.T) {
	short := `C:\dir\file.txt`
	if got := fixLongPath(short); got != short {
		t.Errorf("fixLongPath(%q) = %q; want unchanged", short, got)
	}
	rel := fixLongPath("file.txt")
	if !filepath.IsAbs(rel) || filepath.Base(rel) != "file.txt" {
		t.Errorf("fixLongPath(relative) = %q; want an absolute file.txt path", rel)
	}
	longAbs := `C:\` + strings.Repeat("a", 250)
	if got, want := fixLongPath(longAbs), `\\?\`+longAbs; got != want {
		t.Errorf("fixLongPath(long absolute) = %q; want %q", got, want)
	}
	longUNC := `\\server\share\` + strings.Repeat("a", 250)
	if got, want := fixLongPath(longUNC), `\\?\UNC\`+longUNC[2:]; got != want {
		t.Errorf("fixLongPath(long UNC) = %q; want %q", got, want)
	}
	extended := `\\?\C:\` + strings.Repeat("a", 250)
	if got := fixLongPath(extended); got != extended {
		t.Errorf("fixLongPath(extended) = %q; want unchanged", got)
	}
	device := `\\.\` + strings.Repeat("a", 250)
	if got := fixLongPath(device); got != device {
		t.Errorf("fixLongPath(device) = %q; want unchanged", got)
	}
}

// TestFileIdentityLongPath checks that a path over MAX_PATH still reads the
// real volume serial and file index instead of failing into the usable=true
// fallback that trusts os.SameFile.
func TestFileIdentityLongPath(t *testing.T) {
	dir := t.TempDir()
	deep := dir
	for len(deep) < 250 {
		deep = filepath.Join(deep, "abcdefghij")
	}
	if err := os.MkdirAll(deep, 0755); err != nil {
		t.Fatal(err)
	}
	long := filepath.Join(deep, "file.txt")
	if err := os.WriteFile(long, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if len(long) < 248 {
		t.Fatalf("test path is %d bytes; want at least 248", len(long))
	}
	short := filepath.Join(dir, "short.txt")
	if err := os.WriteFile(short, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	shortVol, _, err := fileIdentity(short)
	if err != nil {
		t.Fatal(err)
	}
	vol, idx, err := fileIdentity(long)
	if err != nil {
		t.Fatalf("fileIdentity(long path) error = %v; want nil", err)
	}
	if !usableFileID(vol, idx) {
		t.Errorf("fileIdentity(long path) = vol %#x index %#x; want usable identifiers", vol, idx)
	}
	if vol == 0 || vol != shortVol {
		t.Errorf("volume serial = %#x; want the same nonzero volume as %q (%#x)", vol, short, shortVol)
	}
	if identityUsable(long) != identityStateUsable {
		t.Error("identityUsable(long path) != usable; want usable")
	}
}

// TestZeroIDCaseFoldedLocal runs the zero-identifier path checks against a
// real case-insensitive Windows filesystem, so the Windows name resolution and
// volume-relative location code is exercised without a share.
func TestZeroIDCaseFoldedLocal(t *testing.T) {
	withZeroIDShare(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "foo.xmp")
	alias := filepath.Join(dir, "FOO.XMP")
	if err := os.WriteFile(path, []byte("only copy"), 0666); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(alias); err != nil {
		t.Skipf("filesystem does not resolve a case-different spelling: %v", err)
	}

	if _, err := Replace(alias, path); !errors.Is(err, ErrSameFile) {
		t.Errorf("Replace(case spelling) error = %v; want %v", err, ErrSameFile)
	}
	assertContents(t, path, []byte("only copy"))
	if _, err := Move(alias, path); !errors.Is(err, ErrSameFile) {
		t.Errorf("Move(case spelling) error = %v; want %v", err, ErrSameFile)
	}
	assertContents(t, path, []byte("only copy"))
	if err := VerifyCopy(alias, path); !errors.Is(err, ErrContentMismatch) {
		t.Errorf("VerifyCopy(case spelling) error = %v; want %v", err, ErrContentMismatch)
	}
	if err := RemoveVerified(alias, path); !errors.Is(err, ErrContentMismatch) {
		t.Errorf("RemoveVerified(case spelling) error = %v; want %v", err, ErrContentMismatch)
	}
	assertContents(t, path, []byte("only copy"))
}

// TestZeroIDShortNameLocal checks that a server-synthesized 8.3 short spelling
// and the long spelling of one entry are still recognized as one file when
// file identifiers are unusable. It runs on a real case-insensitive Windows
// filesystem in a folder whose 8.3 alias exists, and skips where 8.3 names are
// disabled.
func TestZeroIDShortNameLocal(t *testing.T) {
	withZeroIDShare(t)
	dir := t.TempDir()
	assertSame := func(t *testing.T, short, long string) {
		t.Helper()
		assertContents(t, long, []byte("only copy"))
		if _, err := Replace(short, long); !errors.Is(err, ErrSameFile) {
			t.Errorf("Replace(%q, %q) error = %v; want %v", short, long, err, ErrSameFile)
		}
		assertContents(t, long, []byte("only copy"))
		if _, err := Move(short, long); !errors.Is(err, ErrSameFile) {
			t.Errorf("Move(%q, %q) error = %v; want %v", short, long, err, ErrSameFile)
		}
		assertContents(t, long, []byte("only copy"))
		if err := VerifyCopy(short, long); !errors.Is(err, ErrContentMismatch) {
			t.Errorf("VerifyCopy(%q, %q) error = %v; want %v", short, long, err, ErrContentMismatch)
		}
		if err := RemoveVerified(short, long); !errors.Is(err, ErrContentMismatch) {
			t.Errorf("RemoveVerified(%q, %q) error = %v; want %v", short, long, err, ErrContentMismatch)
		}
		assertContents(t, long, []byte("only copy"))
	}
	assertClaimConflicts := func(t *testing.T, short, long string) {
		t.Helper()
		info, err := os.Stat(long)
		if err != nil {
			t.Fatal(err)
		}
		unlock, err := lockRemove(context.Background(), []string{short}, []os.FileInfo{info})
		if err != nil {
			t.Fatalf("lockRemove() error = %v", err)
		}
		defer unlock()
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := lockRemove(canceled, []string{long}, []os.FileInfo{info}); !errors.Is(err, context.Canceled) {
			t.Errorf("lockRemove(%q) beside claimed %q error = %v; want %v", long, short, err, context.Canceled)
		}
	}

	t.Run("file name", func(t *testing.T) {
		long := filepath.Join(dir, "LongFileName.xmp")
		if err := os.WriteFile(long, []byte("only copy"), 0666); err != nil {
			t.Fatal(err)
		}
		short, ok := shortPath(t, long)
		if !ok {
			t.Skip("filesystem has no 8.3 short name for the file")
		}
		assertSame(t, short, long)
		assertClaimConflicts(t, short, long)
	})
	t.Run("folder and file name", func(t *testing.T) {
		folder := filepath.Join(dir, "Long Folder Name")
		if err := os.Mkdir(folder, 0755); err != nil {
			t.Fatal(err)
		}
		long := filepath.Join(folder, "LongFileName.xmp")
		if err := os.WriteFile(long, []byte("only copy"), 0666); err != nil {
			t.Fatal(err)
		}
		short, ok := shortPath(t, long)
		if !ok {
			t.Skip("filesystem has no 8.3 short name for the folder")
		}
		assertSame(t, short, long)
		assertClaimConflicts(t, short, long)
	})
	for _, suffix := range []string{".", " "} {
		t.Run("trailing "+suffix, func(t *testing.T) {
			long := filepath.Join(dir, "Trailing.xmp")
			if err := os.WriteFile(long, []byte("only copy"), 0666); err != nil {
				t.Fatal(err)
			}
			alias := long + suffix
			if _, err := os.Stat(alias); err != nil {
				t.Skipf("filesystem does not resolve a trailing %q spelling: %v", suffix, err)
			}
			assertSame(t, alias, long)
			assertClaimConflicts(t, alias, long)
		})
	}
}

// shortPath returns path's 8.3 short spelling, or ok false when the filesystem
// gives it none.
func shortPath(t *testing.T, path string) (string, bool) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, 1024)
	n, err := windows.GetShortPathName(p, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) >= len(buf) {
		return "", false
	}
	short := windows.UTF16ToString(buf[:n])
	if strings.EqualFold(short, path) {
		return "", false
	}
	return short, true
}

// samePath reports whether the share resolves path to the folded location of
// other, so a test only probes a case-different spelling the server can open.
func samePath(path, other string) bool {
	if _, err := os.Stat(path); err != nil {
		return false
	}
	la, ok := volumeRelative(path)
	if !ok {
		return false
	}
	lb, ok := volumeRelative(other)
	if !ok {
		return false
	}
	return la == lb
}
