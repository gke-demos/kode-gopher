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

package driver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
)

func TestParseClaudeStream(t *testing.T) {
	f, err := os.Open("testdata/stream.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	res, err := ParseClaudeStream(f)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != corpus.StatusOK || res.Error != "" {
		t.Errorf("status = %q %q, want ok", res.Status, res.Error)
	}
	if res.Answer != "The api pod crashes: DATABASE_URL is unset." {
		t.Errorf("answer = %q", res.Answer)
	}
	if res.ModelResolved != "claude-sonnet-5-5" || res.Turns != 4 || res.CostUSD != 0.1234 {
		t.Errorf("model/turns/cost = %q %d %v", res.ModelResolved, res.Turns, res.CostUSD)
	}
	want := corpus.Usage{InputTokens: 10, OutputTokens: 200, CacheReadTokens: 3000, CacheWriteTokens: 4000}
	if res.Usage != want {
		t.Errorf("usage = %+v, want %+v", res.Usage, want)
	}
	wantUses := []ToolUse{
		{ID: "tu1", Name: "mcp__kodegopher__execute_go_code", IsError: true},
		{ID: "tu2", Name: "mcp__kodegopher__execute_go_code"},
		{ID: "tu3", Name: "Bash", IsError: true, Denied: true},
	}
	if !slices.Equal(res.ToolUses, wantUses) {
		t.Errorf("tool uses = %+v, want %+v", res.ToolUses, wantUses)
	}
}

func TestParseClaudeStreamNoResult(t *testing.T) {
	in := `{"type":"assistant","message":{"content":[{"type":"text","text":"partial answer"}]}}` + "\n"
	res, err := ParseClaudeStream(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != corpus.StatusError || res.Answer != "partial answer" {
		t.Errorf("got %q %q, want error with the last text as answer", res.Status, res.Answer)
	}
}

func TestParseClaudeStreamBudget(t *testing.T) {
	in := `{"type":"assistant","message":{"content":[{"type":"text","text":"The api pod lacks DATABASE_URL"}]}}` + "\n" +
		`{"type":"result","subtype":"error_max_budget_usd","is_error":true,"total_cost_usd":1.6}` + "\n"
	res, err := ParseClaudeStream(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != corpus.StatusBudget || res.CostUSD != 1.6 {
		t.Errorf("got %q $%v, want budget $1.6", res.Status, res.CostUSD)
	}
	if res.Answer != "The api pod lacks DATABASE_URL" {
		t.Errorf("answer = %q, want the partial text kept", res.Answer)
	}
}

func TestCleanEnv(t *testing.T) {
	got := CleanEnv([]string{
		"PATH=/bin", "CLAUDE_CODE_SESSION_ID=parent", "CLAUDECODE=1", "CLAUDE_CODE_USE_VERTEX=1",
		"CLAUDE_CONFIG_DIR=/home/me/.claude", "ANTHROPIC_VERTEX_PROJECT_ID=p",
	}, map[string]string{"CLAUDE_CONFIG_DIR": "/run/cfg"})
	want := []string{"PATH=/bin", "CLAUDE_CODE_USE_VERTEX=1", "ANTHROPIC_VERTEX_PROJECT_ID=p", "CLAUDE_CONFIG_DIR=/run/cfg"}
	if !slices.Equal(got, want) {
		t.Errorf("CleanEnv = %q, want %q", got, want)
	}
}

func TestClaudeArgs(t *testing.T) {
	c := NewClaude("")
	args := c.Args(Request{Model: "haiku", Prompt: "why?", System: "sys", BudgetUSD: 1.5, Server: MCPServer{Name: "kodegopher"}}, "/x/mcp.json")
	joined := strings.Join(args, " ")
	for _, want := range []string{"--model haiku", "--tools  --allowedTools mcp__kodegopher", "--permission-mode dontAsk",
		"--strict-mcp-config", "--mcp-config /x/mcp.json", "--append-system-prompt sys", "--max-budget-usd 1.5"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args lack %q: %s", want, joined)
		}
	}
}

// TestClaudeRun drives Run end to end with a fake claude that checks its
// environment and replays the fixture transcript.
func TestClaudeRun(t *testing.T) {
	dir := t.TempDir()
	fixture, err := filepath.Abs("testdata/stream.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "claude")
	script := "#!/bin/sh\n" +
		`[ -n "$CLAUDE_CODE_SESSION_ID" ] && { echo leaked >&2; exit 3; }` + "\n" +
		`[ -f "$work/mcp.json" ] || { echo no mcp config >&2; exit 4; }` + "\n" +
		`echo "$PWD" > "$work/pwd"; echo "$CLAUDE_CONFIG_DIR" >> "$work/pwd"` + "\n" +
		"cat " + fixture + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "parent")
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	work := filepath.Join(dir, "run")
	t.Setenv("work", work)
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	req := Request{
		Model: "sonnet", Prompt: "p", Workdir: work, Transcript: filepath.Join(work, "transcript.jsonl"),
		Server:  MCPServer{Name: "kodegopher", Command: "/bin/tap", Args: []string{"tap"}, Env: map[string]string{"HOME": "/empty"}},
		Timeout: time.Minute,
	}
	res, err := NewClaude(bin).Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != corpus.StatusOK || !strings.Contains(res.Answer, "DATABASE_URL") {
		t.Fatalf("got %q %q %q", res.Status, res.Error, res.Answer)
	}
	if !res.CostKnown {
		t.Error("CostKnown = false with a result event")
	}
	pwd, err := os.ReadFile(filepath.Join(work, "pwd"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range strings.Fields(string(pwd)) {
		if !strings.HasPrefix(d, tmp) {
			t.Errorf("agent dir %s is not under TMPDIR %s", d, tmp)
		}
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("agent dir %s not removed after the run", d)
		}
	}
	var cfg mcpConfigFile
	b, err := os.ReadFile(filepath.Join(work, "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if e := cfg.MCPServers["kodegopher"]; e.Command != "/bin/tap" || e.Env["HOME"] != "/empty" {
		t.Errorf("mcp.json entry = %+v", e)
	}
}

func TestClaudeRunTimeout(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	req := Request{Model: "m", Prompt: "p", Workdir: dir, Transcript: filepath.Join(dir, "t.jsonl"),
		Server: MCPServer{Name: "k"}, Timeout: 200 * time.Millisecond}
	res, err := NewClaude(bin).Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != corpus.StatusTimeout {
		t.Errorf("status = %q, want timeout", res.Status)
	}
}

// TestScratchRefusesProject: an agent started under a directory with
// agent instructions would load them.
func TestScratchRefusesProject(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(root, "tmp")
	if err := os.Mkdir(tmp, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	if d, err := Scratch("x-"); err == nil {
		t.Errorf("Scratch = %s, want an error inside a project", d)
	}
	// The same, through a symlink from outside the project.
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(tmp, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", alias)
	if d, err := Scratch("x-"); err == nil {
		t.Errorf("Scratch via symlink = %s, want an error inside a project", d)
	}
	entries, _ := os.ReadDir(tmp)
	if len(entries) != 0 {
		t.Errorf("refused scratch dir left behind: %v", entries)
	}
}

func TestNewUnknown(t *testing.T) {
	if _, err := New("gemini", ""); err == nil {
		t.Error("want an error for an unknown driver")
	}
}
