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
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DiffOptions configures differential testing against compiled Go.
type DiffOptions struct {
	Dirs          []string
	Modes         []string // subset of "vm", "aot"
	RunnerBin     string   // path to kg-yaegi2 binary
	WorkDir       string   // module dir for go build and kg-yaegi2 run -dir
	AllowStaleAOT bool
	Timeout       time.Duration
	Verbose       bool
}

// DiffReport is the machine-readable output of RunDiffSuite.
type DiffReport struct {
	Version       AOTVersionReport       `json:"version"`
	Dirs          []string               `json:"dirs"`
	Modes         []string               `json:"modes"`
	TotalSnippets int                    `json:"total_snippets"`
	BuildFailed   int                    `json:"build_failed"`
	Summary       map[string]ModeSummary `json:"summary"`
	Snippets      []SnippetDiffResult    `json:"snippets"`
}

// ModeSummary aggregates pass/fail counts for one interpreter mode.
type ModeSummary struct {
	Passed int `json:"passed"`
	Failed int `json:"failed"`
}

// SnippetDiffResult records the oracle comparison for a single snippet.
type SnippetDiffResult struct {
	File        string                     `json:"file"`
	Name        string                     `json:"name"`
	BuildError  string                     `json:"build_error,omitempty"`
	OracleCode  int                        `json:"oracle_code"`
	OracleMS    float64                    `json:"oracle_ms"`
	ModeResults map[string]ModeCheckResult `json:"modes"`
}

// ModeCheckResult records one mode's outcome for a snippet.
type ModeCheckResult struct {
	Status    string  `json:"status"` // "ok", "WRONG", "ERROR", "TIMEOUT"
	ExitCode  int     `json:"exit_code"`
	ElapsedMS float64 `json:"elapsed_ms"`
	Detail    string  `json:"detail,omitempty"`
	WantOut   string  `json:"want_stdout,omitempty"`
	GotOut    string  `json:"got_stdout,omitempty"`
}

type procResult struct {
	stdout  string
	stderr  string
	code    int
	elapsed time.Duration
}

// RunDiffSuite compiles each *.go snippet in opts.Dirs with `go build` as the
// oracle and compares stdout and exit code against each requested mode.
func RunDiffSuite(opts DiffOptions) (*DiffReport, error) {
	if len(opts.Dirs) == 0 {
		return nil, errors.New("diff: at least one corpus directory is required")
	}
	if opts.RunnerBin == "" {
		return nil, errors.New("diff: RunnerBin is required")
	}
	if len(opts.Modes) == 0 {
		opts.Modes = []string{"vm", "aot"}
	}
	for _, m := range opts.Modes {
		if m != "vm" && m != "aot" {
			return nil, fmt.Errorf("diff: unsupported mode %q (want vm or aot)", m)
		}
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 60 * time.Second
	}

	files, err := collectSnippetFiles(opts.Dirs)
	if err != nil {
		return nil, err
	}

	bindir, err := os.MkdirTemp("", "kg-yaegi2-diff-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(bindir)

	report := &DiffReport{
		Version:       InspectAOTVersion(),
		Dirs:          opts.Dirs,
		Modes:         opts.Modes,
		TotalSnippets: len(files),
		Summary:       make(map[string]ModeSummary, len(opts.Modes)),
		Snippets:      make([]SnippetDiffResult, 0, len(files)),
	}
	for _, m := range opts.Modes {
		report.Summary[m] = ModeSummary{}
	}

	for i, f := range files {
		absFile, err := filepath.Abs(f)
		if err != nil {
			return nil, err
		}
		sr := evalSnippet(opts, bindir, i, absFile)
		if sr.BuildError != "" {
			report.BuildFailed++
		} else {
			for _, m := range opts.Modes {
				sum := report.Summary[m]
				if sr.ModeResults[m].Status == "ok" {
					sum.Passed++
				} else {
					sum.Failed++
				}
				report.Summary[m] = sum
			}
		}
		report.Snippets = append(report.Snippets, sr)
	}

	return report, nil
}

// FailedCount returns total build failures plus interpreter failures across modes.
func (r *DiffReport) FailedCount() int {
	total := r.BuildFailed
	for _, s := range r.Summary {
		total += s.Failed
	}
	return total
}

func collectSnippetFiles(dirs []string) ([]string, error) {
	var files []string
	for _, d := range dirs {
		info, err := os.Stat(d)
		if err != nil {
			return nil, fmt.Errorf("diff: stat %s: %w", d, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("diff: %s is not a directory", d)
		}
		matches, err := filepath.Glob(filepath.Join(d, "*.go"))
		if err != nil {
			return nil, err
		}
		sort.Strings(matches)
		files = append(files, matches...)
	}
	return files, nil
}

func evalSnippet(opts DiffOptions, bindir string, idx int, absFile string) SnippetDiffResult {
	name := filepath.Base(absFile)
	sr := SnippetDiffResult{
		File:        absFile,
		Name:        name,
		ModeResults: make(map[string]ModeCheckResult, len(opts.Modes)),
	}

	bin := filepath.Join(bindir, fmt.Sprintf("%03d_%s", idx, strings.TrimSuffix(name, ".go")))
	buildCtx, cancel := context.WithTimeout(context.Background(), opts.Timeout)
	defer cancel()
	buildCmd := exec.CommandContext(buildCtx, "go", "build", "-o", bin, absFile)
	if opts.WorkDir != "" {
		buildCmd.Dir = opts.WorkDir
	}
	if out, err := buildCmd.CombinedOutput(); err != nil {
		msg := lastNonEmptyLine(string(out))
		if msg == "" {
			msg = err.Error()
		}
		sr.BuildError = msg
		return sr
	}

	want := execSubprocess([]string{bin}, "", opts.Timeout)
	sr.OracleCode = want.code
	sr.OracleMS = durationMS(want.elapsed)

	for _, mode := range opts.Modes {
		argv := buildRunnerArgs(opts, mode, absFile)
		got := execSubprocess(argv, opts.WorkDir, opts.Timeout)
		sr.ModeResults[mode] = compareResults(want, got, opts.Verbose)
	}
	return sr
}

func buildRunnerArgs(opts DiffOptions, mode, absFile string) []string {
	argv := []string{opts.RunnerBin, "run"}
	if opts.WorkDir != "" {
		argv = append(argv, "-dir", opts.WorkDir)
	}
	if mode == "aot" {
		argv = append(argv, "-aot")
		if opts.AllowStaleAOT {
			argv = append(argv, "-allow-stale-aot=true")
		} else {
			argv = append(argv, "-allow-stale-aot=false")
		}
	}
	argv = append(argv, absFile)
	return argv
}

func compareResults(want, got procResult, verbose bool) ModeCheckResult {
	mc := ModeCheckResult{
		ExitCode:  got.code,
		ElapsedMS: durationMS(got.elapsed),
	}
	switch {
	case got.code == -2:
		mc.Status = "TIMEOUT"
		mc.Detail = "timed out"
	// An unrecovered panic exits 2 in Go; an interpreter only has to fail with
	// a positive exit code and identical stdout.
	case want.code == 2 && got.code > 0 && got.stdout == want.stdout:
		mc.Status = "ok"
	case got.code != want.code:
		mc.Status = "ERROR"
		mc.Detail = fmt.Sprintf("exit %d (want %d): %s", got.code, want.code, lastNonEmptyLine(got.stderr))
	case got.stdout != want.stdout:
		mc.Status = "WRONG"
		mc.Detail = firstDiffLine(want.stdout, got.stdout)
		if verbose {
			mc.WantOut = want.stdout
			mc.GotOut = got.stdout
		}
	default:
		mc.Status = "ok"
	}
	return mc
}

func execSubprocess(argv []string, dir string, timeout time.Duration) procResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	t0 := time.Now()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	if dir != "" {
		cmd.Dir = dir
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	elapsed := time.Since(t0)

	code := 0
	stderrStr := errb.String()
	var ee *exec.ExitError
	switch {
	case err != nil && ctx.Err() != nil:
		code = -2
	case errors.As(err, &ee):
		code = ee.ExitCode()
	case err != nil:
		code = -1
		if strings.TrimSpace(stderrStr) == "" {
			stderrStr = err.Error()
		}
	}
	return procResult{
		stdout:  out.String(),
		stderr:  stderrStr,
		code:    code,
		elapsed: elapsed,
	}
}

func lastNonEmptyLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			if len(l) > 200 {
				return l[:200] + "..."
			}
			return l
		}
	}
	return ""
}

func firstDiffLine(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			return fmt.Sprintf("line %d: want %q, got %q", i+1, wl, gl)
		}
	}
	return ""
}
