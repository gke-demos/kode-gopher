/*
Copyright 2026 Google LLC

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

// Package normalize turns user-supplied Go source(s) into the file set
// that gets shipped to the sandbox.
//
// Two modes:
//
//   - Verbatim: the root package is `main`. Root files ship as-is; the
//     user owns the whole contract (including writing
//     /app/.kode-gopher/result.json themselves if they want a
//     structured result). Exactly one root file must declare
//     `func main`.
//
//   - Wrapped: exactly one root file declares
//     `func run(ctx context.Context) (any, error)`, and either the
//     root package is anything BUT `main`, or it is `main` and no root
//     file declares `func main`. We rewrite ALL root files' package
//     declarations to `main` (Go requires all files in a directory to
//     share a package name — rewriting only the run-file would produce
//     a "found packages main and X" build error) and add the wrapper
//     file that supplies func main().
//
// A root file with no package clause at all gets one, when its first
// declaration makes that unambiguous (see addMissingPackageClauses);
// Result.Fixes says so.
//
// Multi-file: callers pass a map keyed by relative path. Keys without
// a slash are "root" (the entry-point package); keys with a slash are
// subdirectory helper packages and pass through unchanged regardless
// of mode — their package declarations aren't rewritten and their
// contents aren't inspected. Root-file same-package rules apply only
// to the root.
package normalize

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"path"
	"sort"
	"strings"

	"github.com/gke-demos/kode-gopher/internal/wrapper"
)

// Mode is which path Normalize took.
type Mode int

const (
	ModeVerbatim Mode = iota
	ModeWrapped
)

func (m Mode) String() string {
	switch m {
	case ModeVerbatim:
		return "verbatim"
	case ModeWrapped:
		return "wrapped"
	default:
		return fmt.Sprintf("Mode(%d)", int(m))
	}
}

// Result is what Normalize produces: the source files to ship into the
// sandbox (relative to /app) plus the mode tag for diagnostics.
//
// The Files map covers compilation only. Runtime artifacts like
// credentials and the synthesized go.mod are added by the caller.
type Result struct {
	Mode  Mode
	Files map[string][]byte
	// Fixes describes each change Normalize made to the caller's
	// source (today: a package clause it added), for the caller to
	// pass on to the model as warnings. Empty when the source shipped
	// as written, apart from wrapped mode's package rename.
	Fixes []string
}

// Options modifies what Normalize emits. The zero value is the
// vanilla path (no extra imports, no other tweaks).
type Options struct {
	// ExtraImports is an optional list of package import paths that
	// the snippet should pull in even if its own source doesn't
	// declare them. Translated to a generated companion file
	// (kg_extra_imports.go) of blank imports in the root package,
	// which makes `go mod tidy` add them to the synthesized go.mod's
	// require list.
	ExtraImports []string
}

// extraImportsFilename is the generated companion file path inside
// the sandbox. Distinctive prefix so a user-written snippet can't
// collide.
const extraImportsFilename = "kg_extra_imports.go"

// Normalize partitions input into root files (entry-point package)
// and subdirectory files (helper packages), determines the mode from
// the root, and produces the sandbox file set.
//
// Root-file rules:
//   - A root file missing its package clause gets one first, if that's
//     unambiguous (addMissingPackageClauses).
//   - All root files must declare the same package name.
//   - Verbatim mode (root package "main", a root file declares
//     `func main`): exactly one root file declares `func main`. Root
//     files pass through unchanged.
//   - Wrapped mode (root package other than "main", or "main" with no
//     `func main`): exactly one root file declares
//     `func run(ctx context.Context) (any, error)`, with one parameter
//     and two results. Package decls other than `main` are rewritten
//     to `main`, and the wrapper file is added at the root.
//
// Subdirectory files (keys containing "/") pass through unchanged
// regardless of mode.
//
// If opts.ExtraImports is non-empty, kg_extra_imports.go is added at
// the root as a blank-import companion. Emitted with `package main`
// so it slots into either mode.
func Normalize(files map[string][]byte, opts Options) (*Result, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("no files provided")
	}
	if err := checkReservedPaths(files); err != nil {
		return nil, err
	}

	root, subdir := partition(files)
	if len(root) == 0 {
		return nil, fmt.Errorf("no root files (all keys contain '/'); at least one entry-point file must live at the root")
	}
	root, fixes := addMissingPackageClauses(root)

	fset := token.NewFileSet()
	parsedRoot, err := parseRoot(fset, root)
	if err != nil {
		return nil, err
	}
	pkg, err := sharedPackage(parsedRoot)
	if err != nil {
		return nil, err
	}

	out := map[string][]byte{}
	// Subdirectory files pass through unchanged in all modes.
	for k, v := range subdir {
		out[k] = v
	}

	mains := countFunc(parsedRoot, "main")
	var mode Mode
	switch {
	case pkg == "main" && mains > 0:
		mode = ModeVerbatim
		if mains > 1 {
			return nil, fmt.Errorf("verbatim mode (`package main`): %d root files declare `func main` (must be exactly one)", mains)
		}
		copyVerbatim(parsedRoot, out)
	case pkg == "main":
		// `package main` with `func run` and no `func main`: the
		// wrapper supplies main, as for any other snippet. The package
		// is already main, so the files ship byte for byte.
		if countFunc(parsedRoot, "run") == 0 {
			return nil, fmt.Errorf("`package main` with neither `func main` nor `func run`: declare `func main` for a full program, or `func run(ctx context.Context) (any, error)` for a snippet that kode-gopher wraps")
		}
		mode = ModeWrapped
		if err := checkRun(parsedRoot, pkg); err != nil {
			return nil, err
		}
		copyVerbatim(parsedRoot, out)
		out[wrapper.Filename] = wrapper.Source()
	default:
		mode = ModeWrapped
		if err := checkRun(parsedRoot, pkg); err != nil {
			return nil, err
		}
		// Rewrite ALL root files' package decl to main together, so
		// Go's same-package rule holds after rewrite. Only the name's
		// bytes change, so every line and column after it stays where
		// the caller wrote it.
		for _, p := range parsedRoot {
			out[p.name] = renamePackage(fset, p, "main")
		}
		out[wrapper.Filename] = wrapper.Source()
	}

	if len(opts.ExtraImports) > 0 {
		out[extraImportsFilename] = renderExtraImports(opts.ExtraImports)
	}

	return &Result{Mode: mode, Files: out, Fixes: fixes}, nil
}

// parsedFile is one parsed root file.
type parsedFile struct {
	name string
	src  []byte
	ast  *ast.File
}

// parseRoot parses the root files in name order, so error messages
// don't depend on map iteration order.
func parseRoot(fset *token.FileSet, root map[string][]byte) ([]parsedFile, error) {
	parsed := make([]parsedFile, 0, len(root))
	for _, name := range sortedKeys(root) {
		src := root[name]
		f, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		parsed = append(parsed, parsedFile{name: name, src: src, ast: f})
	}
	return parsed, nil
}

// sharedPackage returns the root files' package name. All root files
// must share it (Go language rule). If they don't, the sandbox
// `go build` would fail with "found packages main and X"; catch it
// here with a legible message instead.
func sharedPackage(parsed []parsedFile) (string, error) {
	pkg := parsed[0].ast.Name.Name
	for _, p := range parsed[1:] {
		if p.ast.Name.Name != pkg {
			return "", fmt.Errorf(
				"root files must share a package name, but %s is `package %s` and %s is `package %s`",
				parsed[0].name, pkg, p.name, p.ast.Name.Name,
			)
		}
	}
	return pkg, nil
}

// copyVerbatim copies the root files into out unchanged. Copies, so
// caller mutations don't leak.
func copyVerbatim(parsed []parsedFile, out map[string][]byte) {
	for _, p := range parsed {
		buf := make([]byte, len(p.src))
		copy(buf, p.src)
		out[p.name] = buf
	}
}

// renamePackage returns a copy of p's source with the package clause's
// name replaced by name.
func renamePackage(fset *token.FileSet, p parsedFile, name string) []byte {
	tf := fset.File(p.ast.Pos())
	start, end := tf.Offset(p.ast.Name.Pos()), tf.Offset(p.ast.Name.End())
	buf := make([]byte, 0, len(p.src)-(end-start)+len(name))
	buf = append(buf, p.src[:start]...)
	buf = append(buf, name...)
	return append(buf, p.src[end:]...)
}

// countFunc counts the root files that declare a free function name.
func countFunc(parsed []parsedFile, name string) int {
	n := 0
	for _, p := range parsed {
		if findFunc(p.ast, name) != nil {
			n++
		}
	}
	return n
}

// checkRun enforces wrapped mode's entry point: exactly one root file
// declares `func run`, with the one parameter and two results the
// wrapper's `value, err := run(ctx)` needs. Only the counts are
// checked: a count mismatch never compiles, and the error would
// otherwise point into kg_wrapper.go, a file the caller never wrote.
// Parameter and result types are left to the compiler, which accepts
// more than the documented `(ctx context.Context) (any, error)` (a
// concrete result type, for one).
func checkRun(parsed []parsedFile, pkg string) error {
	var fn *ast.FuncDecl
	var file string
	runs := 0
	for _, p := range parsed {
		if f := findFunc(p.ast, "run"); f != nil {
			fn, file = f, p.name
			runs++
		}
	}
	switch {
	case runs == 0:
		return fmt.Errorf("wrapped mode (`package %s`): no root file declares `func run(ctx context.Context) (any, error)`", pkg)
	case runs > 1:
		return fmt.Errorf("wrapped mode (`package %s`): %d root files declare `func run` (must be exactly one)", pkg, runs)
	}
	params, results := fieldCount(fn.Type.Params), fieldCount(fn.Type.Results)
	// `run(ctx)` also compiles against `func run(ctx, opts ...T)` and
	// `func run(ctxs ...context.Context)`: a variadic last parameter
	// may take no arguments.
	fixed := params
	if isVariadic(fn.Type.Params) {
		fixed--
	}
	if (fixed != 1 && (fixed != 0 || params != 1)) || results != 2 {
		return fmt.Errorf("%s: `func run` takes %d parameter(s) and returns %d result(s); kode-gopher's wrapper calls it as `func run(ctx context.Context) (any, error)`. Change its signature to that, or write your own `func main` for a full program", file, params, results)
	}
	return nil
}

// isVariadic reports whether a parameter list ends in `...T`.
func isVariadic(fl *ast.FieldList) bool {
	if fl == nil || len(fl.List) == 0 {
		return false
	}
	_, ok := fl.List[len(fl.List)-1].Type.(*ast.Ellipsis)
	return ok
}

// fieldCount counts the parameters or results in a field list:
// `a, b int` is two.
func fieldCount(fl *ast.FieldList) int {
	if fl == nil {
		return 0
	}
	n := 0
	for _, f := range fl.List {
		n += max(1, len(f.Names))
	}
	return n
}

// checkReservedPaths rejects user file keys that would collide with
// cross-turn session scratch (/app/persist) or internal runtime files
// (/app/.kode-gopher).
func checkReservedPaths(files map[string][]byte) error {
	for _, k := range sortedKeys(files) {
		clean := path.Clean(strings.TrimLeft(k, "/"))
		first, _, _ := strings.Cut(clean, "/")
		switch first {
		case "persist":
			return fmt.Errorf("file path %q is reserved: /app/persist is cross-turn session scratch storage; read or write it from Go code at runtime instead of passing it in `files`", k)
		case ".kode-gopher":
			return fmt.Errorf("file path %q is reserved for kode-gopher runtime artifacts", k)
		}
	}
	return nil
}

// partition splits files by whether the key contains a "/". Keys with
// no slash are "root" (the entry-point package's directory).
func partition(files map[string][]byte) (root, sub map[string][]byte) {
	root = map[string][]byte{}
	sub = map[string][]byte{}
	for k, v := range files {
		if strings.Contains(k, "/") {
			sub[k] = v
		} else {
			root[k] = v
		}
	}
	return
}

// sortedKeys returns m's keys in lexicographic order so parse order
// (and thus error-message deterministic-ness) doesn't depend on Go's
// randomized map iteration.
func sortedKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// renderExtraImports emits a Go source file that blank-imports each
// path so `go mod tidy` resolves them into the synthesized go.mod.
// Emitted with `package main` — after Normalize's rewrite, the root
// is always `package main` (verbatim requires it; wrapped rewrites
// to it), so this slots in unambiguously.
func renderExtraImports(paths []string) []byte {
	var b bytes.Buffer
	b.WriteString("// Code generated by kode-gopher; DO NOT EDIT.\n")
	b.WriteString("// Pulled in by the caller's extra_imports request so go mod tidy\n")
	b.WriteString("// resolves these packages into go.mod even if the user snippet\n")
	b.WriteString("// doesn't import them directly.\n")
	b.WriteString("package main\n\nimport (\n")
	for _, p := range paths {
		fmt.Fprintf(&b, "\t_ %q\n", p)
	}
	b.WriteString(")\n")
	return b.Bytes()
}

// findFunc returns f's top-level `func name(...)` (a free function,
// not a method), or nil.
func findFunc(f *ast.File, name string) *ast.FuncDecl {
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil {
			continue
		}
		if fn.Name.Name == name {
			return fn
		}
	}
	return nil
}

// addMissingPackageClauses adds a package clause to each root file
// that starts straight with a declaration (`import`, `func`, `type`,
// `var` or `const`; comments may come first). It's unambiguous only
// when the other root files agree on a package name: the clause uses
// that name, or `main` when no root file has one. If they disagree,
// files are left alone and sharedPackage reports the mismatch.
//
// The clause goes on the first declaration's own line
// (`package main; import (...)`), so compiler line numbers still match
// the caller's source.
func addMissingPackageClauses(root map[string][]byte) (map[string][]byte, []string) {
	var missing []string
	names := map[string]bool{}
	for _, name := range sortedKeys(root) {
		tok, _ := firstToken(root[name])
		switch tok {
		case token.PACKAGE:
			fset := token.NewFileSet()
			if f, err := parser.ParseFile(fset, name, root[name], parser.PackageClauseOnly); err == nil {
				names[f.Name.Name] = true
			}
		case token.IMPORT, token.FUNC, token.TYPE, token.VAR, token.CONST:
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 || len(names) > 1 {
		return root, nil
	}
	pkg := "main"
	for n := range names {
		pkg = n
	}
	out := make(map[string][]byte, len(root))
	for k, v := range root {
		out[k] = v
	}
	fixes := make([]string, 0, len(missing))
	for _, name := range missing {
		src := root[name]
		_, off := firstToken(src)
		buf := make([]byte, 0, len(src)+len(pkg)+10)
		buf = append(buf, src[:off]...)
		buf = append(buf, "package "+pkg+"; "...)
		buf = append(buf, src[off:]...)
		out[name] = buf
		fixes = append(fixes, fmt.Sprintf("%s had no package clause, so kode-gopher added `package %s` (on line %d, so line numbers are unchanged); start every Go file with one", name, pkg, lineOf(src, off)))
	}
	return out, fixes
}

// firstToken returns the first non-comment token in src and its byte
// offset. Scan errors are ignored: the parser reports them later.
func firstToken(src []byte) (token.Token, int) {
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, 0)
	pos, tok, _ := s.Scan()
	if tok == token.EOF {
		return tok, 0
	}
	return tok, file.Offset(pos)
}

// lineOf returns the 1-based line number of byte offset off in src.
func lineOf(src []byte, off int) int {
	return bytes.Count(src[:off], []byte("\n")) + 1
}
