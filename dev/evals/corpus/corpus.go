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

// Package corpus is the eval's output schema: one Run line per agent
// run in runs.jsonl, one Call line per MCP tool call in calls.jsonl,
// joined on run_id. dev/evals/README.md documents every field; the
// schema is versioned by Schema, and a change that removes or renames a
// field bumps it.
package corpus

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Schema names this version of the Run and Call shapes.
const Schema = "kode-eval/v1"

// File names inside a run output directory.
const (
	RunsFile  = "runs.jsonl"
	CallsFile = "calls.jsonl"
)

// Run statuses.
const (
	StatusOK            = "ok"             // the agent produced a final answer
	StatusError         = "error"          // the driver or agent failed
	StatusTimeout       = "timeout"        // killed at --timeout
	StatusBudget        = "budget"         // the agent hit its per-run budget
	StatusSetupFailed   = "setup_failed"   // the scenario never reached its state; no agent ran
	StatusSkippedBudget = "skipped_budget" // the total budget was spent before this run started
)

// Run is one agent run of one scenario.
type Run struct {
	Schema   string   `json:"schema"`
	RunID    string   `json:"run_id"`
	Scenario string   `json:"scenario"`
	Set      string   `json:"set"`
	Tags     []string `json:"tags,omitempty"`
	// Provider is the model API: anthropic-vertex, vertex (Gemini), ...
	Provider string `json:"provider,omitempty"`
	Driver   string `json:"driver"`
	// DriverVersion: the agent binary's own version string.
	DriverVersion string `json:"driver_version,omitempty"`
	// Model as requested; ModelResolved as the driver reported it.
	Model         string `json:"model"`
	ModelResolved string `json:"model_resolved,omitempty"`
	Rep           int    `json:"rep"`
	// KodeGopher: `kode-gopher version` of the server under test.
	KodeGopher string    `json:"kode_gopher,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	DurationS  float64   `json:"duration_s"`
	Status     string    `json:"status"`
	Error      string    `json:"error,omitempty"`
	Answer     string    `json:"answer"`
	Turns      int       `json:"turns"`
	// CostUnknown: the harness never reported a cost (the run was killed
	// or crashed); CostUSD is then a lower bound.
	CostUnknown bool    `json:"cost_unknown,omitempty"`
	CostUSD     float64 `json:"cost_usd"`
	Usage       Usage   `json:"usage"`
	// ToolCalls counts every tool call the agent made (the driver's
	// count, including denied ones); ToolCallsByName splits it.
	ToolCalls       int            `json:"tool_calls"`
	ToolCallsByName map[string]int `json:"tool_calls_by_name,omitempty"`
	DeniedCalls     int            `json:"denied_calls,omitempty"`
	Exec            ExecStats      `json:"exec"`
	Grade           Grade          `json:"grade"`
}

// Usage is token usage as the driver reported it.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	// ReasoningTokens are thinking tokens reported apart from output
	// (Gemini through core-agent); Claude's are inside output.
	ReasoningTokens int64 `json:"reasoning_tokens,omitempty"`
}

// ExecStats summarizes a run's execute_go_code calls (from the tap).
type ExecStats struct {
	Calls       int `json:"calls"`
	OK          int `json:"ok"`
	BuildErrors int `json:"build_errors"`
	RunErrors   int `json:"run_errors"`
	// ToolErrors: kode-gopher refused or failed the call before or
	// around the build (bad input, sandbox trouble), or no response.
	ToolErrors int `json:"tool_errors"`
	Tidied     int `json:"tidied"`
	// Repaired: calls kode-gopher changed before the build it reports
	// (a package clause added, imports fixed after an import-only failure).
	Repaired int `json:"repaired,omitempty"`
	// Snippets: distinct programs (by CodeSHA256).
	Snippets int `json:"snippets"`
	// FirstOKSeq: the Seq of the first successful execute_go_code call,
	// 0 if none succeeded.
	FirstOKSeq int `json:"first_ok_seq"`
}

// Grade is how a run's final answer scored. Passed follows the judge
// when it ran, the deterministic check otherwise.
type Grade struct {
	Passed        bool        `json:"passed"`
	Method        string      `json:"method"` // judge | deterministic | none
	Reason        string      `json:"reason,omitempty"`
	Deterministic *DetGrade   `json:"deterministic,omitempty"`
	Judge         *JudgeGrade `json:"judge,omitempty"`
}

// DetGrade is the pattern check over facts that carry match patterns.
type DetGrade struct {
	// CriticalChecked counts critical facts that carry patterns; with
	// none, the check can't pass and doesn't decide the grade.
	CriticalChecked int  `json:"critical_checked"`
	Passed          bool `json:"passed"`
	// Facts: each checkable fact's id and whether every pattern matched.
	Facts map[string]bool `json:"facts"`
	// MissingCritical: checkable critical facts that didn't match.
	MissingCritical []string `json:"missing_critical,omitempty"`
	// Unchecked: critical facts without patterns (judge only).
	Unchecked []string `json:"unchecked,omitempty"`
}

// JudgeGrade is the LLM judge's verdict, scored deterministically.
type JudgeGrade struct {
	Passed             bool            `json:"passed"`
	Facts              map[string]bool `json:"facts"`
	Wrong              map[string]bool `json:"wrong"`
	MissingCritical    []string        `json:"missing_critical,omitempty"`
	AssertedWrong      []string        `json:"asserted_wrong,omitempty"`
	FactRecall         float64         `json:"fact_recall"`
	CriticalRecall     float64         `json:"critical_recall"`
	AnsweredQuestion   bool            `json:"answered_question"`
	UnverifiedEvidence int             `json:"unverified_evidence"`
	Notes              string          `json:"notes,omitempty"`
	Model              string          `json:"model"`
	CostUSD            float64         `json:"cost_usd"`
	// Omitted lists fact/wrong ids the judge's verdict left out (Error
	// is set too); a verdict with omissions still fails a run when what
	// it did mark is failing.
	Omitted []string `json:"omitted,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// Call outcomes.
const (
	OutcomeOK         = "ok"
	OutcomeBuildError = "build_error" // phase=build: compile or go mod tidy failure, build timeout/OOM
	OutcomeRunError   = "run_error"   // built; run returned an error, panicked, or exited non-zero
	OutcomeToolError  = "tool_error"  // kode-gopher returned isError without a build/run (bad input, sandbox)
	OutcomeRPCError   = "rpc_error"   // a JSON-RPC error instead of a result
	OutcomeNoResponse = "no_response" // the session ended before the server answered
)

// Call is one MCP tool call, as the tap saw it.
type Call struct {
	Schema    string    `json:"schema"`
	RunID     string    `json:"run_id"`
	Scenario  string    `json:"scenario"`
	Driver    string    `json:"driver"`
	Model     string    `json:"model"`
	Seq       int       `json:"seq"`
	Tool      string    `json:"tool"`
	StartedAt time.Time `json:"started_at"`
	// LatencyMS: request to response at the MCP boundary, including any
	// sandbox claim on a session's first call.
	LatencyMS int64  `json:"latency_ms"`
	Outcome   string `json:"outcome"`
	// ErrorKind: a category for non-ok outcomes (see classify.go), e.g.
	// build:undefined, build:missing_module, run:forbidden, run:panic.
	ErrorKind string `json:"error_kind,omitempty"`
	// ErrorExcerpt: the first lines of the compiler, runtime or tool
	// error, at most 600 bytes.
	ErrorExcerpt string `json:"error_excerpt,omitempty"`
	// IsError: the CallToolResult's isError flag.
	IsError bool `json:"is_error"`
	// OutputBytes: the text content the model received, in bytes.
	OutputBytes int `json:"output_bytes"`

	// Arguments, for tools other than execute_go_code (verbatim).
	Arguments json.RawMessage `json:"arguments,omitempty"`

	// execute_go_code only, below.
	// Input: "code" or "files".
	Input string `json:"input,omitempty"`
	// Files: the program as sent, path -> source; a 'code' call is
	// stored as {"main.go": code}.
	Files        map[string]string `json:"files,omitempty"`
	ExtraImports []string          `json:"extra_imports,omitempty"`
	ReadOnly     bool              `json:"read_only,omitempty"`
	// CodeSHA256 hashes Files (sorted by path), so resent programs dedupe.
	CodeSHA256 string `json:"code_sha256,omitempty"`
	Lines      int    `json:"lines,omitempty"`
	// Imports: every import path across the .go files, sorted, unique.
	Imports []string `json:"imports,omitempty"`
	// Package: the root file's package clause ("main" = verbatim mode).
	Package     string   `json:"package,omitempty"`
	Mode        string   `json:"mode,omitempty"`
	Phase       string   `json:"phase,omitempty"`
	ExitCode    *int     `json:"exit_code,omitempty"`
	Tidied      bool     `json:"tidied,omitempty"`
	Repaired    bool     `json:"repaired,omitempty"`
	BuildMS     int64    `json:"build_ms,omitempty"`
	DurationMS  int64    `json:"duration_ms,omitempty"`
	ResultKind  string   `json:"result_kind,omitempty"`
	ResultBytes int      `json:"result_bytes,omitempty"`
	StdoutBytes int      `json:"stdout_bytes,omitempty"`
	StderrBytes int      `json:"stderr_bytes,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	// CaptureStatus and Stage come from kode-gopher's own debug record of
	// the call (serve --capture-dir, internal/mcp/capture.go): status is
	// ok, tidied, build_error, run_error, normalize_error, timeout,
	// canceled or exec_error; Stage names where a call that never ran
	// stopped (normalize, credentials, open_sandbox, execute). Empty when
	// no record matched.
	CaptureStatus string `json:"capture_status,omitempty"`
	Stage         string `json:"stage,omitempty"`
	// Attempt: 1 for a call after a success (or the first call); n for
	// the n-th call in an unbroken run of failures. RetryOf: the Seq of
	// the failed call this one follows, 0 when Attempt is 1.
	Attempt int `json:"attempt,omitempty"`
	RetryOf int `json:"retry_of,omitempty"`
	// ExecIndex numbers the run's execute_go_code calls from 1 (Seq
	// counts every tool).
	ExecIndex int `json:"exec_index,omitempty"`
	// ExitZeroError: the program ran and exited 0, but the call failed.
	ExitZeroError bool `json:"exit_zero_error,omitempty"`
}

// Writer appends Runs and Calls to a run directory's JSONL files. Safe
// for concurrent use.
type Writer struct {
	mu    sync.Mutex
	runs  *os.File
	calls *os.File
}

// Create opens (appending) runs.jsonl and calls.jsonl in dir.
func Create(dir string) (*Writer, error) {
	open := func(name string) (*os.File, error) {
		return os.OpenFile(dir+string(os.PathSeparator)+name, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644) // #nosec G302 G304 -- the operator's output dir
	}
	runs, err := open(RunsFile)
	if err != nil {
		return nil, err
	}
	calls, err := open(CallsFile)
	if err != nil {
		runs.Close()
		return nil, err
	}
	return &Writer{runs: runs, calls: calls}, nil
}

// Write appends one run and its calls.
func (w *Writer) Write(r Run, calls []Call) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	r.Schema = Schema
	for _, c := range calls {
		c.Schema = Schema
		if err := writeLine(w.calls, c); err != nil {
			return err
		}
	}
	return writeLine(w.runs, r)
}

// Close closes both files.
func (w *Writer) Close() error {
	return errors.Join(w.runs.Close(), w.calls.Close())
}

func writeLine(f io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return err
}

// ReadRuns parses a runs.jsonl stream.
func ReadRuns(r io.Reader) ([]Run, error) { return readLines[Run](r) }

// ReadCalls parses a calls.jsonl stream.
func ReadCalls(r io.Reader) ([]Call, error) { return readLines[Call](r) }

func readLines[T any](r io.Reader) ([]T, error) {
	var out []T
	br := bufio.NewReaderSize(r, 64*1024)
	for n := 1; ; n++ {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var v T
			if jerr := json.Unmarshal(line, &v); jerr != nil {
				return nil, fmt.Errorf("line %d: %w", n, jerr)
			}
			out = append(out, v)
		}
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}
