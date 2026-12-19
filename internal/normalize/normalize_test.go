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

package normalize_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gke-demos/kode-gopher/internal/normalize"
	"github.com/gke-demos/kode-gopher/internal/wrapper"
)

func single(src []byte) map[string][]byte { return map[string][]byte{"main.go": src} }

func TestNormalize_VerbatimPassesThrough(t *testing.T) {
	src := []byte(`package main

import "fmt"

func main() { fmt.Println("hi") }
`)
	got, err := normalize.Normalize(single(src), normalize.Options{})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if got.Mode != normalize.ModeVerbatim {
		t.Errorf("Mode = %s, want verbatim", got.Mode)
	}
	if len(got.Files) != 1 {
		t.Errorf("len(Files) = %d, want 1; got keys %v", len(got.Files), keys(got.Files))
	}
	if string(got.Files["main.go"]) != string(src) {
		t.Errorf("main.go body mutated\n got: %q\nwant: %q", got.Files["main.go"], src)
	}
}

func TestNormalize_WrappedRewritesPackageAndShipsWrapper(t *testing.T) {
	src := []byte(`package kode_gopher_snippet

import "context"

func run(ctx context.Context) (any, error) {
	return map[string]int{"answer": 42}, nil
}
`)
	got, err := normalize.Normalize(single(src), normalize.Options{})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if got.Mode != normalize.ModeWrapped {
		t.Errorf("Mode = %s, want wrapped", got.Mode)
	}
	if len(got.Files) != 2 {
		t.Fatalf("len(Files) = %d, want 2; got keys %v", len(got.Files), keys(got.Files))
	}
	main := string(got.Files["main.go"])
	if !strings.HasPrefix(main, "package main") {
		t.Errorf("main.go does not start with `package main`:\n%s", main)
	}
	if !strings.Contains(main, "func run(ctx context.Context) (any, error)") {
		t.Errorf("main.go lost run signature:\n%s", main)
	}
	wrap, ok := got.Files[wrapper.Filename]
	if !ok {
		t.Fatalf("missing wrapper file %q; have %v", wrapper.Filename, keys(got.Files))
	}
	if !strings.Contains(string(wrap), "func main()") {
		t.Errorf("wrapper missing func main():\n%s", wrap)
	}
}

func TestNormalize_WrappedRequiresRun(t *testing.T) {
	src := []byte(`package kode_gopher_snippet

import "context"

func helper(ctx context.Context) error { return nil }
`)
	_, err := normalize.Normalize(single(src), normalize.Options{})
	if err == nil {
		t.Fatalf("expected error for missing run func, got nil")
	}
	if !strings.Contains(err.Error(), "func run") {
		t.Errorf("error should mention 'func run', got: %v", err)
	}
}

func TestNormalize_ParseErrorSurfaces(t *testing.T) {
	src := []byte(`this is not Go`)
	_, err := normalize.Normalize(single(src), normalize.Options{})
	if err == nil {
		t.Fatalf("expected parse error, got nil")
	}
	if !strings.Contains(err.Error(), "parse") {
		t.Errorf("error should mention parse, got: %v", err)
	}
}

func TestNormalize_VerbatimWithRunStaysVerbatim(t *testing.T) {
	// A package-main file that happens to declare `func run`. Verbatim
	// path doesn't care — the user owns the contract.
	src := []byte(`package main

import "context"

func run(ctx context.Context) (any, error) { return nil, nil }
func main() { _, _ = run(context.Background()) }
`)
	got, err := normalize.Normalize(single(src), normalize.Options{})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if got.Mode != normalize.ModeVerbatim {
		t.Errorf("Mode = %s, want verbatim", got.Mode)
	}
	if _, ok := got.Files[wrapper.Filename]; ok {
		t.Errorf("verbatim mode should not ship wrapper file")
	}
}

func TestNormalize_ExtraImportsAddsCompanionFile(t *testing.T) {
	src := []byte(`package kode_gopher_snippet

import "context"

func run(ctx context.Context) (any, error) { return nil, nil }
`)
	got, err := normalize.Normalize(single(src), normalize.Options{
		ExtraImports: []string{"cloud.google.com/go/bigquery", "cloud.google.com/go/secretmanager/apiv1"},
	})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	body, ok := got.Files["kg_extra_imports.go"]
	if !ok {
		t.Fatalf("expected kg_extra_imports.go, got keys %v", keys(got.Files))
	}
	s := string(body)
	if !strings.HasPrefix(s, "// Code generated") {
		t.Errorf("companion missing generated header:\n%s", s)
	}
	if !strings.Contains(s, "package main") {
		t.Errorf("companion missing `package main`:\n%s", s)
	}
	for _, want := range []string{
		`_ "cloud.google.com/go/bigquery"`,
		`_ "cloud.google.com/go/secretmanager/apiv1"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("companion missing blank import %q:\n%s", want, s)
		}
	}
}

func TestNormalize_ExtraImportsEmptyOmitsFile(t *testing.T) {
	src := []byte(`package main
func main() {}
`)
	got, err := normalize.Normalize(single(src), normalize.Options{ExtraImports: nil})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if _, ok := got.Files["kg_extra_imports.go"]; ok {
		t.Errorf("expected no kg_extra_imports.go when ExtraImports is empty; keys %v", keys(got.Files))
	}
}

// --- Multi-file test cases (slice 4) ---

func TestNormalize_MultiFile_WrappedRewritesAllRoot(t *testing.T) {
	// Two root files sharing package `snippet`; one has run, one has
	// a helper. Both must have their package decl rewritten to `main`
	// (Go same-package rule), and the wrapper must land at root.
	files := map[string][]byte{
		"main.go": []byte(`package snippet

import "context"

func run(ctx context.Context) (any, error) {
	return helper(), nil
}
`),
		"util.go": []byte(`package snippet

func helper() int { return 42 }
`),
	}
	got, err := normalize.Normalize(files, normalize.Options{})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if got.Mode != normalize.ModeWrapped {
		t.Errorf("Mode = %s, want wrapped", got.Mode)
	}
	// Both root files present, both rewritten.
	for _, name := range []string{"main.go", "util.go"} {
		body := string(got.Files[name])
		if !strings.HasPrefix(body, "package main") {
			t.Errorf("%s not rewritten to `package main`:\n%s", name, body)
		}
	}
	if _, ok := got.Files[wrapper.Filename]; !ok {
		t.Errorf("wrapper missing; keys %v", keys(got.Files))
	}
}

func TestNormalize_MultiFile_SubdirPackagesPassThrough(t *testing.T) {
	// Root wraps to main; a helper package lives in a subdirectory.
	// Subdir file must pass through UNCHANGED (still `package helper`).
	files := map[string][]byte{
		"main.go": []byte(`package snippet

import (
	"context"
	"u/helper"
)

func run(ctx context.Context) (any, error) { return helper.Answer(), nil }
`),
		"helper/util.go": []byte(`package helper

func Answer() int { return 42 }
`),
	}
	got, err := normalize.Normalize(files, normalize.Options{})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	// Root is rewritten.
	if !strings.HasPrefix(string(got.Files["main.go"]), "package main") {
		t.Errorf("root main.go not rewritten to `package main`:\n%s", got.Files["main.go"])
	}
	// Subdir passes through UNCHANGED.
	sub, ok := got.Files["helper/util.go"]
	if !ok {
		t.Fatalf("subdir file dropped; keys %v", keys(got.Files))
	}
	if !strings.HasPrefix(string(sub), "package helper") {
		t.Errorf("subdir file's package decl mutated:\n%s", sub)
	}
}

func TestNormalize_MultiFile_MixedRootPackagesRejected(t *testing.T) {
	files := map[string][]byte{
		"main.go":  []byte(`package snippet` + "\n" + `import "context"` + "\n" + `func run(ctx context.Context) (any, error) { return nil, nil }`),
		"other.go": []byte(`package different` + "\n" + `func Ignored() {}`),
	}
	_, err := normalize.Normalize(files, normalize.Options{})
	if err == nil {
		t.Fatal("expected error for mixed root package names, got nil")
	}
	if !strings.Contains(err.Error(), "share a package name") {
		t.Errorf("error should mention shared package name, got: %v", err)
	}
}

func TestNormalize_MultiFile_MultipleRunRejected(t *testing.T) {
	files := map[string][]byte{
		"a.go": []byte(`package snippet` + "\n" + `import "context"` + "\n" + `func run(ctx context.Context) (any, error) { return 1, nil }`),
		"b.go": []byte(`package snippet` + "\n" + `import "context"` + "\n" + `func run(ctx context.Context) (any, error) { return 2, nil }`),
	}
	_, err := normalize.Normalize(files, normalize.Options{})
	if err == nil {
		t.Fatal("expected error for multiple run funcs, got nil")
	}
	if !strings.Contains(err.Error(), "run") {
		t.Errorf("error should mention run, got: %v", err)
	}
}

func TestNormalize_MultiFile_VerbatimMultipleMainRejected(t *testing.T) {
	files := map[string][]byte{
		"a.go": []byte(`package main` + "\n" + `func main() {}`),
		"b.go": []byte(`package main` + "\n" + `func main() {}`),
	}
	_, err := normalize.Normalize(files, normalize.Options{})
	if err == nil {
		t.Fatal("expected error for multiple main funcs, got nil")
	}
	if !strings.Contains(err.Error(), "main") {
		t.Errorf("error should mention main, got: %v", err)
	}
}

func TestNormalize_MultiFile_NoRootFilesRejected(t *testing.T) {
	files := map[string][]byte{
		"helper/util.go": []byte(`package helper` + "\n" + `func Hi() {}`),
	}
	_, err := normalize.Normalize(files, normalize.Options{})
	if err == nil {
		t.Fatal("expected error for no root files, got nil")
	}
	if !strings.Contains(err.Error(), "root") {
		t.Errorf("error should mention root, got: %v", err)
	}
}

func TestNormalize_EmptyInputRejected(t *testing.T) {
	_, err := normalize.Normalize(nil, normalize.Options{})
	if err == nil {
		t.Fatal("expected error for empty input, got nil")
	}
}

func TestNormalize_ReservedPathsRejected(t *testing.T) {
	mainSrc := []byte("package main\nfunc main() {}\n")
	for _, reserved := range []string{
		"persist",
		"persist/helper.go",
		"./persist/helper.go",
		".kode-gopher",
		".kode-gopher/result.json",
	} {
		files := map[string][]byte{
			"main.go": mainSrc,
			reserved:  []byte("package helper\n"),
		}
		_, err := normalize.Normalize(files, normalize.Options{})
		if err == nil {
			t.Fatalf("expected Normalize to reject reserved key %q, got nil", reserved)
		}
		if !strings.Contains(err.Error(), "reserved") {
			t.Fatalf("expected error for %q to mention reserved, got: %v", reserved, err)
		}
	}

	// Non-reserved lookalikes must still pass.
	okFiles := map[string][]byte{
		"main.go":           mainSrc,
		"persistent.go":     []byte("package main\n"),
		"helper/persist.go": []byte("package helper\n"),
	}
	if _, err := normalize.Normalize(okFiles, normalize.Options{}); err != nil {
		t.Fatalf("expected lookalike paths to be accepted, got: %v", err)
	}
}

func keys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A `package main` file with `func run` and no `func main` is a
// snippet: the wrapper supplies main. It used to be rejected as a
// verbatim program without main (1,244 calls in the 12,498-call
// triage-eval corpus).
func TestNormalize_PackageMainWithRunIsWrapped(t *testing.T) {
	src := []byte(`package main

import "context"

func run(ctx context.Context) (any, error) { return 42, nil }
`)
	got, err := normalize.Normalize(single(src), normalize.Options{})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if got.Mode != normalize.ModeWrapped {
		t.Errorf("Mode = %s, want wrapped", got.Mode)
	}
	if _, ok := got.Files[wrapper.Filename]; !ok {
		t.Errorf("wrapped mode must ship %s; got keys %v", wrapper.Filename, keys(got.Files))
	}
	if string(got.Files["main.go"]) != string(src) {
		t.Errorf("main.go should ship byte for byte (it's already package main)\n got: %q\nwant: %q", got.Files["main.go"], src)
	}
	if len(got.Fixes) != 0 {
		t.Errorf("Fixes = %q, want none", got.Fixes)
	}
}

func TestNormalize_PackageMainWithoutMainOrRunRejected(t *testing.T) {
	src := []byte("package main\n\nfunc helper() {}\n")
	_, err := normalize.Normalize(single(src), normalize.Options{})
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	for _, want := range []string{"func main", "func run(ctx context.Context) (any, error)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %q", err, want)
		}
	}
}

// A run the wrapper can't call fails in normalize with a message about
// the user's file, not as a compile error inside kg_wrapper.go.
func TestNormalize_RunSignatureMismatchRejected(t *testing.T) {
	for _, tc := range []struct{ name, src, want string }{
		{"no results", "package snippet\nimport \"context\"\nfunc run(ctx context.Context) {}\n", "takes 1 parameter(s) and returns 0 result(s)"},
		{"error only", "package snippet\nimport \"context\"\nfunc run(ctx context.Context) error { return nil }\n", "returns 1 result(s)"},
		{"no ctx", "package snippet\nfunc run() (any, error) { return nil, nil }\n", "takes 0 parameter(s)"},
		{"two params", "package main\nimport \"context\"\nfunc run(ctx context.Context, ns string) (any, error) { return nil, nil }\n", "takes 2 parameter(s)"},
		{"grouped params", "package main\nfunc run(a, b int) (any, error) { return nil, nil }\n", "takes 2 parameter(s)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := normalize.Normalize(single([]byte(tc.src)), normalize.Options{})
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			for _, want := range []string{"main.go", tc.want, "func run(ctx context.Context) (any, error)"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q should mention %q", err, want)
				}
			}
		})
	}
}

// Shapes the wrapper's `value, err := run(ctx)` compiles with stay
// accepted: only the parameter and result counts are checked.
func TestNormalize_RunSignatureVariantsAccepted(t *testing.T) {
	for _, src := range []string{
		"package snippet\nimport \"context\"\nfunc run(ctx context.Context) (result any, err error) { return nil, nil }\n",
		"package snippet\nimport \"context\"\nfunc run(ctx context.Context) ([]string, error) { return nil, nil }\n",
		"package snippet\nimport \"context\"\nfunc run(_ context.Context) (interface{}, error) { return nil, nil }\n",
		"package snippet\nimport \"context\"\nfunc run(ctx context.Context, opts ...string) (any, error) { return nil, nil }\n",
		"package snippet\nimport \"context\"\nfunc run(ctxs ...context.Context) (any, error) { return nil, nil }\n",
	} {
		if _, err := normalize.Normalize(single([]byte(src)), normalize.Options{}); err != nil {
			t.Errorf("Normalize(%q): %v", src, err)
		}
	}
}

// A snippet with no package clause gets one on the line of its first
// declaration, so compiler line numbers still match what the model
// wrote. It used to fail to parse (414 calls in the corpus).
func TestNormalize_MissingPackageClauseAdded(t *testing.T) {
	src := "// Lists pods.\nimport (\n\t\"context\"\n)\n\nfunc run(ctx context.Context) (any, error) {\n\treturn nil, nil\n}\n"
	got, err := normalize.Normalize(single([]byte(src)), normalize.Options{})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if got.Mode != normalize.ModeWrapped {
		t.Errorf("Mode = %s, want wrapped", got.Mode)
	}
	want := "// Lists pods.\npackage main; import (\n\t\"context\"\n)\n\nfunc run(ctx context.Context) (any, error) {\n\treturn nil, nil\n}\n"
	if string(got.Files["main.go"]) != want {
		t.Errorf("main.go\n got: %q\nwant: %q", got.Files["main.go"], want)
	}
	if len(got.Fixes) != 1 || !strings.Contains(got.Fixes[0], "main.go") || !strings.Contains(got.Fixes[0], "package main") || !strings.Contains(got.Fixes[0], "line 2") {
		t.Errorf("Fixes = %q, want one note naming main.go, `package main` and line 2", got.Fixes)
	}
}

func TestNormalize_MissingPackageClauseFullProgram(t *testing.T) {
	src := "import \"fmt\"\n\nfunc main() { fmt.Println(1) }\n"
	got, err := normalize.Normalize(single([]byte(src)), normalize.Options{})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if got.Mode != normalize.ModeVerbatim {
		t.Errorf("Mode = %s, want verbatim", got.Mode)
	}
	if !strings.HasPrefix(string(got.Files["main.go"]), "package main; import \"fmt\"\n") {
		t.Errorf("main.go = %q", got.Files["main.go"])
	}
}

// In a multi-file call, the missing clause takes the other root files'
// package name; if they disagree there's no unambiguous name, and the
// file is left to fail as before.
func TestNormalize_MissingPackageClauseMultiFile(t *testing.T) {
	files := map[string][]byte{
		"main.go":   []byte("package snippet\nimport \"context\"\nfunc run(ctx context.Context) (any, error) { return helper(), nil }\n"),
		"helper.go": []byte("func helper() int { return 1 }\n"),
	}
	got, err := normalize.Normalize(files, normalize.Options{})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if got.Mode != normalize.ModeWrapped || len(got.Fixes) != 1 || !strings.Contains(got.Fixes[0], "package snippet") {
		t.Errorf("Mode = %s, Fixes = %q; want wrapped and one `package snippet` fix", got.Mode, got.Fixes)
	}

	files["other.go"] = []byte("package other\n")
	if _, err := normalize.Normalize(files, normalize.Options{}); err == nil {
		t.Error("disagreeing package names: expected an error, got nil")
	}
}

// The new shapes compile together with the real wrapper: the
// package-main snippet and the snippet that had no package clause.
func TestNormalize_AutoWrappedOutputBuilds(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not on PATH")
	}
	for name, src := range map[string]string{
		"package-main": "package main\n\nimport \"context\"\n\nfunc run(ctx context.Context) (any, error) { return 42, nil }\n",
		"no-package":   "import \"context\"\n\nfunc run(ctx context.Context) (any, error) { return 42, nil }\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := normalize.Normalize(single([]byte(src)), normalize.Options{})
			if err != nil {
				t.Fatalf("Normalize: %v", err)
			}
			dir := t.TempDir()
			got.Files["go.mod"] = []byte("module kode_gopher_user\n\ngo 1.26\n")
			for k, v := range got.Files {
				if err := os.WriteFile(filepath.Join(dir, k), v, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "run"), ".")
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go build: %v\n%s", err, out)
			}
		})
	}
}

// Wrapped mode renames the package in place: blank lines, comments and
// layout survive, so compiler line numbers match the caller's source.
// It used to reprint the file with go/printer, which collapsed blank
// lines and moved later code up.
func TestNormalize_WrappedKeepsLayout(t *testing.T) {
	src := "package snippet\nimport \"context\"\n\n\n\nfunc run(ctx context.Context) (any, error) {   return 1, nil }\n"
	got, err := normalize.Normalize(single([]byte(src)), normalize.Options{})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if want := strings.Replace(src, "package snippet", "package main", 1); string(got.Files["main.go"]) != want {
		t.Errorf("main.go\n got: %q\nwant: %q", got.Files["main.go"], want)
	}
}
