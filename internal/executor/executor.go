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

// Package executor drives the host side of the build/run/fetch loop
// inside a sandbox.Session: ship Files, compile, execute the binary
// with the right env, and read back /app/.kode-gopher/result.json.
//
// Keeping build (including any go mod tidy) and run in separate
// sandbox calls gives the caller unambiguous error attribution via the
// Outcome.Phase field. The upstream agent-sandbox HTTP layer's
// per-call cap is bounded by internal/sandbox.Options.PerAttemptTimeout
// (default 3min).
package executor

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gke-demos/kode-gopher/internal/importfix"
	"github.com/gke-demos/kode-gopher/internal/sandbox"
)

// Phase identifies the stage an Outcome reflects. PhaseBuild means we
// stopped before running the user program (compile / tidy failure).
// PhaseRun means we reached the user binary; its exit code is in
// Outcome.ExitCode and any structured result is in Outcome.Result.
type Phase string

const (
	PhaseBuild Phase = "build"
	PhaseRun   Phase = "run"
)

// Result is the discriminated payload the wrapper (or user code in
// verbatim mode) writes to /app/.kode-gopher/result.json. Kind takes
// one of: "ok", "error", "panic", "marshal_error".
type Result struct {
	Kind    string          `json:"kind"`
	Value   json.RawMessage `json:"value,omitempty"`
	Message string          `json:"message,omitempty"`
	Stack   string          `json:"stack,omitempty"`
	Type    string          `json:"type,omitempty"`
}

// Outcome is what one Run call produced.
type Outcome struct {
	Phase    Phase
	ExitCode int
	Stdout   string
	Stderr   string
	Duration time.Duration // sum of all phases that ran
	Result   *Result       // nil if result.json was absent or unusable (see ResultError)
	// ResultError says why a result.json that exists couldn't be used:
	// too large, or not JSON. It's also among Warnings.
	ResultError string
	// Tidied reports whether the build had to run `go mod tidy`: the
	// snippet imported a package the lockfile didn't cover.
	Tidied bool
	// Warnings are notes for the caller (and the model) about how the
	// build went, e.g. tidy moving lockfile-pinned versions.
	Warnings []string
	// Attachments are validated image files written under
	// /app/.kode-gopher/attachments/ during the run.
	Attachments []Attachment
	// BuildDuration is the build phase alone (including any tidy), over
	// both builds when importfix forced a second one.
	BuildDuration time.Duration
	// Repaired reports that the first build failed only on imports and
	// this outcome is from the build after importfix repaired them; the
	// first of Warnings says what changed.
	Repaired bool
}

// Request is the input to Run.
type Request struct {
	// Reset, when true, wipes /app (except PreserveDirs) before writing
	// Files. Passing Reset here lets the single-hop /run-go path fold
	// reset + file write + build + run + result fetch into one HTTP
	// request; when /run-go is unsupported on an older sandbox image,
	// Run falls back to sess.Reset before building.
	Reset        bool
	PreserveDirs []string
	// Files is the file set to materialize under /app before building.
	// At minimum should include main.go. go.mod / go.sum are optional:
	// if absent, the executor bootstraps them from the sandbox image's
	// preserved prewarm lockfile (baseGoModPath / baseGoSumPath) so
	// the snippet inherits the prewarm's pinned versions and hits the
	// $GOCACHE / $GOMODCACHE consistently.
	Files map[string][]byte
	// Env is a set of environment variables to apply to the user
	// binary at run time. Not applied to the build (it has no
	// business seeing GCP creds).
	Env map[string]string
	// Credentials, if set, is the access token the run phase executes
	// as (never the build or fetch). Needs an in-cluster session.
	Credentials *sandbox.Credentials
	// Timeout bounds each individual sandbox /execute call. Zero means
	// 90s. The upstream agent-sandbox HTTP cap is governed by
	// internal/sandbox.Options.PerAttemptTimeout (default 3min).
	Timeout time.Duration
}

const (
	binDir     = ".kode-gopher/bin"
	binName    = "run"
	binPath    = binDir + "/" + binName
	resultPath = ".kode-gopher/result.json"

	// maxResultBytes caps the structured result. Past this it would
	// swamp the model's context anyway; the program should return
	// less.
	maxResultBytes = 256 << 10

	// baseGoModPath / baseGoSumPath are where sandbox/Dockerfile
	// preserves the prewarm module's tidied lockfile. The executor
	// copies them into /app/{go.mod,go.sum} at build time (unless the
	// caller shipped their own go.mod, in which case theirs wins).
	baseGoModPath = "/opt/kode-gopher-base/go.mod"
	baseGoSumPath = "/opt/kode-gopher-base/go.sum"
)

// buildCmd is the whole build phase, in one sandbox round trip:
//
//  1. Unless the caller shipped a go.mod, bootstrap go.mod / go.sum
//     from the prewarm lockfile baked into the sandbox image (module
//     line rewritten to kode_gopher_user). Snippets then inherit the
//     exact versions the image's $GOCACHE was built from, so only the
//     snippet's own package compiles.
//  2. go build straight away. The default -mod=readonly means this
//     either builds with exactly the lockfile's versions or fails fast
//     because an import isn't covered. -s -w skips the symbol table
//     and DWARF, which saves ~1 s of linking under gVisor; panics still
//     get file:line stack traces.
//  3. Only on a missing-module failure: go mod tidy, report (with
//     markerMoved lines) any lockfile-pinned module whose version tidy
//     moved, and build again. A moved version means everything built
//     against it compiles from source: slow, and for client-go-scale
//     graphs more memory than the sandbox has.
//
// A sandbox image without the lockfile predates it and would cache-miss
// every build (~60 s+ on GKE), so name that instead of a bare cp error.
const buildCmd = `set -u
mkdir -p ` + binDir + `
if [ ! -L ` + sandbox.PersistDir + ` ] && [ ! -e ` + sandbox.PersistDir + ` ]; then mkdir -p ` + sandbox.PersistDir + `; fi
bootstrapped=0
if [ ! -f go.mod ]; then
  if [ ! -f ` + baseGoModPath + ` ]; then
    echo "kode-gopher: sandbox image has no ` + baseGoModPath + `; it is older than this kode-gopher. Use the image pinned in manifests/overlays/gke (make sandbox-pin)." >&2
    exit 1
  fi
  cp ` + baseGoModPath + ` go.mod
  sed -i 's|^module .*|module kode_gopher_user|' go.mod
  cp ` + baseGoSumPath + ` go.sum
  chmod u+w go.mod go.sum
  bootstrapped=1
fi
build() { go build -ldflags='-s -w' -o ` + binPath + ` . ; }
if build 2>` + buildErrPath + `; then exit 0; fi
if ! grep -qE '` + missingModuleRE + `' ` + buildErrPath + `; then
  cat ` + buildErrPath + ` >&2
  exit 1
fi
echo "` + markerTidy + `"
chmod u+w go.mod
go mod edit -ignore=` + sandbox.PersistDir + ` || exit $?
go mod tidy || exit $?
if [ "$bootstrapped" = 1 ]; then
  awk -v m="` + markerMoved + `" '
    FNR == 1 { n++ }
    /^require \(/ { r = 1; next }
    r && /^\)/ { r = 0; next }
    /^require [^(]/ { c($2, $3); next }
    r && NF >= 2 { c($1, $2) }
    function c(p, v) { if (n == 1) b[p] = v; else if ((p in b) && b[p] != v) print m, p, b[p], v }
  ' ` + baseGoModPath + ` go.mod
fi
build
`

const (
	buildErrPath = ".kode-gopher/build.err"
	markerTidy   = "::kode-gopher:tidy::"
	markerMoved  = "::kode-gopher:moved::"
	// missingModuleRE matches go build's complaints about imports the
	// go.mod / go.sum don't cover, the cases tidy can fix.
	missingModuleRE = `no required module provides package|missing go\.sum entry|updates to go\.(mod|sum) needed|cannot find module providing package`
)

type sessionRunner interface {
	RunGo(ctx context.Context, req sandbox.RunGoRequest) (*sandbox.RunGoResult, error)
	Reset(ctx context.Context) error
	Execute(ctx context.Context, req sandbox.Request) (*sandbox.Result, error)
}

// Run drives Reset (optional) → Build → Run → Fetch on sess, preferring
// sandbox-server's single-hop POST /run-go endpoint and falling back to
// multi-hop /execute calls if the sandbox runs an older image.
func Run(ctx context.Context, sess *sandbox.Session, req Request) (*Outcome, error) {
	return runWithSession(ctx, sess, req)
}

// runWithSession runs req once and, if the build failed on imports
// that importfix can repair (unused ones, or a missing well-known
// one), repairs the files and runs once more. Only a build failure is
// retried: the program never ran, so nothing runs twice. The retry's
// outcome carries a warning listing every change, so the model learns
// its code was rewritten.
func runWithSession(ctx context.Context, sess sessionRunner, req Request) (*Outcome, error) {
	first, err := runOnce(ctx, sess, req)
	if err != nil || first.Phase != PhaseBuild || first.ExitCode == 0 {
		return first, err
	}
	fixed, notes := importfix.Fix(req.Files, first.Stderr)
	if fixed == nil {
		return first, nil
	}
	retry := req
	retry.Files = fixed
	out, err := runOnce(ctx, sess, retry)
	if err != nil {
		// A rebuild that didn't finish (a build timeout, say)
		// shouldn't hide the compiler errors the model can act on, so
		// the first outcome comes back. Any other failure goes to the
		// caller as is: once the repaired program has started, its
		// timeout is a run failure, not a build one, and a dead
		// session is reopened and the request rerun by the caller.
		var pe *phaseError
		if !errors.As(err, &pe) || pe.phase != PhaseBuild || errors.Is(err, sandbox.ErrSessionDead) {
			return nil, err
		}
		first.Warnings = append(first.Warnings, fmt.Sprintf("kode-gopher fixed the imports (%s) and built again, but that build didn't finish: %v", strings.Join(notes, "; "), err))
		return first, nil
	}
	warnings := []string{importFixWarning(notes)}
	for _, w := range first.Warnings {
		if !slices.Contains(out.Warnings, w) {
			warnings = append(warnings, w)
		}
	}
	out.Warnings = append(warnings, out.Warnings...)
	out.Duration += first.Duration
	out.BuildDuration += first.BuildDuration
	out.Tidied = out.Tidied || first.Tidied
	out.Repaired = true
	return out, nil
}

// phaseError is a sandbox call that failed in a known phase. Its text
// is "execute (<phase>): <err>".
type phaseError struct {
	phase Phase
	err   error
}

func (e *phaseError) Error() string { return fmt.Sprintf("execute (%s): %v", e.phase, e.err) }
func (e *phaseError) Unwrap() error { return e.err }

// importFixWarning tells the model what importfix changed.
func importFixWarning(notes []string) string {
	return "the build failed only on imports, so kode-gopher fixed them and built again (line numbers are unchanged): " +
		strings.Join(notes, "; ") + ". Fix the imports in your source too."
}

func runOnce(ctx context.Context, sess sessionRunner, req Request) (*Outcome, error) {
	timeout := req.Timeout
	if timeout == 0 {
		timeout = 90 * time.Second
	}

	if outcome, err := runSingleHop(ctx, sess, req, timeout); !errors.Is(err, sandbox.ErrRunGoUnsupported) {
		return outcome, err
	}

	if req.Reset {
		if err := sess.Reset(ctx); err != nil {
			return nil, fmt.Errorf("reset sandbox: %w", err)
		}
	}
	return runMultiHop(ctx, sess, req, timeout)
}

func runSingleHop(ctx context.Context, sess sessionRunner, req Request, timeout time.Duration) (*Outcome, error) {
	preserve := req.PreserveDirs
	if req.Reset && len(preserve) == 0 {
		preserve = []string{sandbox.PersistDir}
	}
	res, err := sess.RunGo(ctx, sandbox.RunGoRequest{
		Reset:          req.Reset,
		PreserveDirs:   preserve,
		Files:          req.Files,
		BuildCommand:   buildCmd,
		RunCommand:     "./" + binPath,
		Env:            req.Env,
		Credentials:    req.Credentials,
		ResultPath:     resultPath,
		MaxResultBytes: maxResultBytes + 1024,
		PhaseTimeout:   timeout,
	})
	if err != nil {
		return nil, err
	}
	if res.TimedOut {
		return nil, &phaseError{phase: Phase(res.Phase), err: context.DeadlineExceeded}
	}

	buildStdout, tidied, moved := parseBuildStdout(res.BuildStdout)
	var warnings []string
	if len(moved) > 0 {
		warnings = append(warnings, movedWarning(moved))
	}

	if res.Phase == string(PhaseBuild) {
		outStdout, _, _ := parseBuildStdout(res.Stdout)
		if !res.StdoutTruncated {
			outStdout = buildStdout
		}
		return &Outcome{
			Phase:         PhaseBuild,
			ExitCode:      res.ExitCode,
			Stdout:        outStdout,
			Stderr:        res.Stderr,
			Duration:      res.BuildDuration,
			Tidied:        tidied,
			Warnings:      warnings,
			BuildDuration: res.BuildDuration,
		}, nil
	}

	var attachments []Attachment
	if res.HasAttachments {
		var attWarnings []string
		attachments, attWarnings = fetchSingleHopAttachments(ctx, sess)
		warnings = append(warnings, attWarnings...)
	}
	result, resultErr := parseSingleHopResult(res)
	if resultErr != "" {
		warnings = append(warnings, resultErr)
	}
	return &Outcome{
		Phase:         PhaseRun,
		ExitCode:      res.ExitCode,
		Stdout:        res.Stdout,
		Stderr:        res.Stderr,
		Duration:      res.BuildDuration + res.RunDuration,
		Result:        result,
		ResultError:   resultErr,
		Tidied:        tidied,
		Warnings:      warnings,
		Attachments:   attachments,
		BuildDuration: res.BuildDuration,
	}, nil
}

func fetchSingleHopAttachments(ctx context.Context, sess sessionRunner) ([]Attachment, []string) {
	nonce := rand.Text()
	fetch, err := sess.Execute(ctx, sandbox.Request{
		Command: fetchCmd(nonce),
		Timeout: 30 * time.Second,
		Raw:     true,
	})
	if err != nil {
		return nil, []string{fmt.Sprintf("couldn't fetch attachments: %v", err)}
	}
	if fetch.ExitCode != 0 {
		return nil, []string{fmt.Sprintf("couldn't fetch attachments: exit %d", fetch.ExitCode)}
	}
	_, _, attachments, warnings := parseFetchStdout(fetch.Stdout, nonce)
	return attachments, warnings
}

func parseSingleHopResult(res *sandbox.RunGoResult) (*Result, string) {
	if res.ResultReadErr != "" {
		return nil, fmt.Sprintf("couldn't fetch the result: %s", res.ResultReadErr)
	}
	if res.Result == "" && res.ResultSize > maxResultBytes {
		return nil, oversizeResultMsg(res.ResultSize)
	}
	return parseResult(res.Result)
}

func runMultiHop(ctx context.Context, sess sessionRunner, req Request, timeout time.Duration) (*Outcome, error) {
	// Phase 1: build (with tidy only if the lockfile falls short).
	build, err := sess.Execute(ctx, sandbox.Request{
		Files:   req.Files,
		Command: buildCmd,
		Timeout: timeout,
	})
	if err != nil {
		return nil, &phaseError{phase: PhaseBuild, err: err}
	}
	stdout, tidied, moved := parseBuildStdout(build.Stdout)
	var warnings []string
	if len(moved) > 0 {
		warnings = append(warnings, movedWarning(moved))
	}
	if build.ExitCode != 0 {
		return &Outcome{
			Phase:         PhaseBuild,
			ExitCode:      build.ExitCode,
			Stdout:        stdout,
			Stderr:        build.Stderr,
			Duration:      build.Duration,
			Tidied:        tidied,
			Warnings:      warnings,
			BuildDuration: build.Duration,
		}, nil
	}

	// Phase 2: run the binary with the requested env.
	runCmd := envPrefix(req.Env) + "./" + binPath
	run, err := sess.Execute(ctx, sandbox.Request{
		Command:     runCmd,
		Timeout:     timeout,
		Credentials: req.Credentials,
	})
	if err != nil {
		return nil, &phaseError{phase: PhaseRun, err: err}
	}

	// Phase 3: fetch the structured result and any bounded image
	// attachments in one round-trip, untruncated (Raw), with a fresh
	// nonce generated after Phase 2 exited so user output cannot forge
	// framing markers.
	nonce := rand.Text()
	fetch, fetchErr := sess.Execute(ctx, sandbox.Request{
		Command: fetchCmd(nonce),
		Timeout: 30 * time.Second,
		Raw:     true,
	})
	var result *Result
	var resultErr string
	var attachments []Attachment
	if fetchErr != nil {
		resultErr = fmt.Sprintf("couldn't fetch the result: %v", fetchErr)
	} else if fetch.ExitCode != 0 {
		resultErr = fmt.Sprintf("couldn't fetch the result: exit %d", fetch.ExitCode)
	} else {
		var attWarnings []string
		result, resultErr, attachments, attWarnings = parseFetchStdout(fetch.Stdout, nonce)
		warnings = append(warnings, attWarnings...)
	}
	if resultErr != "" {
		warnings = append(warnings, resultErr)
	}

	return &Outcome{
		Phase:         PhaseRun,
		ExitCode:      run.ExitCode,
		Stdout:        run.Stdout,
		Stderr:        run.Stderr,
		Duration:      build.Duration + run.Duration,
		Result:        result,
		Tidied:        tidied,
		Warnings:      warnings,
		Attachments:   attachments,
		ResultError:   resultErr,
		BuildDuration: build.Duration,
	}, nil
}

func oversizeResultMsg(bytesLen int64) string {
	return fmt.Sprintf("the result is %d KiB, over the %d KiB limit, so it was dropped: return less data (filter, summarize or page through it in the program)",
		bytesLen>>10, maxResultBytes>>10)
}

// parseResult decodes result.json's contents. An empty file means no
// result (a full program that didn't write one). Otherwise a result
// that can't be used comes back as a reason, never silently dropped.
//
// The file holds either the wrapper's envelope ({"kind": "ok",
// "value": ...} and the other kinds) or, from a full program, any
// other JSON value, which becomes the value of an ok result. A full
// program that marshals its answer straight into result.json is doing
// what the prompt asks ("write JSON to result.json"), so it isn't an
// error.
func parseResult(body string) (*Result, string) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, ""
	}
	if len(body) > maxResultBytes {
		return nil, oversizeResultMsg(int64(len(body)))
	}
	var raw json.RawMessage
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return nil, fmt.Sprintf("%s isn't valid JSON (%v); write a JSON value (it becomes result.value), or {\"kind\": \"ok\", \"value\": ...}", resultPath, err)
	}
	if r, ok := envelope(raw); ok {
		return r, ""
	}
	return &Result{Kind: "ok", Value: raw}, ""
}

// envelopeKeys are the fields of the result envelope.
var envelopeKeys = map[string]bool{"kind": true, "value": true, "message": true, "stack": true, "type": true}

// envelope decodes raw as a result envelope: a JSON object with a
// string "kind" and no keys outside envelopeKeys. Anything else, such
// as a Kubernetes object (its "kind" comes with "apiVersion" and
// "metadata"), isn't an envelope.
func envelope(raw json.RawMessage) (*Result, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil, false
	}
	var kind string
	// A JSON null unmarshals into a string without error; require a
	// real string.
	if k, ok := fields["kind"]; !ok || len(k) == 0 || k[0] != '"' || json.Unmarshal(k, &kind) != nil {
		return nil, false
	}
	for k := range fields {
		if !envelopeKeys[k] {
			return nil, false
		}
	}
	var r Result
	if json.Unmarshal(raw, &r) != nil {
		return nil, false
	}
	return &r, true
}

// parseBuildStdout strips buildCmd's marker lines from the build
// phase's stdout, reporting whether tidy ran and which modules it
// moved ("path old new").
func parseBuildStdout(s string) (stdout string, tidied bool, moved []string) {
	var keep []string
	for _, line := range strings.SplitAfter(s, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == markerTidy:
			tidied = true
		case strings.HasPrefix(trimmed, markerMoved+" "):
			moved = append(moved, strings.TrimPrefix(trimmed, markerMoved+" "))
		default:
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, ""), tidied, moved
}

// movedWarning explains a tidy that moved lockfile-pinned versions.
func movedWarning(moved []string) string {
	var b strings.Builder
	b.WriteString("go mod tidy moved modules off the sandbox's prewarmed versions:")
	for _, m := range moved {
		f := strings.Fields(m)
		if len(f) == 3 {
			fmt.Fprintf(&b, " %s %s -> %s;", f[0], f[1], f[2])
		} else {
			fmt.Fprintf(&b, " %s;", m)
		}
	}
	b.WriteString(" packages built against them compiled from source, which is slow and memory-hungry" +
		" (a client-go-sized rebuild can exceed the sandbox's memory)." +
		" Prefer curated packages, or drop the extra import that pulled these forward.")
	return b.String()
}

// envPrefix renders an env map as a deterministic shell prefix, e.g.
// `FOO='a' BAR='b' `. Returns "" if envs is empty.
func envPrefix(envs map[string]string) string {
	if len(envs) == 0 {
		return ""
	}
	keys := make([]string, 0, len(envs))
	for k := range envs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(shellQuote(envs[k]))
		b.WriteByte(' ')
	}
	return b.String()
}

// shellQuote wraps s for single-quoted use in a POSIX shell line.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
