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
	"regexp"
	"strings"

	"github.com/gke-demos/kode-gopher/internal/mcp"
)

// A rule maps an error text pattern to a category; the first match wins.
type rule struct {
	kind string
	re   *regexp.Regexp
}

func rules(pairs ...string) []rule {
	out := make([]rule, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, rule{pairs[i], regexp.MustCompile(pairs[i+1])})
	}
	return out
}

func first(rs []rule, text, fallback string) string {
	for _, r := range rs {
		if r.re.MatchString(text) {
			return r.kind
		}
	}
	return fallback
}

// Build failure categories, checked in order. Timeouts and module
// resolution come first: their stderr can also carry compiler noise.
var buildRules = rules(
	"timeout", `(?i)signal: killed|deadline exceeded|timed out|out of memory`,
	"missing_module", `no required module provides package|cannot find module providing package|unknown revision|module .* found, but does not contain package|is not in std|missing go\.sum entry`,
	"syntax", `syntax error|expected '|expected declaration|non-declaration statement`,
	"unused_import", `imported (as \w+ )?and not used`,
	"unused_variable", `declared and not used`,
	"no_field_or_method", `has no field or method|undefined \(type .* has no field or method|unknown field \S+ in struct literal`,
	"undefined", `undefined: `,
	"wrong_arg_count", `not enough arguments|too many arguments|not enough return values|too many return values`,
	"assignment_mismatch", `assignment mismatch`,
	"type_mismatch", `cannot use |mismatched types|cannot convert|invalid composite literal type|is not a type|cannot range over`,
	"invalid_operation", `invalid operation`,
	"wrapper_contract", `func run|missing function body|redeclared in this block|main redeclared`,
)

// ClassifyBuild names the category of a phase=build stderr. Unused
// imports count only when nothing else is wrong: kode-gopher repairs a
// build that fails on imports alone, so one that still fails with an
// unused import among other errors failed on the others.
func ClassifyBuild(stderr string) string {
	diag := buildDiagnostics(stderr)
	if rest := unusedImportRE.ReplaceAllString(diag, ""); rest != diag && hasDiagnostic(rest) {
		return first(buildRules, rest, "other")
	}
	return first(buildRules, diag, "other")
}

// hasDiagnostic reports whether s holds a compiler diagnostic line
// (file:line:col: ...), not just the package header or blank lines.
func hasDiagnostic(s string) bool { return diagLineRE.MatchString(s) }

var diagLineRE = regexp.MustCompile(`(?m)^\S+\.go:\d+(:\d+)?: `)

// unusedImportRE matches a whole unused-import diagnostic line.
var unusedImportRE = regexp.MustCompile(`(?m)^.*imported (as \w+ )?and not used.*$`)

// tidyNoise matches the progress lines of the `go mod tidy` kode-gopher
// runs when a build lacks a module. A successful tidy is followed by a
// second build, whose errors are what failed; tidy's "finding module"
// chatter must not make them look like module errors.
var tidyNoise = regexp.MustCompile(`^(go: (finding module for package|found |downloading |extracting )|::kode-gopher:)`)

// buildDiagnostics drops tidy progress lines from a build stderr.
func buildDiagnostics(stderr string) string {
	lines := strings.Split(stderr, "\n")
	keep := lines[:0:0]
	for _, l := range lines {
		if !tidyNoise.MatchString(strings.TrimSpace(l)) {
			keep = append(keep, l)
		}
	}
	return strings.Join(keep, "\n")
}

// Run failure categories for a run's error or panic message.
var runRules = rules(
	"in_cluster_config", `(?i)unable to load in-cluster configuration|KUBERNETES_SERVICE_HOST`,
	"forbidden", `(?i)forbidden|permission ?denied|\b403\b`,
	"unauthenticated", `(?i)unauthorized|unauthenticated|\b401\b|could not find default credentials|no credentials`,
	"not_found", `(?i)not ?found|\b404\b`,
	"connection", `(?i)connection refused|no such host|dial tcp|i/o timeout|unexpected EOF`,
	"timeout", `(?i)deadline exceeded|timed out|timeout`,
	"invalid_argument", `(?i)invalid ?argument|\b400\b|bad request`,
)

func classifyRun(out *mcp.ExecuteGoCodeOutput) (kind, msg string) {
	if out.Result == nil {
		// Exited or was killed before writing a result.
		msg = out.Stderr
		if strings.Contains(msg, "signal: killed") {
			return "killed", msg
		}
		return "exit", msg
	}
	msg = out.Result.Message
	switch out.Result.Kind {
	case "panic":
		if strings.Contains(msg, "nil pointer") {
			return "panic_nil", msg
		}
		return "panic", msg
	case "marshal_error":
		return "marshal_error", msg
	}
	if c := first(runRules, msg, ""); c != "" {
		return c, msg
	}
	if out.ExitCode != 0 && out.Result.Kind == "ok" {
		return "exit", out.Stderr
	}
	return "error", msg
}

var toolRules = rules(
	"invalid_input", `(?i)exactly one|mutually exclusive|not both|is required|invalid|reserved|must `,
	"credentials", `(?i)credential|token|oauth`,
	"sandbox", `(?i)sandbox|claim|pod|router|port-forward|session`,
	"timeout", `(?i)deadline exceeded|timed out|timeout`,
)

func classifyToolError(text string) string {
	return first(toolRules, text, "error")
}

const maxExcerpt = 600

func excerpt(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxExcerpt {
		return s
	}
	cut := maxExcerpt
	for cut > 0 && (s[cut]&0xC0) == 0x80 { // don't split a UTF-8 sequence
		cut--
	}
	return s[:cut] + "…"
}

// buildExcerpt keeps the compiler's file:line diagnostics, dropping the
// "# package" headers and go command chatter around them.
func buildExcerpt(stderr string) string {
	var keep []string
	for _, line := range strings.Split(buildDiagnostics(stderr), "\n") {
		if strings.Contains(line, ".go:") || strings.HasPrefix(line, "go: ") {
			keep = append(keep, strings.TrimSpace(line))
		}
	}
	if len(keep) == 0 {
		return excerpt(stderr)
	}
	return excerpt(strings.Join(keep, "\n"))
}
