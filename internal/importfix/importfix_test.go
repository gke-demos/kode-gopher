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

package importfix

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// goBuild builds files as a module in a temp dir and returns go
// build's combined output ("" on success).
func goBuild(t *testing.T, files map[string][]byte) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not on PATH")
	}
	dir := t.TempDir()
	files["go.mod"] = []byte("module kode_gopher_user\n\ngo 1.26\n")
	for k, v := range files {
		if err := os.WriteFile(filepath.Join(dir, k), v, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("go", "build", "-o", filepath.Join(dir, "bin"), ".")
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err == nil {
		return ""
	}
	return string(out)
}

// The compiler is the oracle: its stderr for unused and missing
// imports drives Fix, and the fixed source builds.
func TestFixWithRealCompiler(t *testing.T) {
	src := `package main

import (
	"fmt"
	"os"
	str "strings"; "sort"
)
import "bytes"

func main() {
	fmt.Println(strconv.Itoa(1), time.Second)
}
`
	stderr := goBuild(t, map[string][]byte{"main.go": []byte(src)})
	for _, want := range []string{`"os" imported and not used`, `"strings" imported as str and not used`, `"sort" imported and not used`, `"bytes" imported and not used`, "undefined: strconv", "undefined: time"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("precondition: go build output lacks %q:\n%s", want, stderr)
		}
	}

	fixed, notes := Fix(map[string][]byte{"main.go": []byte(src)}, stderr)
	if fixed == nil {
		t.Fatalf("Fix changed nothing; stderr:\n%s", stderr)
	}
	if out := goBuild(t, map[string][]byte{"main.go": fixed["main.go"]}); out != "" {
		t.Fatalf("fixed source still fails to build:\n%s\nsource:\n%s", out, fixed["main.go"])
	}
	if got, want := strings.Count(string(fixed["main.go"]), "\n"), strings.Count(src, "\n"); got != want {
		t.Errorf("fixed source has %d lines, want %d (line numbers must not move)", got, want)
	}
	joined := strings.Join(notes, "\n")
	for _, want := range []string{`unused import "os" made blank`, `unused import "strings" made blank`, `unused import "sort" made blank`, `unused import "bytes" made blank`, `added missing import "strconv"`, `added missing import "time"`} {
		if !strings.Contains(joined, want) {
			t.Errorf("notes lack %q:\n%s", want, joined)
		}
	}
}

// With an error Fix can't repair, a rebuild would fail anyway, so Fix
// declines and the model sees the compiler's full output.
func TestFixDeclinesWhenOtherErrorsRemain(t *testing.T) {
	src := "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\ntype T struct{ A int }\n\nfunc main() {\n\tvar t T\n\tfmt.Println(t.B)\n}\n"
	stderr := goBuild(t, map[string][]byte{"main.go": []byte(src)})
	if !strings.Contains(stderr, `"os" imported and not used`) || !strings.Contains(stderr, "t.B undefined") {
		t.Fatalf("precondition: %s", stderr)
	}
	if fixed, notes := Fix(map[string][]byte{"main.go": []byte(src)}, stderr); fixed != nil || notes != nil {
		t.Errorf("Fix = %q, %q; want nil, nil", fixed, notes)
	}
}

// An import kept for its side effect (here //go:embed) is reported
// unused; the blank import keeps it, where deleting it would break the
// build.
func TestFixKeepsSideEffectImports(t *testing.T) {
	src := "package main\n\nimport \"embed\"\n\n//go:embed main.go\nvar s string\n\nfunc main() { println(s) }\n"
	stderr := goBuild(t, map[string][]byte{"main.go": []byte(src)})
	if !strings.Contains(stderr, `"embed" imported and not used`) {
		t.Fatalf("precondition: %s", stderr)
	}
	fixed, _ := Fix(map[string][]byte{"main.go": []byte(src)}, stderr)
	if fixed == nil {
		t.Fatal("Fix changed nothing")
	}
	if out := goBuild(t, map[string][]byte{"main.go": fixed["main.go"]}); out != "" {
		t.Fatalf("fixed source fails to build:\n%s", out)
	}
}

func TestFixKubernetesAliases(t *testing.T) {
	src := "package main\n\nimport (\n\t\"context\"\n\tv1 \"k8s.io/api/core/v1\"\n\t\"k8s.io/client-go/kubernetes\"\n)\n\nfunc run(ctx context.Context) (any, error) {\n\tvar p corev1.Pod\n\t_ = metav1.ListOptions{}\n\treturn p, nil\n}\n"
	stderr := "# kode_gopher_user\n" +
		"./main.go:5:2: \"k8s.io/api/core/v1\" imported as v1 and not used\n" +
		"./main.go:6:2: \"k8s.io/client-go/kubernetes\" imported and not used\n" +
		"./main.go:10:8: undefined: corev1\n" +
		"./main.go:11:6: undefined: metav1\n"
	fixed, notes := Fix(map[string][]byte{"main.go": []byte(src)}, stderr)
	if fixed == nil {
		t.Fatal("Fix changed nothing")
	}
	got := string(fixed["main.go"])
	want := "package main; import corev1 \"k8s.io/api/core/v1\"; import metav1 \"k8s.io/apimachinery/pkg/apis/meta/v1\"\n\nimport (\n\t\"context\"\n\t_ \"k8s.io/api/core/v1\"\n\t_ \"k8s.io/client-go/kubernetes\"\n)\n"
	if !strings.HasPrefix(got, want) {
		t.Errorf("fixed source\n got: %q\nwant prefix: %q", got, want)
	}
	if len(notes) != 4 {
		t.Errorf("notes = %q, want 4", notes)
	}
}

// Fix acts only where it is certain: an unknown or ambiguous name, a
// name not used as a qualifier, a position that doesn't match, a
// subdirectory or generated file, and other errors are left alone.
func TestFixLeavesUncertainCasesAlone(t *testing.T) {
	src := []byte("package main\n\nimport \"os\"\n\nfunc main() {\n\tx := v1.Pod{}\n\t_ = foo.Bar\n\tjson := 1\n\t_ = json\n\t_ = strings\n}\n")
	for name, stderr := range map[string]string{
		"ambiguous v1":        "./main.go:6:7: undefined: v1\n",
		"unknown name":        "./main.go:7:6: undefined: foo\n",
		"not a qualifier":     "./main.go:10:6: undefined: strings\n",
		"wrong position":      "./main.go:4:2: \"os\" imported and not used\n",
		"wrong path":          "./main.go:3:8: \"fmt\" imported and not used\n",
		"other error":         "./main.go:6:2: declared and not used: x\n",
		"subdirectory":        "helper/h.go:3:8: \"os\" imported and not used\n",
		"file not in the map": "./other.go:3:8: \"os\" imported and not used\n",
		"no diagnostics":      "go: some module error\n",
	} {
		t.Run(name, func(t *testing.T) {
			fixed, notes := Fix(map[string][]byte{"main.go": src, "helper/h.go": src}, stderr)
			if fixed != nil || notes != nil {
				t.Errorf("Fix(%q) = %q, %q; want nil, nil", stderr, fixed, notes)
			}
		})
	}
	if fixed, _ := Fix(map[string][]byte{"kg_wrapper.go": src}, "./kg_wrapper.go:3:8: \"os\" imported and not used\n"); fixed != nil {
		t.Error("Fix rewrote a generated kg_ file")
	}
}

func TestFixLoneImportDecl(t *testing.T) {
	src := "package main\nimport \"os\"; import \"fmt\"\nfunc main() { fmt.Println() }\n"
	fixed, _ := Fix(map[string][]byte{"main.go": []byte(src)}, "./main.go:2:8: \"os\" imported and not used\n")
	if fixed == nil {
		t.Fatal("Fix changed nothing")
	}
	if want := "package main\nimport _ \"os\"; import \"fmt\"\nfunc main() { fmt.Println() }\n"; string(fixed["main.go"]) != want {
		t.Errorf("got %q, want %q", fixed["main.go"], want)
	}
	if out := goBuild(t, map[string][]byte{"main.go": fixed["main.go"]}); out != "" {
		t.Errorf("fixed source fails to build:\n%s", out)
	}
}

// A spec followed by a comment and a `;` on the same line still builds:
// the spec is rewritten in place, so nothing around it moves.
func TestFixSpecWithCommentAndSemicolon(t *testing.T) {
	src := "package main\n\nimport \"os\" /* x */; import \"fmt\"\n\nfunc main() { fmt.Println() }\n"
	stderr := goBuild(t, map[string][]byte{"main.go": []byte(src)})
	fixed, _ := Fix(map[string][]byte{"main.go": []byte(src)}, stderr)
	if fixed == nil {
		t.Fatalf("Fix changed nothing; stderr:\n%s", stderr)
	}
	if out := goBuild(t, map[string][]byte{"main.go": fixed["main.go"]}); out != "" {
		t.Fatalf("fixed source fails to build:\n%s\n%s", out, fixed["main.go"])
	}
}

// A dot import may put `.` and the path on separate lines; making it
// blank must keep that newline, so later lines don't move.
func TestFixMultilineDotImport(t *testing.T) {
	src := "package main\n\nimport (\n\t\"fmt\"\n\t.\n\t\"os\"\n)\n\nfunc main() { fmt.Println(undefinedOnLine10) }\n"
	stderr := goBuild(t, map[string][]byte{"main.go": []byte(src)})
	if !strings.Contains(stderr, `main.go:5:2: "os" imported and not used`) {
		t.Fatalf("precondition: %s", stderr)
	}
	// Only the unused import, so Fix acts.
	fixed, _ := Fix(map[string][]byte{"main.go": []byte(src)}, "./main.go:5:2: \"os\" imported and not used\n")
	if fixed == nil {
		t.Fatal("Fix changed nothing")
	}
	if want := strings.Replace(src, "\t.\n\t\"os\"\n", "\t_ \"os\"\n\n", 1); string(fixed["main.go"]) != want {
		t.Errorf("got %q, want %q", fixed["main.go"], want)
	}
	if out := goBuild(t, map[string][]byte{"main.go": fixed["main.go"]}); !strings.Contains(out, "main.go:9:27: undefined: undefinedOnLine10") {
		t.Errorf("the remaining error should still be reported on line 9:\n%s", out)
	}
}
