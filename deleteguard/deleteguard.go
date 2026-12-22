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

// Package deleteguard fails a test on any use of a listed delete function
// outside an allowlist. By default the list is os.Remove, os.RemoveAll,
// syscall.Unlink and the golang.org/x/sys delete entry points; every use must
// sit in a file and function that the caller has explicitly allowed. It does
// not see other ways to lose a file, such as os.Root.Remove, os.Truncate or an
// overwriting os.Rename. A use is a call or a bare reference, so aliasing the
// function (var rm = os.Remove) is caught too, and a package-level function
// literal is attributed to the variable that holds it.
// It parses sources with go/ast, so it lives in its own package: importing
// fileflow alone never links the Go parser into a binary.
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
	"path"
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
		{ImportPath: "golang.org/x/sys/unix", Func: "Unlink"},
		{ImportPath: "golang.org/x/sys/unix", Func: "Unlinkat"},
		{ImportPath: "golang.org/x/sys/windows", Func: "DeleteFile"},
		{ImportPath: "golang.org/x/sys/windows", Func: "RemoveDirectory"},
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

// Violation is one guarded delete reference in a place that is not allowed.
type Violation struct {
	File   string // slash-separated, relative to Config.Root
	Line   int
	Column int
	Func   string // enclosing function, including its receiver type
	Call   string // offending expression, e.g. "os.Remove" or "myos.RemoveAll"
}

func (v Violation) String() string {
	return fmt.Sprintf("%s:%d:%d: %s uses %s", v.File, v.Line, v.Column, v.Func, v.Call)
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
	b.WriteString("\nroute each use through a proof-gated delete, or add its function to Config.Allow or a //" + allowMarker + " comment with a reason")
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
	seen := map[string]bool{}
	for _, dir := range dirs {
		start := filepath.Join(root, dir)
		err := filepath.WalkDir(start, func(filePath string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if filePath != start && skipDir(entry.Name()) {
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
			rel, err := filepath.Rel(root, filePath)
			if err != nil {
				return err
			}
			slashRel := filepath.ToSlash(rel)
			if seen[slashRel] {
				return nil
			}
			seen[slashRel] = true
			items, err := checkFile(filePath, slashRel, rules, cfg.Allow)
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

// scanner holds the per-file state of one guard run.
type scanner struct {
	file       *ast.File
	fset       *token.FileSet
	rel        string
	rules      []Rule
	imports    map[string]string
	dotImports map[string]bool
	allow      func(name string) bool
	fileAllow  bool
	found      []Violation
}

func checkFile(filePath, rel string, rules []Rule, allow Allow) ([]Violation, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filePath, nil, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	s := &scanner{
		file:       file,
		fset:       fset,
		rel:        rel,
		rules:      rules,
		imports:    map[string]string{},
		dotImports: map[string]bool{},
	}
	// Resolve each import's local name to its import path, and collect dot
	// imports so unqualified references can be attributed.
	for _, spec := range file.Imports {
		importPath := strings.Trim(spec.Path.Value, `"`)
		local := path.Base(importPath)
		if spec.Name != nil {
			local = spec.Name.Name
		}
		switch local {
		case ".":
			s.dotImports[importPath] = true
		case "_":
		default:
			s.imports[local] = importPath
		}
	}
	s.allow = func(name string) bool {
		return allow["*"][name] || allow["*"]["*"] || allow[rel][name] || allow[rel]["*"]
	}
	s.fileAllow = s.allow("*") || hasMarker(file.Doc)

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body == nil {
				continue
			}
			s.scan(d.Body, funcName(d), hasMarker(d.Doc))
		case *ast.GenDecl:
			// A package-level function literal is a delete path too: walk
			// each var initializer and attribute it to the variable name.
			if d.Tok != token.VAR {
				continue
			}
			for _, spec := range d.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, expr := range value.Values {
					owner := "<package-level var>"
					if i < len(value.Names) {
						owner = value.Names[i].Name
					}
					s.scan(expr, owner, hasMarker(d.Doc) || hasMarker(value.Doc))
				}
			}
		}
	}
	return s.found, nil
}

// scan reports every reference to a guarded delete function within node,
// whether it is called or aliased, unless the enclosing owner is allowed.
func (s *scanner) scan(node ast.Node, owner string, extraAllow bool) {
	permitted := s.fileAllow || extraAllow || s.allow(owner) ||
		hasMarkerInRange(s.file, node.Pos(), node.End())
	// A selector's field name (x.Remove) is a property access, not an
	// unqualified dot-import reference; remember each Sel so the Ident
	// branch does not mistake a method name for a delete.
	selPos := map[token.Pos]bool{}
	ast.Inspect(node, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			selPos[sel.Sel.Pos()] = true
		}
		return true
	})
	ast.Inspect(node, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && selPos[id.Pos()] {
			return true
		}
		rule, ok := s.match(n)
		if !ok {
			return true
		}
		if permitted {
			return true
		}
		pos := s.fset.Position(n.Pos())
		s.found = append(s.found, Violation{
			File:   s.rel,
			Line:   pos.Line,
			Column: pos.Column,
			Func:   owner,
			Call:   rule.String(),
		})
		return true
	})
}

// match resolves a reference to a guarded rule through the file's imports.
// Only a selector whose receiver is an imported package, or an unqualified
// name from a dot import, can match: a method on a value never does.
func (s *scanner) match(n ast.Node) (Rule, bool) {
	switch ref := n.(type) {
	case *ast.SelectorExpr:
		ident, ok := ref.X.(*ast.Ident)
		if !ok {
			return Rule{}, false
		}
		importPath, ok := s.imports[ident.Name]
		if !ok {
			return Rule{}, false
		}
		for _, rule := range s.rules {
			if rule.ImportPath == importPath && rule.Func == ref.Sel.Name {
				return rule, true
			}
		}
	case *ast.Ident:
		for _, rule := range s.rules {
			if rule.Func == ref.Name && s.dotImports[rule.ImportPath] {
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
	if recv := recvTypeName(fn.Recv.List[0].Type); recv != "" {
		return recv + "." + fn.Name.Name
	}
	return fn.Name.Name
}

// recvTypeName unwraps pointer and generic type-argument wrappers (*Store[T],
// Store[K, V]) to extract the receiver type's base identifier.
func recvTypeName(expr ast.Expr) string {
	for {
		switch t := expr.(type) {
		case *ast.StarExpr:
			expr = t.X
		case *ast.IndexExpr:
			expr = t.X
		case *ast.IndexListExpr:
			expr = t.X
		case *ast.Ident:
			return t.Name
		default:
			return ""
		}
	}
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
