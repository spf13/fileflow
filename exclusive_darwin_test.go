// Copyright © 2024 The FileFlow Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build darwin

package fileflow

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestCopyExclusiveACLReadableSource covers a source whose mode denies the owner
// read while an ACL lets the caller read it. The read-back has to happen before
// the source mode is applied, or a good copy is reported as unreadable.
func TestCopyExclusiveACLReadableSource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	data := []byte("payload")
	writeFixture(t, src, data)
	old := time.Unix(1700000000, 0)
	if err := os.Chtimes(src, old, old); err != nil {
		t.Fatal(err)
	}

	user := os.Getenv("USER")
	if user == "" {
		t.Skip("USER is not set")
	}
	if out, err := exec.Command("chmod", "+a", "user:"+user+" allow read", src).CombinedOutput(); err != nil {
		t.Skipf("ACLs unavailable: %v (%s)", err, out)
	}
	if err := os.Chmod(src, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(src, 0o600) })
	if f, err := os.Open(src); err != nil {
		t.Skipf("source is not readable through the ACL: %v", err)
	} else {
		_ = f.Close()
	}

	var f Flow
	sum, err := f.CopyExclusive(context.Background(), src, dst)
	if err != nil {
		t.Fatalf("CopyExclusive() error: %v", err)
	}
	if sum != digestOf(data) {
		t.Errorf("digest = %s; want %s", sum, digestOf(data))
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0 {
		t.Errorf("destination mode = %v; want 0", info.Mode().Perm())
	}
	if !info.ModTime().Equal(old) {
		t.Errorf("destination modified = %v; want %v", info.ModTime(), old)
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readFixture(t, dst); !bytes.Equal(got, data) {
		t.Errorf("destination content = %q; want %q", got, data)
	}
}
