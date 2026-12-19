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

// Package driver runs an agent harness (Claude Code or core-agent) on
// one scenario prompt with exactly one MCP server, kode-gopher, and
// normalizes what it reports.
//
// A driver reports the final answer, cost, tokens and its own count of
// tool calls. It does not need to capture tool inputs and outputs: the
// runner wraps the MCP server in the tap (package tap), which records
// every call at the protocol boundary the same way for every driver.
package driver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
)

// MCPServer is the stdio MCP server a run registers, and the only tool
// source the agent gets.
type MCPServer struct {
	// Name the agent sees the server as; Claude Code names its tools
	// mcp__<Name>__<tool>, core-agent <Name>_<tool>.
	Name    string
	Command string
	Args    []string
	// Env is set on the server process, over the driver's environment.
	Env map[string]string
}

// Request is one agent run.
type Request struct {
	RunID  string
	Model  string
	System string
	Prompt string
	Server MCPServer
	// Workdir is the run's private directory: the driver's cwd and
	// config live under it.
	Workdir string
	// Transcript is where the driver writes the harness's raw output.
	Transcript string
	// BudgetUSD caps the run's spend (0 = no cap), where the harness
	// supports it.
	BudgetUSD float64
	Timeout   time.Duration
}

// ToolUse is one tool call as the harness reported it.
type ToolUse struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	IsError bool   `json:"is_error,omitempty"`
	Denied  bool   `json:"denied,omitempty"`
}

// Result is what a run produced.
type Result struct {
	Status string // a corpus.Status* value
	Error  string
	// Answer is the final answer; for a run that never finished it is
	// the last text the agent wrote (Status says which).
	Answer        string
	ModelResolved string
	Turns         int
	CostUSD       float64
	// CostKnown is false when the harness never reported a cost (killed,
	// crashed); the budget then charges the run its full reservation.
	CostKnown bool
	// Provider is the model API the harness used ("vertex",
	// "anthropic-vertex", "anthropic", ...).
	Provider string
	Usage    corpus.Usage
	ToolUses []ToolUse
	Duration time.Duration
}

// Driver runs agents of one harness.
type Driver interface {
	// Name is the harness's name in the corpus ("claude").
	Name() string
	// Version is the harness binary's version string, "" if unknown.
	Version(ctx context.Context) string
	// Run runs one agent to completion, timeout or budget. An error
	// means the run couldn't start; a run that started and failed
	// reports Status and Error in the Result.
	Run(ctx context.Context, req Request) (Result, error)
}

// Known reports whether name is a driver New knows (aliases included).
func Known(name string) bool {
	switch name {
	case "claude", "claude-code", "core-agent":
		return true
	}
	return false
}

// New returns the named driver. binary overrides the harness binary
// ("" = find it on PATH).
func New(name, binary string) (Driver, error) {
	switch name {
	case "claude", "claude-code":
		return NewClaude(binary), nil
	case "core-agent":
		return NewCoreAgent(binary), nil
	default:
		return nil, fmt.Errorf("unknown driver %q (have: claude, core-agent)", name)
	}
}

// keepClaudeEnv: CLAUDE* variables a nested harness keeps. Everything
// else CLAUDE-prefixed belongs to whatever session started the eval
// (its session id, IPC sockets) and must not reach the agent.
var keepClaudeEnv = []string{"CLAUDE_CODE_USE_", "CLAUDE_CODE_SKIP_"}

// CleanEnv returns environ without the parent session's CLAUDE*
// variables, plus extra (which wins).
func CleanEnv(environ []string, extra map[string]string) []string {
	out := make([]string, 0, len(environ)+len(extra))
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if _, override := extra[k]; override {
			continue
		}
		if strings.HasPrefix(k, "CLAUDE") && !hasAnyPrefix(k, keepClaudeEnv) {
			continue
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+extra[k])
	}
	return out
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// Environ is os.Environ, swappable in tests.
var Environ = os.Environ

// projectMarkers are files that make a coding agent load project context
// (instructions, settings, git status) from a directory or its ancestors.
var projectMarkers = []string{"CLAUDE.md", "CLAUDE.local.md", "AGENTS.md", "GEMINI.md", ".claude", ".git"}

// Scratch makes an empty directory outside any project for an agent's
// working directory or config: a run started inside the repo would pick
// up the repo's agent instructions and git status. The caller removes it.
func Scratch(prefix string) (string, error) {
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if m := ProjectMarker(resolved); m != "" {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("scratch dir %s is inside a project (%s); set TMPDIR outside any repo", resolved, m)
	}
	return resolved, nil
}

// ProjectMarker returns the first project marker found in dir's
// ancestors (dir excluded), "" if none.
func ProjectMarker(dir string) string {
	for d := filepath.Dir(dir); ; d = filepath.Dir(d) {
		for _, m := range projectMarkers {
			if _, err := os.Stat(filepath.Join(d, m)); err == nil {
				return filepath.Join(d, m)
			}
		}
		if filepath.Dir(d) == d {
			return ""
		}
	}
}
