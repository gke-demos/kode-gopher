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

package corpus

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gke-demos/kode-gopher/dev/evals/tap"
	"github.com/gke-demos/kode-gopher/internal/mcp"
)

const snippet = `package x

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func run(ctx context.Context) (any, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
}
`

// execResult builds a tools/call result the way kode-gopher's server
// does: text content plus the typed structured output.
func execResult(t *testing.T, out mcp.ExecuteGoCodeOutput, isError bool) json.RawMessage {
	t.Helper()
	sc, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(map[string]any{
		"content":           []map[string]string{{"type": "text", "text": "phase=" + out.Phase}},
		"structuredContent": json.RawMessage(sc),
		"isError":           isError,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func codeArgs(t *testing.T, code string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(mcp.ExecuteGoCodeArgs{Code: code})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFromTapOK(t *testing.T) {
	c := FromTap(tap.Record{
		Seq: 1, Tool: ExecTool, LatencyMS: 1800, Arguments: codeArgs(t, snippet),
		Result: execResult(t, mcp.ExecuteGoCodeOutput{Phase: "run", Mode: "wrapped", BuildMS: 1500, DurationMS: 1600,
			Result: &mcp.Result{Kind: "ok", Value: map[string]any{"pods": 3}}}, false),
	})
	if c.Outcome != OutcomeOK || c.ErrorKind != "" || c.Input != "code" || c.Package != "x" || c.Mode != "wrapped" {
		t.Errorf("call = %+v", c)
	}
	wantImports := []string{"context", "k8s.io/apimachinery/pkg/apis/meta/v1", "k8s.io/client-go/kubernetes", "k8s.io/client-go/rest"}
	if !slices.Equal(c.Imports, wantImports) {
		t.Errorf("imports = %q", c.Imports)
	}
	if c.Files["main.go"] != snippet || c.Lines != strings.Count(snippet, "\n") || c.CodeSHA256 == "" {
		t.Errorf("files/lines/sha = %d %d %q", len(c.Files), c.Lines, c.CodeSHA256)
	}
	if c.ResultBytes != len(`{"pods":3}`) || c.ExitCode == nil || *c.ExitCode != 0 || c.OutputBytes != len("phase=run") {
		t.Errorf("sizes = %d %v %d", c.ResultBytes, c.ExitCode, c.OutputBytes)
	}
}

func TestFromTapOutcomes(t *testing.T) {
	args := codeArgs(t, snippet)
	tests := []struct {
		name        string
		rec         tap.Record
		outcome     string
		kind        string
		excerptHas  string
		wantNoFiles bool
		exitZero    bool
	}{
		{
			name: "build error",
			rec: tap.Record{Tool: ExecTool, Arguments: args, Result: execResult(t, mcp.ExecuteGoCodeOutput{
				Phase: "build", ExitCode: 1, Stderr: "# kode_gopher_user\n./main.go:7:2: \"os\" imported and not used\n"}, true)},
			outcome: OutcomeBuildError, kind: "build:unused_import", excerptHas: "main.go:7:2",
		},
		{
			name: "missing module",
			rec: tap.Record{Tool: ExecTool, Arguments: args, Result: execResult(t, mcp.ExecuteGoCodeOutput{
				Phase: "build", ExitCode: 1, Stderr: "main.go:5:2: no required module provides package example.com/x; to add it:"}, true)},
			outcome: OutcomeBuildError, kind: "build:missing_module",
		},
		{
			name: "forbidden",
			rec: tap.Record{Tool: ExecTool, Arguments: args, Result: execResult(t, mcp.ExecuteGoCodeOutput{
				Phase: "run", ExitCode: 0, Result: &mcp.Result{Kind: "error", Message: `secrets is forbidden: User "x" cannot list`}}, true)},
			outcome: OutcomeRunError, kind: "run:forbidden", excerptHas: "forbidden",
		},
		{
			// A program that ran fine but wrote result.json without the
			// {kind, value} envelope: kode-gopher's exit-0-as-error case.
			name: "exit 0 reported as an error",
			rec: tap.Record{Tool: ExecTool, Arguments: args, Result: execResult(t, mcp.ExecuteGoCodeOutput{
				Phase: "run", ExitCode: 0, Result: &mcp.Result{Message: "result.json: missing kind"}}, true)},
			outcome: OutcomeRunError, kind: "run:error", exitZero: true,
		},
		{
			name: "nil panic",
			rec: tap.Record{Tool: ExecTool, Arguments: args, Result: execResult(t, mcp.ExecuteGoCodeOutput{
				Phase: "run", ExitCode: 2, Result: &mcp.Result{Kind: "panic", Message: "runtime error: invalid memory address or nil pointer dereference"}}, true)},
			outcome: OutcomeRunError, kind: "run:panic_nil",
		},
		{
			name: "exit without result",
			rec: tap.Record{Tool: ExecTool, Arguments: args, Result: execResult(t, mcp.ExecuteGoCodeOutput{
				Phase: "run", ExitCode: 1, Stderr: "log.Fatal: boom"}, true)},
			outcome: OutcomeRunError, kind: "run:exit",
		},
		{
			name: "normalize refusal",
			rec: tap.Record{Tool: ExecTool, Arguments: args,
				Result: json.RawMessage(`{"content":[{"type":"text","text":"normalize: package main without func main is invalid"}],"isError":true}`)},
			outcome: OutcomeToolError, kind: "tool:invalid_input", excerptHas: "normalize",
		},
		{
			name:    "rpc error",
			rec:     tap.Record{Tool: ExecTool, Arguments: args, Error: json.RawMessage(`{"code":-32602,"message":"invalid params"}`)},
			outcome: OutcomeRPCError, kind: "tool:rpc_error", excerptHas: "invalid params",
		},
		{
			name:    "no response",
			rec:     tap.Record{Tool: ExecTool, Arguments: args, NoResponse: true},
			outcome: OutcomeNoResponse, kind: "tool:no_response",
		},
		{
			name: "docs lookup",
			rec: tap.Record{Tool: "lookup_package_docs", Arguments: json.RawMessage(`{"package":"fmt"}`),
				Result: json.RawMessage(`{"content":[{"type":"text","text":"package fmt"}]}`)},
			outcome: OutcomeOK, wantNoFiles: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := FromTap(tt.rec)
			if c.Outcome != tt.outcome || c.ErrorKind != tt.kind {
				t.Errorf("outcome, kind = %q %q, want %q %q", c.Outcome, c.ErrorKind, tt.outcome, tt.kind)
			}
			if !strings.Contains(c.ErrorExcerpt, tt.excerptHas) {
				t.Errorf("excerpt %q lacks %q", c.ErrorExcerpt, tt.excerptHas)
			}
			if c.ExitZeroError != tt.exitZero {
				t.Errorf("exit_zero_error = %v, want %v", c.ExitZeroError, tt.exitZero)
			}
			if tt.wantNoFiles && (c.Files != nil || string(c.Arguments) == "") {
				t.Errorf("non-exec call: files %v, arguments %s", c.Files, c.Arguments)
			}
		})
	}
}

func TestFromTapFilesInput(t *testing.T) {
	args, err := json.Marshal(mcp.ExecuteGoCodeArgs{Files: map[string]string{
		"main.go":        snippet,
		"helper/util.go": "package helper\n\nimport \"strings\"\n\nvar _ = strings.ToUpper\n",
		"go.mod":         "module kode_gopher_user\n",
	}})
	if err != nil {
		t.Fatal(err)
	}
	c := FromTap(tap.Record{Tool: ExecTool, Arguments: args})
	if c.Input != "files" || c.Package != "x" || !slices.Contains(c.Imports, "strings") {
		t.Errorf("files call = input %q package %q imports %q", c.Input, c.Package, c.Imports)
	}
}

func TestAnnotateAndStats(t *testing.T) {
	calls := []Call{
		{Seq: 1, Tool: ExecTool, Outcome: OutcomeBuildError, CodeSHA256: "a"},
		{Seq: 2, Tool: "lookup_package_docs", Outcome: OutcomeOK},
		{Seq: 3, Tool: ExecTool, Outcome: OutcomeBuildError, CodeSHA256: "b"},
		{Seq: 4, Tool: ExecTool, Outcome: OutcomeOK, CodeSHA256: "c", Tidied: true},
		{Seq: 5, Tool: ExecTool, Outcome: OutcomeRunError, CodeSHA256: "c"},
		{Seq: 6, Tool: ExecTool, Outcome: OutcomeToolError},
	}
	Annotate(calls)
	got := [][2]int{}
	for _, c := range calls {
		if c.Tool == ExecTool {
			got = append(got, [2]int{c.Attempt, c.RetryOf})
		}
	}
	want := [][2]int{{1, 0}, {2, 1}, {3, 3}, {1, 0}, {2, 5}}
	if !slices.Equal(got, want) {
		t.Errorf("attempts = %v, want %v", got, want)
	}
	s := Stats(calls)
	wantStats := ExecStats{Calls: 5, OK: 1, BuildErrors: 2, RunErrors: 1, ToolErrors: 1, Tidied: 1, Snippets: 3, FirstOKSeq: 4}
	if s != wantStats {
		t.Errorf("stats = %+v, want %+v", s, wantStats)
	}
}

func TestClassifyBuild(t *testing.T) {
	for stderr, want := range map[string]string{
		`./main.go:9:2: declared and not used: x`:                                                          "unused_variable",
		`./main.go:7:2: "k8s.io/api/apps/v1" imported as appsv1 and not used`:                              "unused_import",
		`./main.go:9:12: undefined: corev1`:                                                                "undefined",
		`./main.go:9:12: c.LastState undefined (type v1.ContainerStatus has no field or method LastState)`: "no_field_or_method",
		`./main.go:3:1: syntax error: non-declaration statement outside function body`:                     "syntax",
		`./main.go:9:12: cannot use x (variable of type int) as string value in argument`:                  "type_mismatch",
		`go build: signal: killed`:                                                                         "timeout",
		`something else entirely`:                                                                          "other",
		// A tidy that succeeded, then a second build that failed: the
		// compile error is what counts.
		"go: finding module for package k8s.io/client-go/kubernetes\ngo: found k8s.io/client-go/kubernetes in k8s.io/client-go v0.35.0\n./main.go:9:12: undefined: foo": "undefined",
		"go: finding module for package example.com/nope\ngo: example.com/nope: cannot find module providing package example.com/nope":                                  "missing_module",
		// kode-gopher repairs import-only failures: an unused import
		// beside another error is not what failed.
		"./main.go:10:2: \"k8s.io/apimachinery/pkg/apis/meta/v1\" imported as metav1 and not used\n./main.go:29:3: unknown field Tail in struct literal of type \"k8s.io/api/core/v1\".PodLogOptions":                       "no_field_or_method",
		"./main.go:9:2: \"k8s.io/api/apps/v1\" imported as appsv1 and not used\n./main.go:95:35: rs.Status.UpdatedReplicas undefined (type \"k8s.io/api/apps/v1\".ReplicaSetStatus has no field or method UpdatedReplicas)": "no_field_or_method",
		"# kode_gopher_user\n./main.go:7:2: \"os\" imported and not used\n./main.go:8:2: \"fmt\" imported and not used":                                                                                                     "unused_import",
		`./main.go:67:4: unknown field Tail in struct literal of type "k8s.io/api/core/v1".PodLogOptions`:                                                                                                                   "no_field_or_method",
		// The other error matches no rule: it is still what failed.
		"./main.go:7:2: \"os\" imported and not used\n./main.go:30:1: missing return": "other",
	} {
		if got := ClassifyBuild(stderr); got != want {
			t.Errorf("ClassifyBuild(%q) = %q, want %q", stderr, got, want)
		}
	}
}

func TestJoinCapture(t *testing.T) {
	dir := t.TempDir()
	recs := []mcp.CaptureRecord{
		{Status: "normalize_error", Stage: "normalize", Files: map[string]string{"main.go": "package main\n"}},
		{Status: "ok", Stage: "done", Files: map[string]string{"main.go": snippet}},
	}
	for i, r := range recs {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Join(dir, "kg-capture-20261219T000000.00"+string(rune('0'+i))+"Z-00000"+string(rune('1'+i))+"-x.json")
		if err := os.WriteFile(name, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read, err := ReadCaptureDir(dir)
	if err != nil || len(read) != 2 || read[0].Status != "normalize_error" {
		t.Fatalf("ReadCaptureDir = %d records, %v", len(read), err)
	}
	calls := []Call{
		{Seq: 1, Tool: ExecTool, Outcome: OutcomeToolError, ErrorKind: "tool:error", CodeSHA256: hashFiles(map[string]string{"main.go": "package main\n"})},
		{Seq: 2, Tool: ExecTool, Outcome: OutcomeOK, CodeSHA256: hashFiles(map[string]string{"main.go": snippet})},
		{Seq: 3, Tool: ExecTool, Outcome: OutcomeOK, CodeSHA256: hashFiles(map[string]string{"main.go": snippet})},
	}
	if n := JoinCapture(calls, read); n != 2 {
		t.Errorf("matched %d, want 2", n)
	}
	if calls[0].Stage != "normalize" || calls[0].ErrorKind != "tool:normalize_error" || calls[1].CaptureStatus != "ok" || calls[1].Stage != "" {
		t.Errorf("joined = %+v / %+v", calls[0], calls[1])
	}
	if calls[2].CaptureStatus != "" {
		t.Error("a capture record matched two calls")
	}
	if none, err := ReadCaptureDir(filepath.Join(dir, "missing")); err != nil || none != nil {
		t.Errorf("missing dir = %v, %v", none, err)
	}
}

func TestWriterRoundTrip(t *testing.T) {
	dir := t.TempDir()
	w, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Write(Run{RunID: "r1", Status: StatusOK}, []Call{{RunID: "r1", Seq: 1, Tool: ExecTool}}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	rf, _ := os.Open(filepath.Join(dir, RunsFile))
	defer rf.Close()
	runs, err := ReadRuns(rf)
	if err != nil || len(runs) != 1 || runs[0].Schema != Schema {
		t.Errorf("runs = %+v, %v", runs, err)
	}
	cf, _ := os.Open(filepath.Join(dir, CallsFile))
	defer cf.Close()
	calls, err := ReadCalls(cf)
	if err != nil || len(calls) != 1 || calls[0].Schema != Schema {
		t.Errorf("calls = %+v, %v", calls, err)
	}
}

// TestFromTapInputSelection mirrors kode-gopher's prepareInputFiles:
// whitespace-only code falls back to files; code plus files is rejected.
func TestFromTapInputSelection(t *testing.T) {
	ws, _ := json.Marshal(mcp.ExecuteGoCodeArgs{Code: "  \n", Files: map[string]string{"main.go": snippet}})
	if c := FromTap(tap.Record{Tool: ExecTool, Arguments: ws}); c.Input != "files" || c.CodeSHA256 != hashFiles(map[string]string{"main.go": snippet}) {
		t.Errorf("whitespace code: input %q", c.Input)
	}
	both, _ := json.Marshal(mcp.ExecuteGoCodeArgs{Code: snippet, Files: map[string]string{"main.go": snippet}})
	if c := FromTap(tap.Record{Tool: ExecTool, Arguments: both}); c.Input != "both" || c.CodeSHA256 != "" {
		t.Errorf("code and files: input %q sha %q", c.Input, c.CodeSHA256)
	}
}

// TestJoinCaptureSkipsRejected: a call rejected as invalid input has no
// capture record, so it must not take its successful retry's.
func TestJoinCaptureSkipsRejected(t *testing.T) {
	sha := hashFiles(map[string]string{"main.go": snippet})
	calls := []Call{
		{Seq: 1, Tool: ExecTool, Outcome: OutcomeToolError, ErrorKind: "tool:invalid_input", CodeSHA256: sha},
		{Seq: 2, Tool: ExecTool, Outcome: OutcomeOK, CodeSHA256: sha},
	}
	recs := []mcp.CaptureRecord{{Status: "ok", Stage: "done", Files: map[string]string{"main.go": snippet}}}
	if n := JoinCapture(calls, recs); n != 1 || calls[0].CaptureStatus != "" || calls[1].CaptureStatus != "ok" {
		t.Errorf("matched %d: %+v / %+v", n, calls[0], calls[1])
	}
	if got := classifyToolError("provide either `code` (single-file) or `files` (multi-file), not both"); got != "invalid_input" {
		t.Errorf("classifyToolError = %q", got)
	}
}

// TestJoinCaptureRejectedThenRetry is the sequence end to end, from the
// tap records: code plus files (rejected before capture), then the same
// code alone (captured). The retry must get the record, and the rejected
// call keep its own classification.
func TestJoinCaptureRejectedThenRetry(t *testing.T) {
	both, _ := json.Marshal(mcp.ExecuteGoCodeArgs{Code: snippet, Files: map[string]string{"util.go": "package main\n"}})
	alone, _ := json.Marshal(mcp.ExecuteGoCodeArgs{Code: snippet})
	rejected := json.RawMessage(`{"content":[{"type":"text","text":"provide either ` + "`code`" + ` (single-file) or ` + "`files`" + ` (multi-file), not both"}],"isError":true}`)
	calls := []Call{
		FromTap(tap.Record{Seq: 1, Tool: ExecTool, Arguments: both, Result: rejected}),
		FromTap(tap.Record{Seq: 2, Tool: ExecTool, Arguments: alone, Result: execResult(t, mcp.ExecuteGoCodeOutput{Phase: "run"}, false)}),
	}
	recs := []mcp.CaptureRecord{{Status: "ok", Stage: "done", Files: map[string]string{"main.go": snippet}}}
	if n := JoinCapture(calls, recs); n != 1 {
		t.Errorf("matched %d, want 1", n)
	}
	if calls[0].CaptureStatus != "" || calls[0].ErrorKind != "tool:invalid_input" || calls[1].CaptureStatus != "ok" {
		t.Errorf("joined = %+v / %+v", calls[0], calls[1])
	}
}

// TestJoinCaptureTruncated: the capture stores a file over 64 KiB cut at
// a rune boundary with a marker, so its hash differs from the call's; the
// join must still match it, and the call keep its full source.
func TestJoinCaptureTruncated(t *testing.T) {
	// A 2-byte rune (é) straddles the limit, so the cut backs up to its start.
	big := "package main\n// " + strings.Repeat("x", maxCapturedFileBytes-17) + "é€" + strings.Repeat("y", 100)
	args, _ := json.Marshal(mcp.ExecuteGoCodeArgs{Code: big})
	c := FromTap(tap.Record{Seq: 1, Tool: ExecTool, Arguments: args, Result: execResult(t, mcp.ExecuteGoCodeOutput{Phase: "run"}, false)})
	// As internal/mcp's truncateCapturedString writes it.
	cut := maxCapturedFileBytes - 1
	stored := big[:cut] + fmt.Sprintf("\n... [truncated %d bytes]", len(big)-cut)
	calls := []Call{c}
	recs := []mcp.CaptureRecord{{Status: "ok", Stage: "done", Files: map[string]string{"main.go": stored}}}
	if n := JoinCapture(calls, recs); n != 1 || calls[0].CaptureStatus != "ok" {
		t.Errorf("matched %d: %+v", n, calls[0].CaptureStatus)
	}
	if calls[0].Files["main.go"] != big {
		t.Error("the call lost its full source")
	}
}

// TestFromTapRepaired: kode-gopher's repaired flag reaches the call and
// the run's stats, and the call keeps the source as the model sent it.
func TestFromTapRepaired(t *testing.T) {
	c := FromTap(tap.Record{
		Seq: 1, Tool: ExecTool, Arguments: codeArgs(t, snippet),
		Result: execResult(t, mcp.ExecuteGoCodeOutput{Phase: "run", Repaired: true, Warnings: []string{"import: blanked unused \"os\""},
			Result: &mcp.Result{Kind: "ok"}}, false),
	})
	if !c.Repaired || c.Files["main.go"] != snippet || len(c.Warnings) != 1 {
		t.Errorf("call = %+v", c)
	}
	if s := Stats([]Call{c, {Tool: ExecTool}}); s.Repaired != 1 || s.Calls != 2 {
		t.Errorf("stats = %+v", s)
	}
}
