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

// Package importfix repairs the two import mistakes that fail most
// model-written builds, using the compiler's own errors as the oracle:
//
//   - `"os" imported and not used`: the import becomes a blank import,
//     `_ "os"`, which the compiler accepts and which keeps the
//     package's init side effects.
//   - `undefined: corev1`, where corev1 is used as a package qualifier
//     (`corev1.Pod`) and is a well-known package name (the known
//     table): the import is added.
//
// The compiler, not a heuristic, decides which imports are unused, so
// an import whose package name differs from its path (k8s.io/api/core/v1
// is package v1) is never mistaken for an unused one. Edits keep every
// line where it was: an unused import is rewritten in place, and an
// added one goes on the package clause's line. Compiler line numbers in
// a later failure still match the caller's source.
//
// Fix acts only when it can repair every diagnostic in the build
// output: otherwise the rebuild would fail anyway. Only root files
// (keys without a slash) are touched, and never the files kode-gopher
// generates (kg_*.go).
package importfix

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// known maps a package name that models use as a qualifier to the
// import path it means. Only unambiguous names: no `v1`, `rand`,
// `types` or `template`. Kubernetes entries use the aliases the
// client-go examples (and the models) use; every path is in the
// sandbox's prewarmed module graph, so adding one never needs a tidy.
var known = map[string]string{
	// Standard library.
	"bufio":     "bufio",
	"bytes":     "bytes",
	"context":   "context",
	"errors":    "errors",
	"fmt":       "fmt",
	"io":        "io",
	"log":       "log",
	"maps":      "maps",
	"math":      "math",
	"os":        "os",
	"regexp":    "regexp",
	"slices":    "slices",
	"sort":      "sort",
	"strconv":   "strconv",
	"strings":   "strings",
	"sync":      "sync",
	"time":      "time",
	"base64":    "encoding/base64",
	"hex":       "encoding/hex",
	"json":      "encoding/json",
	"filepath":  "path/filepath",
	"http":      "net/http",
	"url":       "net/url",
	"slog":      "log/slog",
	"atomic":    "sync/atomic",
	"tabwriter": "text/tabwriter",
	"utf8":      "unicode/utf8",
	// Kubernetes.
	"corev1":        "k8s.io/api/core/v1",
	"appsv1":        "k8s.io/api/apps/v1",
	"batchv1":       "k8s.io/api/batch/v1",
	"networkingv1":  "k8s.io/api/networking/v1",
	"policyv1":      "k8s.io/api/policy/v1",
	"rbacv1":        "k8s.io/api/rbac/v1",
	"storagev1":     "k8s.io/api/storage/v1",
	"autoscalingv2": "k8s.io/api/autoscaling/v2",
	"metav1":        "k8s.io/apimachinery/pkg/apis/meta/v1",
	"unstructured":  "k8s.io/apimachinery/pkg/apis/meta/v1/unstructured",
	"apierrors":     "k8s.io/apimachinery/pkg/api/errors",
	"resource":      "k8s.io/apimachinery/pkg/api/resource",
	"labels":        "k8s.io/apimachinery/pkg/labels",
	"fields":        "k8s.io/apimachinery/pkg/fields",
	"schema":        "k8s.io/apimachinery/pkg/runtime/schema",
	"intstr":        "k8s.io/apimachinery/pkg/util/intstr",
	"kubernetes":    "k8s.io/client-go/kubernetes",
	"rest":          "k8s.io/client-go/rest",
	"dynamic":       "k8s.io/client-go/dynamic",
	"clientcmd":     "k8s.io/client-go/tools/clientcmd",
	// kode-gopher and x/.
	"gkeutil":  "github.com/gke-demos/kode-gopher/sdk/gkeutil",
	"errgroup": "golang.org/x/sync/errgroup",
}

// diagRE matches one compiler diagnostic for a root file, as go build
// prints it from the module root: `./main.go:5:2: message`.
var diagRE = regexp.MustCompile(`^(?:\./)?([^/\s:]+\.go):(\d+):(\d+): (.*)$`)

var (
	// anyDiagRE matches any compiler diagnostic, in any file.
	anyDiagRE   = regexp.MustCompile(`^\S+\.go:\d+(:\d+)?: `)
	unusedRE    = regexp.MustCompile(`^"([^"]+)" imported(?: as \w+)? and not used$`)
	undefinedRE = regexp.MustCompile(`^undefined: (\w+)$`)
)

// diag is one diagnostic Fix acts on.
type diag struct {
	line, col int
	unused    string // import path, for "imported and not used"
	undefined string // identifier, for "undefined: X"
}

// Fix applies the repairs that the build's stderr calls for to files.
// It returns a copy of files with the changed files replaced, plus one
// note per change ("main.go: unused import \"os\" made blank"). It is
// all or nothing: unless every compiler diagnostic in stderr is one it
// repairs, in a root file it may change, it returns nil, nil, because
// a rebuild would only fail again. The same goes for a repaired file
// that doesn't parse.
func Fix(files map[string][]byte, stderr string) (map[string][]byte, []string) {
	byFile, ok := parseDiags(stderr)
	if !ok || len(byFile) == 0 {
		return nil, nil
	}
	out := make(map[string][]byte, len(files))
	for k, v := range files {
		out[k] = v
	}
	var notes []string
	for _, name := range sortedKeys(byFile) {
		src, ok := files[name]
		if !ok || strings.HasPrefix(name, "kg_") {
			return nil, nil
		}
		fixed, fileNotes := fixFile(name, src, byFile[name])
		if fixed == nil {
			return nil, nil
		}
		out[name] = fixed
		notes = append(notes, fileNotes...)
	}
	return out, notes
}

// parseDiags collects the diagnostics Fix handles, by file. ok is
// false if stderr holds any other compiler diagnostic, in any file.
func parseDiags(stderr string) (byFile map[string][]diag, ok bool) {
	byFile = map[string][]diag{}
	sc := bufio.NewScanner(strings.NewReader(stderr))
	for sc.Scan() {
		text := strings.TrimSpace(sc.Text())
		m := diagRE.FindStringSubmatch(text)
		if m == nil {
			if anyDiagRE.MatchString(text) {
				return nil, false
			}
			continue
		}
		line, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		d := diag{line: line, col: col}
		if u := unusedRE.FindStringSubmatch(m[4]); u != nil {
			d.unused = u[1]
		} else if u := undefinedRE.FindStringSubmatch(m[4]); u != nil {
			d.undefined = u[1]
		} else {
			return nil, false
		}
		byFile[m[1]] = append(byFile[m[1]], d)
	}
	return byFile, true
}

// edit replaces src[start:end] with text.
type edit struct {
	start, end int
	text       string
}

// fixFile repairs every diagnostic in diags, or returns nil.
func fixFile(name string, src []byte, diags []diag) ([]byte, []string) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, nil
	}
	tf := fset.File(f.Pos())
	edits, notes, ok := blanks(fset, tf, f, src, diags)
	if !ok {
		return nil, nil
	}
	names, ok := additions(fset, f, diags)
	if !ok {
		return nil, nil
	}
	var added strings.Builder
	for _, n := range names {
		path := known[n]
		spec := strconv.Quote(path)
		if lastElem(path) != n {
			spec = n + " " + spec
		}
		added.WriteString("; import " + spec)
		notes = append(notes, fmt.Sprintf("%s: added missing import %s", name, spec))
	}
	if added.Len() > 0 {
		at := tf.Offset(f.Name.End())
		edits = append(edits, edit{start: at, end: at, text: added.String()})
	}
	if len(edits) == 0 {
		return nil, nil
	}
	out := apply(src, edits)
	if _, err := parser.ParseFile(token.NewFileSet(), name, out, parser.SkipObjectResolution); err != nil {
		return nil, nil
	}
	return out, notes
}

// blanks turns each import spec the compiler reported unused into a
// blank import of the same path (`str "strings"` becomes
// `_ "strings"`). A blank import is never reported unused, and it
// keeps the package's init side effects, which an import can be there
// for (`embed` for //go:embed, an image decoder, a client-go auth
// plugin). ok is false if a reported spec can't be found.
func blanks(fset *token.FileSet, tf *token.File, f *ast.File, src []byte, diags []diag) ([]edit, []string, bool) {
	var edits []edit
	var notes []string
	for _, d := range diags {
		if d.unused == "" {
			continue
		}
		spec := findSpec(fset, f, d)
		if spec == nil {
			return nil, nil, false
		}
		// An unnamed import gets `_ ` before its path. A named or dot
		// import becomes `_ "path"` on the name's line, keeping any
		// newline between name and path: a dot import may put `.` and
		// the path on separate lines, and a lone `_` there would end
		// the spec (Go inserts a semicolon after an identifier).
		if spec.Name == nil {
			at := tf.Offset(spec.Path.Pos())
			edits = append(edits, edit{start: at, end: at, text: "_ "})
		} else {
			start, gapStart, end := tf.Offset(spec.Name.Pos()), tf.Offset(spec.Name.End()), tf.Offset(spec.Path.Pos())
			newlines := strings.Repeat("\n", strings.Count(string(src[gapStart:end]), "\n"))
			edits = append(edits, edit{start: start, end: tf.Offset(spec.Path.End()), text: "_ " + spec.Path.Value + newlines})
		}
		notes = append(notes, fmt.Sprintf("%s: unused import %q made blank (_ %q)", tf.Name(), d.unused, d.unused))
	}
	return edits, notes, true
}

// findSpec returns the import spec at the diagnostic's position whose
// path matches.
func findSpec(fset *token.FileSet, f *ast.File, d diag) *ast.ImportSpec {
	for _, spec := range f.Imports {
		p := fset.Position(spec.Pos())
		if p.Line != d.line || p.Column != d.col {
			continue
		}
		if path, err := strconv.Unquote(spec.Path.Value); err == nil && path == d.unused {
			return spec
		}
	}
	return nil
}

// additions returns the known names to import: every reported
// `undefined: X` position must be the X of a selector (`X.Sel`), and
// the file must not already import something as X. ok is false if any
// reported name doesn't qualify.
func additions(fset *token.FileSet, f *ast.File, diags []diag) ([]string, bool) {
	qualifiers := map[string]map[[2]int]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok {
				p := fset.Position(id.Pos())
				if qualifiers[id.Name] == nil {
					qualifiers[id.Name] = map[[2]int]bool{}
				}
				qualifiers[id.Name][[2]int{p.Line, p.Column}] = true
			}
		}
		return true
	})
	imported := map[string]bool{}
	for _, spec := range f.Imports {
		if spec.Name != nil {
			imported[spec.Name.Name] = true
		} else if path, err := strconv.Unquote(spec.Path.Value); err == nil {
			imported[lastElem(path)] = true
		}
	}
	names := map[string]bool{}
	for _, d := range diags {
		n := d.undefined
		if n == "" {
			continue
		}
		if _, ok := known[n]; !ok || imported[n] || !qualifiers[n][[2]int{d.line, d.col}] {
			return nil, false
		}
		names[n] = true
	}
	return sortedKeys(names), true
}

// apply performs edits on a copy of src, latest first so earlier
// offsets stay valid.
func apply(src []byte, edits []edit) []byte {
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].start > edits[j].start })
	out := append([]byte(nil), src...)
	for _, e := range edits {
		out = append(out[:e.start], append([]byte(e.text), out[e.end:]...)...)
	}
	return out
}

// lastElem is an import path's last element: the package name for the
// standard library and for every Known path except the aliased ones.
func lastElem(path string) string {
	return path[strings.LastIndex(path, "/")+1:]
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
