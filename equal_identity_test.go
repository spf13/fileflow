package fileflow

import (
	"os"
	"path/filepath"
	"testing"
)

// TestEqualComparesBytesWhenIdentityLies covers Equal on a filesystem whose
// same-file answers cannot be trusted: a Windows server reporting file index
// 0 for every file makes os.SameFile call any two files the same, which must
// not make Equal report two different files of the same size as identical
// (a caller that uses Equal to decide a file is already present would skip
// it). One file under two names still compares equal.
func TestEqualComparesBytesWhenIdentityLies(t *testing.T) {
	old := sameInodeFunc
	sameInodeFunc = func(os.FileInfo, os.FileInfo) bool { return true }
	t.Cleanup(func() { sameInodeFunc = old })

	dir := t.TempDir()
	a := filepath.Join(dir, "a.bin")
	b := filepath.Join(dir, "b.bin")
	if err := os.WriteFile(a, []byte("AAAA"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("BBBB"), 0644); err != nil {
		t.Fatal(err)
	}
	if got, err := Equal(a, b); err != nil || got {
		t.Errorf("Equal() = %v, %v for differing bytes of the same size; want false, nil", got, err)
	}

	hard := filepath.Join(dir, "hard.bin")
	if err := os.Link(a, hard); err != nil {
		t.Skipf("hard links unsupported: %v", err)
	}
	if got, err := Equal(a, hard); err != nil || !got {
		t.Errorf("Equal() = %v, %v for one file under two names; want true, nil", got, err)
	}
}
