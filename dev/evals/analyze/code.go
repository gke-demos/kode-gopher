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

package analyze

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/scanner"
	"go/token"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// features is what one program contributes to the report.
type features struct {
	pkgCalls []string // "<import path>.<Func>" per call site
	chains   []string // "CoreV1().Pods().List()" per outermost method chain
	funcs    []funcBody
}

// funcBody is one function declaration, as statements ready for
// windowing.
type funcBody struct {
	name  string
	stmts []stmt
	// canon is the whole body, canonicalized (see canon).
	canon string
	src   string
}

// stmt is one top-level statement of a function body.
type stmt struct {
	toks []string // canonical tokens; local identifiers marked with localMark
	src  string   // the statement as printed
}

const localMark = "\x00"

// keepIdents are identifiers that mean the same in every program, so
// they are kept, not renamed: predeclared names plus err and ctx, which
// models use with one meaning.
var keepIdents = map[string]bool{}

func init() {
	for _, n := range strings.Fields(`err ctx nil true false iota any error string bool byte rune int int8 int16
		int32 int64 uint uint8 uint16 uint32 uint64 uintptr float32 float64 complex64 complex128 append cap clear
		close complex copy delete imag len make max min new panic print println real recover _`) {
		keepIdents[n] = true
	}
}

// defaultName guesses an unaliased import's package name: the last
// element, or the one before it for version directories. Kubernetes API
// group versions really are packages named v1, v1beta1, … (k8s.io/api/
// core/v1, …/apis/meta/v1); elsewhere a version element is a module's
// major version (k8s.io/klog/v2 is klog) or an API version (google.
// golang.org/api/compute/v1 is compute). A Cloud client's apivN directory
// takes its parent's name (container/apiv1 is container, monitoring/
// apiv3/v2 is monitoring).
var versionRE = regexp.MustCompile(`^v\d+((alpha|beta)\d*)?$`)

func defaultName(path string) string {
	elems := strings.Split(path, "/")
	if len(elems) > 1 && versionRE.MatchString(elems[len(elems)-1]) && !k8sAPIVersion(path) {
		elems = elems[:len(elems)-1]
	}
	last := elems[len(elems)-1]
	if strings.HasPrefix(last, "apiv") && len(elems) > 1 {
		return elems[len(elems)-2]
	}
	if i := strings.Index(last, ".v"); i > 0 { // gopkg.in/yaml.v3
		last = last[:i]
	}
	last = strings.TrimPrefix(last, "go-")
	last = strings.TrimSuffix(last, "-go") // github.com/googleapis/gax-go/v2 is gax
	return strings.ReplaceAll(last, "-", "")
}

// k8sAPIVersion reports whether path is a Kubernetes-style API group
// version package, whose name is the version itself.
func k8sAPIVersion(path string) bool {
	return strings.HasPrefix(path, "k8s.io/api/") || strings.Contains(path, "/apis/")
}

// inspect parses a program's .go files into features. Files that don't
// parse are skipped; ok reports whether any parsed.
func inspect(files map[string]string) (features, bool) {
	var f features
	fset := token.NewFileSet()
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	parsed := false
	for _, n := range names {
		if !strings.HasSuffix(n, ".go") {
			continue
		}
		file, err := parser.ParseFile(fset, n, files[n], 0)
		if err != nil {
			continue
		}
		parsed = true
		imports := importNames(file)
		f.pkgCalls = append(f.pkgCalls, pkgCalls(file, imports)...)
		f.chains = append(f.chains, chains(file, imports)...)
		for _, d := range file.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				f.funcs = append(f.funcs, newFuncBody(fset, fd, imports))
			}
		}
	}
	return f, parsed
}

// importNames maps each file-level package name to its import path.
func importNames(file *ast.File) map[string]string {
	out := map[string]string{}
	for _, im := range file.Imports {
		path, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			continue
		}
		name := defaultName(path)
		if im.Name != nil {
			name = im.Name.Name
		}
		if name != "_" && name != "." {
			out[name] = path
		}
	}
	return out
}

func pkgCalls(file *ast.File, imports map[string]string) []string {
	var out []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok {
				if path, ok := imports[id.Name]; ok {
					out = append(out, path+"."+sel.Sel.Name)
				}
			}
		}
		return true
	})
	return out
}

// chains finds outermost method-call chains of two or more calls:
// cs.CoreV1().Pods(ns).List(ctx, o) is "CoreV1().Pods().List()". A chain
// rooted at a package call keeps the package's name
// (kubernetes.NewForConfigOrDie(c).CoreV1() is
// "kubernetes.NewForConfigOrDie().CoreV1()"), one rooted at a function
// call starts at the first method (client().CoreV1().Pods() is
// "CoreV1().Pods()"). A lone package call is a pkgCall, not a chain.
func chains(file *ast.File, imports map[string]string) []string {
	var out []string
	inner := map[*ast.CallExpr]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || inner[call] {
			return true
		}
		var parts []string
		cur := call
		for {
			sel, ok := cur.Fun.(*ast.SelectorExpr)
			if !ok {
				break // rooted at a plain function call: client().CoreV1()
			}
			parts = append(parts, sel.Sel.Name+"()")
			if next, ok := sel.X.(*ast.CallExpr); ok {
				inner[next] = true
				cur = next
				continue
			}
			if id, ok := sel.X.(*ast.Ident); ok {
				if _, isPkg := imports[id.Name]; isPkg {
					parts[len(parts)-1] = id.Name + "." + parts[len(parts)-1]
				}
			}
			break
		}
		if len(parts) >= 2 {
			for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
				parts[i], parts[j] = parts[j], parts[i]
			}
			out = append(out, strings.Join(parts, "."))
		}
		return true
	})
	return out
}

func newFuncBody(fset *token.FileSet, fd *ast.FuncDecl, imports map[string]string) funcBody {
	fb := funcBody{name: fd.Name.Name}
	var all [][]string
	for _, s := range fd.Body.List {
		src := printNode(fset, s)
		st := stmt{toks: tokens(src, imports), src: src}
		fb.stmts = append(fb.stmts, st)
		all = append(all, st.toks)
	}
	fb.canon = canon(all)
	fb.src = printNode(fset, fd)
	return fb
}

func printNode(fset *token.FileSet, n ast.Node) string {
	var b bytes.Buffer
	_ = (&printer.Config{Mode: printer.UseSpaces | printer.TabIndent, Tabwidth: 8}).Fprint(&b, fset, n)
	return b.String()
}

// tokens scans printed Go into canonical tokens: literals become "_",
// comments vanish, and identifiers that name local values are marked
// for renaming. Package names become their import paths; kept as
// written: selected names (after "."), struct keys (before ":"), and
// keepIdents.
func tokens(src string, imports map[string]string) []string {
	var s scanner.Scanner
	fset := token.NewFileSet()
	file := fset.AddFile("", fset.Base(), len(src))
	s.Init(file, []byte(src), nil, 0)
	type tok struct {
		t   token.Token
		lit string
	}
	var raw []tok
	for {
		_, t, lit := s.Scan()
		if t == token.EOF {
			break
		}
		if t == token.SEMICOLON && lit == "\n" {
			continue
		}
		raw = append(raw, tok{t, lit})
	}
	out := make([]string, 0, len(raw))
	for i, r := range raw {
		switch {
		case r.t == token.STRING || r.t == token.INT || r.t == token.FLOAT || r.t == token.CHAR || r.t == token.IMAG:
			out = append(out, "_")
		case r.t == token.IDENT:
			prevDot := i > 0 && raw[i-1].t == token.PERIOD
			nextColon := i+1 < len(raw) && raw[i+1].t == token.COLON
			_, isPkg := imports[r.lit]
			nextDot := i+1 < len(raw) && raw[i+1].t == token.PERIOD
			switch {
			case isPkg && nextDot && !prevDot:
				// The import path, so corev1.Pod and v1.Pod read the same.
				out = append(out, imports[r.lit])
			case prevDot || nextColon || keepIdents[r.lit]:
				out = append(out, r.lit)
			default:
				out = append(out, localMark+r.lit)
			}
		case r.lit != "":
			out = append(out, r.lit)
		default:
			out = append(out, r.t.String())
		}
	}
	return out
}

// canon joins statements' tokens, renaming marked local identifiers to
// v1, v2, ... in order of first appearance, so `cfg, err :=
// rest.InClusterConfig()` and `config, err := rest.InClusterConfig()`
// read the same.
func canon(stmts [][]string) string {
	names := map[string]string{}
	var b strings.Builder
	for _, st := range stmts {
		for i, t := range st {
			if i > 0 {
				b.WriteByte(' ')
			}
			if strings.HasPrefix(t, localMark) {
				n, ok := names[t]
				if !ok {
					n = "v" + strconv.Itoa(len(names)+1)
					names[t] = n
				}
				t = n
			}
			b.WriteString(t)
		}
		b.WriteByte('\n')
	}
	return b.String()
}
