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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"go/parser"
	"go/token"
	"sort"
	"strconv"
	"strings"

	"github.com/gke-demos/kode-gopher/dev/evals/tap"
	"github.com/gke-demos/kode-gopher/internal/mcp"
)

// ExecTool is kode-gopher's code-running tool.
const ExecTool = "execute_go_code"

// toolResult is an MCP CallToolResult.
type toolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

// FromTap turns one tap record into a Call. RunID, Scenario and Model
// are the caller's to fill.
func FromTap(rec tap.Record) Call {
	c := Call{Seq: rec.Seq, Tool: rec.Tool, StartedAt: rec.Start, LatencyMS: rec.LatencyMS}
	if c.Tool == ExecTool {
		fillExecInput(&c, rec.Arguments)
	} else {
		c.Arguments = rec.Arguments
	}
	switch {
	case rec.NoResponse:
		c.Outcome, c.ErrorKind = OutcomeNoResponse, "tool:no_response"
		return c
	case len(rec.Error) > 0 && string(rec.Error) != "null":
		c.Outcome, c.ErrorKind = OutcomeRPCError, "tool:rpc_error"
		c.ErrorExcerpt = excerpt(string(rec.Error))
		return c
	}
	var tr toolResult
	_ = json.Unmarshal(rec.Result, &tr)
	c.IsError = tr.IsError
	var text strings.Builder
	for _, ct := range tr.Content {
		c.OutputBytes += len(ct.Text)
		text.WriteString(ct.Text)
	}
	if c.Tool != ExecTool {
		c.Outcome = OutcomeOK
		if tr.IsError {
			c.Outcome, c.ErrorKind, c.ErrorExcerpt = OutcomeToolError, "tool:error", excerpt(text.String())
		}
		return c
	}
	var out mcp.ExecuteGoCodeOutput
	if len(tr.StructuredContent) == 0 || json.Unmarshal(tr.StructuredContent, &out) != nil || out.Phase == "" {
		// Refused before a build: bad input, credentials, the sandbox.
		c.Outcome, c.ErrorExcerpt = OutcomeToolError, excerpt(text.String())
		c.ErrorKind = "tool:" + classifyToolError(text.String())
		return c
	}
	fillExecOutput(&c, &out)
	// kode-gopher's "exit 0 reported as an error" case: the program ran
	// and exited 0, but its result.json was unusable or had no kind (a
	// verbatim program writing raw JSON without the {kind, value}
	// envelope). A snippet returning an error on purpose has kind
	// "error" and isn't counted.
	c.ExitZeroError = out.Phase == "run" && out.ExitCode == 0 && c.IsError && (out.Result == nil || out.Result.Kind == "")
	return c
}

func fillExecInput(c *Call, raw json.RawMessage) {
	var a mcp.ExecuteGoCodeArgs
	_ = json.Unmarshal(raw, &a)
	c.ExtraImports, c.ReadOnly = a.ExtraImports, a.ReadOnly
	// As kode-gopher's prepareInputFiles: whitespace-only code is no code,
	// and code plus files is rejected before anything is captured.
	hasCode, hasFiles := strings.TrimSpace(a.Code) != "", len(a.Files) > 0
	switch {
	case hasCode && hasFiles:
		c.Input, c.Arguments = "both", raw
		return
	case hasCode:
		c.Input, c.Files = "code", map[string]string{"main.go": a.Code}
	case hasFiles:
		c.Input, c.Files = "files", a.Files
	default:
		c.Arguments = raw // neither: keep what was sent
		return
	}
	c.CodeSHA256 = hashFiles(c.Files)
	c.Imports, c.Package, c.Lines = inspectGo(c.Files)
}

func fillExecOutput(c *Call, out *mcp.ExecuteGoCodeOutput) {
	c.Mode, c.Phase, c.Tidied, c.Repaired = out.Mode, out.Phase, out.Tidied, out.Repaired
	exit := out.ExitCode
	c.ExitCode = &exit
	c.BuildMS, c.DurationMS = out.BuildMS, out.DurationMS
	c.StdoutBytes, c.StderrBytes = len(out.Stdout), len(out.Stderr)
	c.Warnings = out.Warnings
	if out.Result != nil {
		c.ResultKind = out.Result.Kind
		if out.Result.Value != nil {
			if b, err := json.Marshal(out.Result.Value); err == nil {
				c.ResultBytes = len(b)
			}
		}
	}
	switch {
	case out.Phase == "build":
		c.Outcome = OutcomeBuildError
		c.ErrorKind = "build:" + ClassifyBuild(out.Stderr)
		c.ErrorExcerpt = buildExcerpt(out.Stderr)
	case out.ExitCode != 0 || (out.Result != nil && out.Result.Kind != "ok"):
		c.Outcome = OutcomeRunError
		kind, msg := classifyRun(out)
		c.ErrorKind, c.ErrorExcerpt = "run:"+kind, excerpt(msg)
	default:
		c.Outcome = OutcomeOK
	}
}

func hashFiles(files map[string]string) string {
	h := sha256.New()
	for _, p := range sortedKeys(files) {
		h.Write([]byte(p))
		h.Write([]byte{0})
		h.Write([]byte(files[p]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// inspectGo returns the sorted import paths across the .go files, the
// root file's package name, and the total line count. A file that
// doesn't parse up to its imports contributes lines only.
func inspectGo(files map[string]string) (imports []string, pkg string, lines int) {
	seen := map[string]bool{}
	fset := token.NewFileSet()
	for _, p := range sortedKeys(files) {
		if !strings.HasSuffix(p, ".go") {
			continue
		}
		src := files[p]
		lines += strings.Count(src, "\n")
		if src != "" && !strings.HasSuffix(src, "\n") {
			lines++
		}
		f, err := parser.ParseFile(fset, p, src, parser.ImportsOnly)
		if err != nil {
			continue
		}
		if pkg == "" && !strings.Contains(p, "/") {
			pkg = f.Name.Name
		}
		for _, im := range f.Imports {
			if path, err := strconv.Unquote(im.Path.Value); err == nil && !seen[path] {
				seen[path] = true
				imports = append(imports, path)
			}
		}
	}
	sort.Strings(imports)
	return imports, pkg, lines
}

// Annotate numbers retries across a run's execute_go_code calls (see
// Call.Attempt). calls must be in Seq order.
func Annotate(calls []Call) {
	var prev *Call
	n := 0
	for i := range calls {
		c := &calls[i]
		if c.Tool != ExecTool {
			continue
		}
		n++
		c.ExecIndex = n
		c.Attempt, c.RetryOf = 1, 0
		if prev != nil && prev.Outcome != OutcomeOK {
			c.Attempt, c.RetryOf = prev.Attempt+1, prev.Seq
		}
		prev = c
	}
}

// Stats summarizes a run's execute_go_code calls.
func Stats(calls []Call) ExecStats {
	var s ExecStats
	shas := map[string]bool{}
	for _, c := range calls {
		if c.Tool != ExecTool {
			continue
		}
		s.Calls++
		if c.Tidied {
			s.Tidied++
		}
		if c.Repaired {
			s.Repaired++
		}
		if c.CodeSHA256 != "" {
			shas[c.CodeSHA256] = true
		}
		switch c.Outcome {
		case OutcomeOK:
			s.OK++
			if s.FirstOKSeq == 0 {
				s.FirstOKSeq = c.Seq
			}
		case OutcomeBuildError:
			s.BuildErrors++
		case OutcomeRunError:
			s.RunErrors++
		default:
			s.ToolErrors++
		}
	}
	s.Snippets = len(shas)
	return s
}
