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

// Package deleteguard structurally enforces that file deletion in a Go
// repository is deliberate: every call to a delete function (by default
// os.Remove, os.RemoveAll and syscall.Unlink) must sit in a file and function
// that the caller has explicitly allowed. It parses sources with go/ast, so it
// lives in its own package: importing fileflow alone never links the Go
// parser into a binary.
//
// Wire it into a unit test so a new delete path fails the build instead of
// silently acquiring the power to destroy an original:
//
//	func TestDeletesAreProofGated(t *testing.T) {
//		deleteguard.Assert(t, deleteguard.Config{
//			Root: "..",
//			Dirs: []string{"media", "importer"},
//			Allow: deleteguard.Allow{
//				"media/compare.go": {"RemoveVerified": true},
//				"media/util.go":    {"cleanup": true},
//			},
//		})
//	}
//
// A function may also opt in with a comment directive carrying its reason:
//
//	//deleteguard:allow removes only the temporary file this run created
//	func discardTemp(path string) error { return os.Remove(path) }
//
// Call sites are resolved through each file's imports, so an aliased import
// (myos "os") is still caught, while a method named Remove on an unrelated
// receiver and the delete builtin are not. A local variable that shadows an
// imported package name is not disambiguated: name the variable something else.
package deleteguard

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// allowMarker is the comment directive that permits deletes in the enclosing
// file (when in the package doc) or function (when in its doc or body).
const allowMarker = "deleteguard:allow"

// Rule names one forbidden delete function by the import path of the package
// that provides it.
type Rule struct {
	ImportPath string // e.g. "os" or "syscall"
	Func       string // e.g. "Remove"
}

func (r Rule) String() string { return r.ImportPath + "." + r.Func }

// DefaultRules are the delete functions guarded unless Config.Rules replaces
// them.
func DefaultRules() []Rule {
	return []Rule{
		{ImportPath: "os", Func: "Remove"},
		{ImportPath: "os", Func: "RemoveAll"},
		{ImportPath: "syscall", Func: "Unlink"},
	}
}

// Allow maps a slash-separated file path, relative to Config.Root, to the set
// of function names permitted to call a guarded delete there. The key "*"
// applies to every file. An entry "*": {"*": true} allows everything.
type Allow map[string]map[string]bool

// Config selects what to scan and what to permit.
type Config struct {
	// Root is the repository root that Dirs and Allow keys are relative to.
	// Empty means ".".
	Root string

	// Dirs are directories under Root scanned recursively. Empty means the
	// whole repository (".").
	Dirs []string

	// Allow lists the files and functions permitted to delete.
	Allow Allow

	// Rules replaces DefaultRules when non-empty, so a repository can also
	// guard e.g. os.Truncate or a project-specific delete wrapper.
	Rules []Rule

	// IncludeTests also scans _test.go files. The zero value skips them:
	// test cleanup deletes fixtures, not originals.
	IncludeTests bool
}

// Violation is one guarded delete call in a place that is not allowed.
type Violation struct {
	File   string // slash-separated, relative to Config.Root
	Line   int
	Column int
	Func   string // enclosing function, including its receiver type
	Call   string // offending expression, e.g. "os.Remove" or "myos.RemoveAll"
}

func (v Violation) String() string {
	return fmt.Sprintf("%s:%d:%d: %s calls %s", v.File, v.Line, v.Column, v.Func, v.Call)
}

// Violations is the error Check returns when it finds guarded deletes.
type Violations struct {
	Items []Violation
}

func (v *Violations) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "deleteguard: %d delete call(s) outside the allowlist", len(v.Items))
	for _, item := range v.Items {
		b.WriteString("\n\t")
		b.WriteString(item.String())
	}
	b.WriteString("\nroute each call through a proof-gated delete, or add its function to Config.Allow or a //" + allowMarker + " comment with a reason")
	return b.String()
}

// Check reports every guarded delete call not covered by cfg, or nil. A
// non-nil error that is not a *Violations means the scan itself failed (an
// unreadable directory or a file that does not parse).
func Check(cfg Config) error {
	root := cfg.Root
	if root == "" {
		root = "."
	}
	dirs := cfg.Dirs
	if len(dirs) == 0 {
		dirs = []string{"."}
	}
	rules := cfg.Rules
	if len(rules) == 0 {
		rules = DefaultRules()
	}

	var found Violations
	for _, dir := range dirs {
		start := filepath.Join(root, dir)
		err := filepath.WalkDir(start, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if path != start && skipDir(entry.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") {
				return nil
			}
			if !cfg.IncludeTests && strings.HasSuffix(name, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			items, err := checkFile(path, filepath.ToSlash(rel), rules, cfg.Allow)
			if err != nil {
				return err
			}
			found.Items = append(found.Items, items...)
			return nil
		})
		if err != nil {
			return fmt.Errorf("deleteguard: %w", err)
		}
	}
	if len(found.Items) == 0 {
		return nil
	}
	sort.Slice(found.Items, func(i, j int) bool {
		a, b := found.Items[i], found.Items[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Column < b.Column
	})
	return &found
}

// Assert runs Check and fails t on any violation or scan error. It is the
// one-line form for a test function.
func Assert(t testing.TB, cfg Config) {
	t.Helper()
	if err := Check(cfg); err != nil {
		t.Fatal(err)
	}
}

// skipDir reports whether a directory is outside the source set: vendored
// code, tool caches, test data, and the names the go command itself ignores.
func skipDir(name string) bool {
	switch name {
	case "vendor", "node_modules", "testdata":
		return true
	}
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
}

func checkFile(path, rel string, rules []Rule, allow Allow) ([]Violation, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	// Resolve each import's local name to its import path, and collect dot
	// imports so unqualified calls can be attributed.
	imports := map[string]string{}
	dotImports := map[string]bool{}
	for _, spec := range file.Imports {
		importPath := strings.Trim(spec.Path.Value, `"`)
		local := filepath.Base(importPath)
		if spec.Name != nil {
			local = spec.Name.Name
		}
		switch local {
		case ".":
			dotImports[importPath] = true
		case "_":
		default:
			imports[local] = importPath
		}
	}

	allowed := func(name string) bool {
		return allow["*"][name] || allow["*"]["*"] || allow[rel][name] || allow[rel]["*"]
	}
	fileAllowed := allowed("*") || hasMarker(file.Doc)

	var found []Violation
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		funcAllowed := allowed(fn.Name.Name) || hasMarker(fn.Doc)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			rule, ok := match(call, imports, dotImports, rules)
			if !ok {
				return true
			}
			if funcAllowed || fileAllowed || hasMarkerInRange(file, fn.Pos(), fn.End()) {
				return true
			}
			pos := fset.Position(call.Pos())
			found = append(found, Violation{
				File:   rel,
				Line:   pos.Line,
				Column: pos.Column,
				Func:   funcName(fn),
				Call:   rule.String(),
			})
			return true
		})
	}
	return found, nil
}

// match resolves call to a guarded rule through the file's imports. Only a
// selector whose receiver is an imported package, or an unqualified name from
// a dot import, can match: a method on a value never does.
func match(call *ast.CallExpr, imports map[string]string, dotImports map[string]bool, rules []Rule) (Rule, bool) {
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		ident, ok := fun.X.(*ast.Ident)
		if !ok {
			return Rule{}, false
		}
		importPath, ok := imports[ident.Name]
		if !ok {
			return Rule{}, false
		}
		for _, rule := range rules {
			if rule.ImportPath == importPath && rule.Func == fun.Sel.Name {
				return rule, true
			}
		}
	case *ast.Ident:
		for _, rule := range rules {
			if rule.Func == fun.Name && dotImports[rule.ImportPath] {
				return rule, true
			}
		}
	}
	return Rule{}, false
}

func funcName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	switch typ := fn.Recv.List[0].Type.(type) {
	case *ast.StarExpr:
		if ident, ok := typ.X.(*ast.Ident); ok {
			return ident.Name + "." + fn.Name.Name
		}
	case *ast.Ident:
		return typ.Name + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// hasMarker reports whether the group carries the allow directive. It reads
// the raw comment text because CommentGroup.Text drops directives.
func hasMarker(group *ast.CommentGroup) bool {
	if group == nil {
		return false
	}
	for _, comment := range group.List {
		if strings.Contains(comment.Text, allowMarker) {
			return true
		}
	}
	return false
}

func hasMarkerInRange(file *ast.File, start, end token.Pos) bool {
	for _, group := range file.Comments {
		if group.Pos() < start || group.End() > end {
			continue
		}
		if hasMarker(group) {
			return true
		}
	}
	return false
}
