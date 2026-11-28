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

package runner

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func moduleRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(wd)
}

func buildTestRunnerBin(t *testing.T, modDir string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "kg-yaegi2")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/kg-yaegi2")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build kg-yaegi2: %v\n%s", err, out)
	}
	return bin
}

func TestInspectAOTVersion(t *testing.T) {
	rep := InspectAOTVersion()
	if rep.HostGoVersion != runtime.Version() {
		t.Fatalf("HostGoVersion = %q, want %q", rep.HostGoVersion, runtime.Version())
	}
	if len(rep.AOTGoVersions) == 0 {
		t.Fatalf("expected registered AOT Go versions, got empty")
	}
	if !rep.AllowStaleCheckOK {
		t.Fatalf("AllowStaleCheckOK = false (%s), want true", rep.AllowStaleCheckErr)
	}

	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("json.Marshal(AOTVersionReport): %v", err)
	}
	var decoded AOTVersionReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(AOTVersionReport): %v", err)
	}
	if decoded.HostGoVersion != rep.HostGoVersion || decoded.PatchDrift != rep.PatchDrift {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", decoded, rep)
	}
}

func TestRunOneShotVMAndAOT(t *testing.T) {
	tmp := t.TempDir()
	snippet := filepath.Join(tmp, "hello.go")
	src := `package main

import "fmt"

func main() {
	fmt.Println("hello-yaegi-v2")
}
`
	if err := os.WriteFile(snippet, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, aot := range []bool{false, true} {
		var errBuf bytes.Buffer
		res := RunOneShot(OneShotOptions{
			Target:        snippet,
			Dir:           moduleRoot(t),
			AOT:           aot,
			AllowStaleAOT: true,
			Stderr:        &errBuf,
		})
		if res.ExitCode != 0 {
			t.Fatalf("aot=%v: exit=%d err=%q stderr=%q", aot, res.ExitCode, res.Error, errBuf.String())
		}
		if res.TotalMS <= 0 {
			t.Fatalf("aot=%v: expected positive TotalMS, got %v", aot, res.TotalMS)
		}
	}
}

func TestRunOneShotParseError(t *testing.T) {
	tmp := t.TempDir()
	bad := filepath.Join(tmp, "bad.go")
	if err := os.WriteFile(bad, []byte("package main\nfunc main( {\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var errBuf bytes.Buffer
	res := RunOneShot(OneShotOptions{
		Target: bad,
		Dir:    moduleRoot(t),
		Stderr: &errBuf,
	})
	if res.ExitCode == 0 {
		t.Fatalf("expected non-zero exit for invalid Go source, got 0")
	}
	if res.Error == "" {
		t.Fatalf("expected non-empty error message for invalid Go source")
	}
}

func TestCompareResultsCases(t *testing.T) {
	ok := compareResults(procResult{stdout: "hi\n", code: 0}, procResult{stdout: "hi\n", code: 0}, false)
	if ok.Status != "ok" {
		t.Fatalf("exact match: got %q, want ok", ok.Status)
	}

	panicOK := compareResults(procResult{stdout: "before\n", code: 2}, procResult{stdout: "before\n", code: 1}, false)
	if panicOK.Status != "ok" {
		t.Fatalf("panic match: got %q, want ok", panicOK.Status)
	}

	wrong := compareResults(procResult{stdout: "a\nb\n", code: 0}, procResult{stdout: "a\nc\n", code: 0}, true)
	if wrong.Status != "WRONG" || !strings.Contains(wrong.Detail, "line 2") {
		t.Fatalf("wrong stdout: got %+v", wrong)
	}

	errRes := compareResults(procResult{stdout: "a\n", code: 0}, procResult{stderr: "boom\n", code: 3}, false)
	if errRes.Status != "ERROR" || !strings.Contains(errRes.Detail, "boom") {
		t.Fatalf("exit mismatch: got %+v", errRes)
	}

	timeoutRes := compareResults(procResult{code: 0}, procResult{code: -2}, false)
	if timeoutRes.Status != "TIMEOUT" {
		t.Fatalf("timeout: got %+v", timeoutRes)
	}
}

func TestRunDiffSuiteValidationAndSDKSmoke(t *testing.T) {
	if _, err := RunDiffSuite(DiffOptions{}); err == nil {
		t.Fatalf("expected error on empty DiffOptions")
	}
	if _, err := RunDiffSuite(DiffOptions{Dirs: []string{"."}, RunnerBin: "/bin/true", Modes: []string{"bogus"}}); err == nil {
		t.Fatalf("expected error on unsupported mode")
	}

	modDir := moduleRoot(t)
	bin := buildTestRunnerBin(t, modDir)

	// Negative test: a snippet that fails go build must increment BuildFailed.
	badDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badDir, "broken.go"), []byte("package main\nfunc main() { undefinedSym() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	badRep, err := RunDiffSuite(DiffOptions{
		Dirs:          []string{badDir},
		Modes:         []string{"vm"},
		RunnerBin:     bin,
		WorkDir:       modDir,
		AllowStaleAOT: true,
		Timeout:       30 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunDiffSuite(badDir): %v", err)
	}
	if badRep.BuildFailed != 1 || badRep.FailedCount() != 1 {
		t.Fatalf("expected BuildFailed=1, got %+v", badRep)
	}

	// Positive test: full offline SDK smoke corpus in both vm and aot modes.
	sdkDir := filepath.Join(modDir, "testdata", "sdk")
	rep, err := RunDiffSuite(DiffOptions{
		Dirs:          []string{sdkDir},
		Modes:         []string{"vm", "aot"},
		RunnerBin:     bin,
		WorkDir:       modDir,
		AllowStaleAOT: true,
		Timeout:       60 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunDiffSuite(sdk): %v", err)
	}
	if rep.TotalSnippets != 5 {
		t.Fatalf("TotalSnippets = %d, want 5", rep.TotalSnippets)
	}
	if rep.FailedCount() != 0 {
		raw, _ := json.MarshalIndent(rep, "", "  ")
		t.Fatalf("expected 0 failures on SDK smoke corpus:\n%s", raw)
	}
}

func TestRunLoadCachedBench(t *testing.T) {
	if _, err := RunLoadCachedBench(BenchOptions{}); err == nil {
		t.Fatalf("expected error when ModuleDir is empty")
	}

	rep, err := RunLoadCachedBench(BenchOptions{
		ModuleDir:     moduleRoot(t),
		AOT:           true,
		AllowStaleAOT: true,
		Turns:         4,
	})
	if err != nil {
		t.Fatalf("RunLoadCachedBench: %v", err)
	}
	if rep.Cold.TotalMS <= 0 {
		t.Fatalf("expected positive Cold.TotalMS, got %+v", rep.Cold)
	}
	if len(rep.Turns) != 4 || rep.Summary.Count != 4 {
		t.Fatalf("expected 4 turns, got %d (summary %+v)", len(rep.Turns), rep.Summary)
	}
	for _, tr := range rep.Turns {
		if tr.Output == "" {
			t.Errorf("turn %d (%s): empty output", tr.Turn, tr.Name)
		}
		if tr.Timings.TotalMS <= 0 {
			t.Errorf("turn %d (%s): non-positive TotalMS %v", tr.Turn, tr.Name, tr.Timings.TotalMS)
		}
	}

	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("json.Marshal(BenchReport): %v", err)
	}
	var decoded BenchReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(BenchReport): %v", err)
	}
	if decoded.Summary.Count != 4 {
		t.Fatalf("decoded Summary.Count = %d, want 4", decoded.Summary.Count)
	}
}

func TestRunNativeProbe(t *testing.T) {
	if _, err := RunNativeProbe(NativeProbeOptions{}); err == nil {
		t.Fatalf("expected error when ModuleDir is empty")
	}

	rep, err := RunNativeProbe(NativeProbeOptions{
		ModuleDir:     moduleRoot(t),
		AOT:           true,
		AllowStaleAOT: true,
	})
	if err != nil {
		t.Fatalf("RunNativeProbe: %v", err)
	}
	if len(rep.Cases) != 3 {
		t.Fatalf("expected 3 probe cases, got %d", len(rep.Cases))
	}
	for _, c := range rep.Cases {
		if !c.InterpretedOK {
			t.Errorf("case %s: interpreted run failed", c.Package)
		}
		switch c.Package {
		case "k8s.io/apimachinery/pkg/apis/meta/v1":
			// Partial hand-written table must fail loudly at vm.Load preflight
			// because other warmbase packages reference unregistered meta/v1 types.
			if c.NativeOK || !strings.Contains(c.NativeError, "not in registry") {
				t.Errorf("case %s: expected preflight 'not in registry' error for partial table, got ok=%v err=%q",
					c.Package, c.NativeOK, c.NativeError)
			}
		default:
			if !c.NativeOK || !c.OutputMatch {
				t.Errorf("case %s failed: nativeOK=%v match=%v err=%q",
					c.Package, c.NativeOK, c.OutputMatch, c.NativeError)
			}
			if c.Native.TotalMS >= c.Interpreted.TotalMS {
				t.Errorf("case %s: expected native (%.1fms) faster than interpreted (%.1fms)",
					c.Package, c.Native.TotalMS, c.Interpreted.TotalMS)
			}
		}
	}
}
