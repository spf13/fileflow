/*
Copyright © 2024 The FileFlow Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package deleteguard

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixture writes content to root/rel, creating directories as needed.
func fixture(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// violations runs Check and returns the violations, failing on a scan error.
func violations(t *testing.T, cfg Config) []Violation {
	t.Helper()
	err := Check(cfg)
	if err == nil {
		return nil
	}
	var found *Violations
	if !errors.As(err, &found) {
		t.Fatalf("Check returned a scan error: %v", err)
	}
	return found.Items
}

func TestCheckCatchesDeleteCalls(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "pkg/a.go", `package pkg

import "os"

func DeleteIt(path string) error {
	return os.Remove(path)
}

func Clean(path string) error {
	return os.RemoveAll(path)
}
`)

	got := violations(t, Config{Root: root})
	if len(got) != 2 {
		t.Fatalf("violations = %+v; want 2", got)
	}
	if got[0].File != "pkg/a.go" || got[0].Func != "DeleteIt" || got[0].Call != "os.Remove" {
		t.Errorf("first violation = %+v", got[0])
	}
	if got[1].Func != "Clean" || got[1].Call != "os.RemoveAll" {
		t.Errorf("second violation = %+v", got[1])
	}
	if got[0].Line == 0 || got[0].Column == 0 {
		t.Errorf("violation has no line:column: %+v", got[0])
	}
	if msg := (&Violations{Items: got}).Error(); !strings.Contains(msg, "pkg/a.go:6:") || !strings.Contains(msg, "DeleteIt uses os.Remove") {
		t.Errorf("Error() = %q; want a file:line:col report", msg)
	}
}

func TestCheckCatchesAliasedImport(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import myos "os"

func f(path string) error {
	return myos.Remove(path)
}
`)

	got := violations(t, Config{Root: root})
	if len(got) != 1 || got[0].Call != "os.Remove" {
		t.Fatalf("violations = %+v; want one os.Remove via the alias", got)
	}
}

func TestCheckCatchesDotImport(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import . "os"

func f(path string) error {
	return Remove(path, )
}
`)

	got := violations(t, Config{Root: root})
	if len(got) != 1 || got[0].Call != "os.Remove" {
		t.Fatalf("violations = %+v; want one os.Remove via the dot import", got)
	}
}

func TestCheckCatchesSyscallUnlink(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import "syscall"

func f(path string) error {
	return syscall.Unlink(path)
}
`)

	got := violations(t, Config{Root: root})
	if len(got) != 1 || got[0].Call != "syscall.Unlink" {
		t.Fatalf("violations = %+v; want one syscall.Unlink", got)
	}
}

func TestCheckCatchesXSysUnlinkByDefault(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import "golang.org/x/sys/unix"

func f(path string) error {
	return unix.Unlink(path)
}
`)

	got := violations(t, Config{Root: root})
	if len(got) != 1 || got[0].Call != "golang.org/x/sys/unix.Unlink" {
		t.Fatalf("violations = %+v; want one unix.Unlink under the default rules", got)
	}
}

func TestCheckHonoursAllowList(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "pkg/a.go", `package pkg

import "os"

func RemoveVerified(path string) error {
	return os.Remove(path)
}

func Leak(path string) error {
	return os.Remove(path)
}
`)
	got := violations(t, Config{
		Root:  root,
		Allow: Allow{"pkg/a.go": {"RemoveVerified": true}},
	})
	if len(got) != 1 || got[0].Func != "Leak" {
		t.Fatalf("violations = %+v; want only Leak", got)
	}
}

func TestCheckAllowsWholeFileAndRepo(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "pkg/a.go", `package pkg

import "os"

func f(path string) error { return os.Remove(path) }
`)
	fixture(t, root, "pkg/b.go", `package pkg

import "os"

func g(path string) error { return os.RemoveAll(path) }
`)

	if got := violations(t, Config{Root: root, Allow: Allow{"pkg/a.go": {"*": true}}}); len(got) != 1 || got[0].File != "pkg/b.go" {
		t.Fatalf("whole-file allow: violations = %+v; want only pkg/b.go", got)
	}
	if got := violations(t, Config{Root: root, Allow: Allow{"*": {"*": true}}}); len(got) != 0 {
		t.Fatalf("whole-repo allow: violations = %+v; want none", got)
	}
}

func TestCheckHonoursFunctionAnnotation(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import "os"

//deleteguard:allow removes only this run's temp file
func cleanupTemp(path string) error {
	return os.Remove(path)
}

func Leak(path string) error {
	return os.Remove(path)
}
`)

	got := violations(t, Config{Root: root})
	if len(got) != 1 || got[0].Func != "Leak" {
		t.Fatalf("violations = %+v; want only Leak", got)
	}
}

func TestCheckHonoursBodyAnnotation(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import "os"

func cleanupTemp(path string) error {
	// deleteguard:allow temp file only
	return os.Remove(path)
}
`)

	if got := violations(t, Config{Root: root}); len(got) != 0 {
		t.Fatalf("violations = %+v; want none", got)
	}
}

func TestCheckHonoursFileAnnotation(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `// Package pkg carries a file-wide permission.
//deleteguard:allow this package only ever deletes temp files
package pkg

import "os"

func f(path string) error { return os.Remove(path) }
`)

	if got := violations(t, Config{Root: root}); len(got) != 0 {
		t.Fatalf("violations = %+v; want none", got)
	}
}

func TestCheckIgnoresTestMethodCalls(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import "bytes"

type cache struct{}

func (cache) Remove(string) {}

func use(c cache, m map[string]int, k string) {
	c.Remove(k)
	delete(m, k)
	_ = bytes.Contains
}
`)

	if got := violations(t, Config{Root: root}); len(got) != 0 {
		t.Fatalf("violations = %+v; want none", got)
	}
}

func TestCheckCatchesPackageLevelFuncLiteral(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import "os"

var cleanup = func(path string) error {
	return os.Remove(path)
}

var handler = struct{ OnDone func(string) }{
	OnDone: func(path string) { _ = os.RemoveAll(path) },
}
`)

	got := violations(t, Config{Root: root})
	if len(got) != 2 {
		t.Fatalf("violations = %+v; want 2", got)
	}
	if got[0].Func != "cleanup" || got[0].Call != "os.Remove" {
		t.Errorf("first violation = %+v", got[0])
	}
	if got[1].Func != "handler" || got[1].Call != "os.RemoveAll" {
		t.Errorf("second violation = %+v", got[1])
	}
}

func TestCheckCatchesAliasedDeleteFunction(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import "os"

var remove = os.Remove

func f(path string) error { return remove(path) }
`)

	got := violations(t, Config{Root: root})
	if len(got) != 1 || got[0].Func != "remove" || got[0].Call != "os.Remove" {
		t.Fatalf("violations = %+v; want the package-level alias", got)
	}
}

func TestCheckCatchesParenthesizedCall(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import "os"

func f(path string) error { return (os.Remove)(path) }
`)

	got := violations(t, Config{Root: root})
	if len(got) != 1 || got[0].Func != "f" {
		t.Fatalf("violations = %+v; want one", got)
	}
}

func TestCheckIgnoresMethodsUnderDotImport(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import . "os"

type cache struct{}

func (cache) Remove(string) {}

func use(c cache, k string) {
	c.Remove(k)
}
`)

	if got := violations(t, Config{Root: root}); len(got) != 0 {
		t.Fatalf("violations = %+v; want none", got)
	}
}

func TestCheckSkipsTestFilesByDefault(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a_test.go", `package pkg

import "os"

func f(path string) error { return os.Remove(path) }
`)

	if got := violations(t, Config{Root: root}); len(got) != 0 {
		t.Fatalf("violations = %+v; want none without IncludeTests", got)
	}
	if got := violations(t, Config{Root: root, IncludeTests: true}); len(got) != 1 || got[0].File != "a_test.go" {
		t.Fatalf("violations = %+v; want a_test.go with IncludeTests", got)
	}
}

func TestCheckScopesToDirs(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "inside/a.go", `package inside

import "os"

func f(path string) error { return os.Remove(path) }
`)
	fixture(t, root, "outside/b.go", `package outside

import "os"

func g(path string) error { return os.Remove(path) }
`)

	got := violations(t, Config{Root: root, Dirs: []string{"inside"}})
	if len(got) != 1 || got[0].File != "inside/a.go" {
		t.Fatalf("violations = %+v; want only inside/a.go", got)
	}
}

func TestCheckSkipsVendorAndTestdata(t *testing.T) {
	root := t.TempDir()
	body := `package p

import "os"

func f(path string) error { return os.Remove(path) }
`
	fixture(t, root, "vendor/dep/a.go", body)
	fixture(t, root, "testdata/a.go", body)
	fixture(t, root, "node_modules/a.go", body)
	fixture(t, root, "_ignored/a.go", body)

	if got := violations(t, Config{Root: root}); len(got) != 0 {
		t.Fatalf("violations = %+v; want none in skipped directories", got)
	}
}

func TestCheckHonoursCustomRules(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import (
	"os"
)

func f(path string) error {
	if err := os.Truncate(path, 0); err != nil {
		return err
	}
	return nil
}

func g(path string) error { return os.Remove(path) }
`)

	got := violations(t, Config{
		Root:  root,
		Rules: []Rule{{ImportPath: "os", Func: "Truncate"}},
	})
	if len(got) != 1 || got[0].Call != "os.Truncate" || got[0].Func != "f" {
		t.Fatalf("violations = %+v; want only os.Truncate", got)
	}
}

func TestCheckReportsParseErrors(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", "package pkg\n\nfunc broken( {\n")

	err := Check(Config{Root: root})
	if err == nil {
		t.Fatal("Check parsed a broken file")
	}
	var found *Violations
	if errors.As(err, &found) {
		t.Fatalf("parse failure reported as violations: %v", err)
	}
}

func TestCheckCleanRepository(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

func f(path string) {}
`)

	if err := Check(Config{Root: root}); err != nil {
		t.Fatalf("Check = %v; want nil", err)
	}
}

func TestAssert(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a.go", `package pkg

import "os"

func f(path string) error { return os.Remove(path) }
`)

	recorder := &recordingT{}
	Assert(recorder, Config{Root: root})
	if !recorder.failed {
		t.Fatal("Assert did not fail on a violation")
	}
	if !strings.Contains(recorder.message, "a.go") {
		t.Errorf("Assert message = %q; want the violation", recorder.message)
	}
}

// recordingT captures Assert's failure without failing the real test.
type recordingT struct {
	testing.TB
	failed  bool
	message string
}

func (r *recordingT) Helper() {}

func (r *recordingT) Fatal(args ...any) {
	r.failed = true
	r.message = strings.TrimSpace(fmt.Sprint(args...))
}

func TestCheckAttributesGenericReceiverMethods(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "store.go", `package pkg

import "os"

type Store[T any] struct{}

func (s *Store[T]) Clean(path string) error {
	return os.Remove(path)
}

type Pair[K comparable, V any] struct{}

func (p Pair[K, V]) Purge(path string) error {
	return os.RemoveAll(path)
}
`)

	got := violations(t, Config{Root: root})
	if len(got) != 2 {
		t.Fatalf("violations = %+v; want 2", got)
	}
	if got[0].Func != "Store.Clean" || got[1].Func != "Pair.Purge" {
		t.Fatalf("generic receiver funcs = %q, %q; want Store.Clean, Pair.Purge", got[0].Func, got[1].Func)
	}

	// Verify Allow matches the unwrapped receiver.Method name.
	got = violations(t, Config{
		Root:  root,
		Allow: Allow{"store.go": {"Store.Clean": true, "Pair.Purge": true}},
	})
	if len(got) != 0 {
		t.Fatalf("violations after allowing generic receivers = %+v; want none", got)
	}
}

func TestCheckDeduplicatesOverlappingDirs(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "sub/a.go", `package sub

import "os"

func f(path string) error { return os.Remove(path) }
`)

	got := violations(t, Config{Root: root, Dirs: []string{".", "sub"}})
	if len(got) != 1 {
		t.Fatalf("violations = %+v; want 1 deduplicated violation", got)
	}
}
