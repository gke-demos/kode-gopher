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
	"errors"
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
	if !res.CostKnown || res.Provider == "" {
		t.Errorf("CostKnown %v provider %q", res.CostKnown, res.Provider)
	}
	for _, u := range res.ToolUses {
		if strings.HasPrefix(u.Name, "mcp__") {
			t.Errorf("tool name %q keeps the server prefix", u.Name)
		}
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

func TestNewCoreAgentBinary(t *testing.T) {
	t.Setenv("CORE_AGENT_BIN", "/opt/core-agent")
	d, err := New("core-agent", "")
	if err != nil || d.(*CoreAgent).Binary != "/opt/core-agent" || d.Name() != "core-agent" {
		t.Errorf("New(core-agent) = %+v, %v", d, err)
	}
	if d, err := New("core-agent", "/x/ca"); err != nil || d.(*CoreAgent).Binary != "/x/ca" {
		t.Errorf("an explicit binary wins: %+v, %v", d, err)
	}
	// Runs start in a scratch dir: a relative path must be made absolute,
	// a bare name left for PATH.
	t.Setenv("CORE_AGENT_BIN", "bin/core-agent")
	if b := NewCoreAgent("").Binary; !filepath.IsAbs(b) {
		t.Errorf("relative CORE_AGENT_BIN kept as %q", b)
	}
	if b := NewCoreAgent("core-agent").Binary; b != "core-agent" {
		t.Errorf("bare name changed to %q", b)
	}
}

func TestNewUnknown(t *testing.T) {
	if _, err := New("gemini", ""); err == nil {
		t.Error("want an error for an unknown driver")
	}
}

func TestParseCoreAgentStream(t *testing.T) {
	f, err := os.Open("testdata/core-agent-stream.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	res, err := ParseCoreAgentStream(f, "kodegopher")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != corpus.StatusOK || res.Answer != "The `api` deployment exits: DATABASE_URL is not set." {
		t.Errorf("status %q answer %q", res.Status, res.Answer)
	}
	if !res.CostKnown || res.CostUSD != 0.042 || res.Turns != 4 || res.ModelResolved != "claude-sonnet-5-5" {
		t.Errorf("result = %+v", res)
	}
	want := corpus.Usage{InputTokens: 1200, OutputTokens: 350, CacheReadTokens: 7000, CacheWriteTokens: 800, ReasoningTokens: 40}
	if res.Usage != want {
		t.Errorf("usage = %+v, want %+v", res.Usage, want)
	}
	if len(res.ToolUses) != 3 || res.ToolUses[0].Name != "execute_go_code" || !res.ToolUses[0].IsError ||
		res.ToolUses[1].IsError || res.ToolUses[2].Name != "lookup_package_docs" {
		t.Errorf("tool uses = %+v", res.ToolUses)
	}
}

func TestParseCoreAgentStreamOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		in, status string
		costKnown  bool
	}{
		"no result":   {`{"type":"text_delta","text":"half"}`, corpus.StatusError, false},
		"model error": {`{"type":"result","stop_reason":"error","error":"anthropic: 403","usage":{}}`, corpus.StatusError, true},
		"max tokens":  {`{"type":"result","stop_reason":"max_tokens","text":"x","usage":{}}`, corpus.StatusOK, true},
		"unpriced":    {`{"type":"result","stop_reason":"stop","text":"x","usage":{"unpriced":true}}`, corpus.StatusOK, false},
	} {
		res, err := ParseCoreAgentStream(strings.NewReader(tc.in+"\n"), "kodegopher")
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != tc.status || res.CostKnown != tc.costKnown {
			t.Errorf("%s: status %q costKnown %v, want %q %v", name, res.Status, res.CostKnown, tc.status, tc.costKnown)
		}
	}
}

// TestRefineCoreAgent uses the shapes core-agent -p really writes: a cut
// run ends with stop_reason "error" and a cancellation error either way,
// and only stderr names the cost ceiling.
func TestRefineCoreAgent(t *testing.T) {
	const cut = `{"type":"result","stop_reason":"error","error":"anthropic-vertex: stream: context canceled","cost_usd":1.02,"usage":{"cost_usd":1.02}}`
	const deadline = `{"type":"result","stop_reason":"error","error":"vertex: context deadline exceeded","cost_usd":0.4,"usage":{"cost_usd":0.4}}`
	exitErr := errors.New("exit status 1")
	for name, tc := range map[string]struct {
		in, stderr string
		waitErr    error
		exit       int
		elapsed    time.Duration
		status     string
		cost       float64
		costKnown  bool
		answer     bool
	}{
		"cost ceiling": {in: cut, stderr: "agent: turn 7: cost_ceiling guardrail cut the turn in flight — session cost $1.02 >= $1.00\n",
			waitErr: exitErr, exit: 1, elapsed: time.Minute, status: corpus.StatusBudget, cost: 1.02, costKnown: true},
		"wallclock": {in: deadline, waitErr: exitErr, exit: 1, elapsed: 10 * time.Minute,
			status: corpus.StatusTimeout, cost: 0.4, costKnown: true},
		"model error": {in: `{"type":"result","stop_reason":"error","error":"anthropic: 403","usage":{}}`, stderr: "boom\n",
			waitErr: exitErr, exit: 1, elapsed: time.Second, status: corpus.StatusError, costKnown: true},
		"refused to start": {in: ``, stderr: "config: model x is unpriced; --max-session-cost-usd needs pricing\n",
			waitErr: exitErr, exit: coreAgentExitConfig, elapsed: time.Second, status: corpus.StatusError, costKnown: true},
		"crashed": {in: `{"type":"text_delta","text":"half"}`, stderr: "panic\n",
			waitErr: exitErr, exit: 1, elapsed: time.Second, status: corpus.StatusError, costKnown: false, answer: true},
		"answer, then non-zero exit": {in: `{"type":"result","stop_reason":"stop","text":"the answer","cost_usd":0.1,"usage":{"cost_usd":0.1}}`,
			waitErr: exitErr, exit: 1, elapsed: time.Second, status: corpus.StatusOK, cost: 0.1, costKnown: true, answer: true},
	} {
		res, err := ParseCoreAgentStream(strings.NewReader(tc.in+"\n"), "kodegopher")
		if err != nil {
			t.Fatal(err)
		}
		refineCoreAgent(&res, tc.waitErr, tc.exit, tc.stderr, tc.elapsed, 10*time.Minute)
		if res.Status != tc.status || res.CostKnown != tc.costKnown || res.CostUSD != tc.cost || (res.Answer != "") != tc.answer {
			t.Errorf("%s: status %q cost %v known %v answer %q, want %q %v %v", name, res.Status, res.CostUSD, res.CostKnown,
				res.Answer, tc.status, tc.cost, tc.costKnown)
		}
		if res.Status != corpus.StatusOK && tc.stderr != "" && !strings.Contains(res.Error, strings.TrimSpace(tc.stderr)) {
			t.Errorf("%s: error %q lacks the stderr tail", name, res.Error)
		}
	}
}

// TestCoreAgentRunKilled: past the backstop the process is killed, and
// the cost is unknown (the runner charges the cap).
func TestCoreAgentRunKilled(t *testing.T) {
	dir := t.TempDir()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	bin := filepath.Join(t.TempDir(), "core-agent")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 10\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	res, err := NewCoreAgent(bin).Run(ctx, Request{Model: "claude-haiku-4-5", Prompt: "p", Workdir: dir,
		Transcript: filepath.Join(dir, "t.jsonl"), Server: MCPServer{Name: "kodegopher", Command: "/bin/true"}, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != corpus.StatusTimeout || res.CostKnown {
		t.Errorf("status %q costKnown %v", res.Status, res.CostKnown)
	}
}

// TestCoreAgentRun drives Run end to end with a fake core-agent that
// checks its environment and config, then replays the fixture.
func TestCoreAgentRun(t *testing.T) {
	dir := t.TempDir()
	fixture, err := filepath.Abs("testdata/core-agent-stream.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(dir, "run")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("work", work)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	t.Setenv("ANTHROPIC_API_KEY", "must-not-leak")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "must-not-leak")
	t.Setenv("ANTHROPIC_VERTEX_PROJECT_ID", "proj")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv("GOOGLE_CLOUD_LOCATION", "")
	t.Setenv("CLOUD_ML_REGION", "")
	bin := filepath.Join(dir, "core-agent")
	script := "#!/bin/sh\n" +
		`[ -n "$ANTHROPIC_API_KEY$OTEL_EXPORTER_OTLP_ENDPOINT" ] && { echo leaked >&2; exit 3; }` + "\n" +
		`[ "$GOOGLE_CLOUD_PROJECT/$GOOGLE_CLOUD_LOCATION" = "proj/global" ] || { echo "project/location $GOOGLE_CLOUD_PROJECT/$GOOGLE_CLOUD_LOCATION" >&2; exit 4; }` + "\n" +
		`grep -q '"mcp:kodegopher_\*"' "$work/core-agent/config.json" || { echo no allowlist >&2; exit 5; }` + "\n" +
		`grep -q '"agentic_never": true' "$work/core-agent/mcp.json" || { echo no mcp.json >&2; exit 6; }` + "\n" +
		`grep -q '"HOME": "/empty"' "$work/core-agent/mcp.json" || { echo no server env >&2; exit 7; }` + "\n" +
		`grep -q '"GOOGLE_APPLICATION_CREDENTIALS": ""' "$work/core-agent/mcp.json" || { echo ADC not blanked for the server >&2; exit 8; }` + "\n" +
		`echo "$PWD" > "$work/dirs"; echo "$HOME" >> "$work/dirs"` + "\n" +
		"cat " + fixture + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	req := Request{
		Model: "gemini-4-hydrogen", Prompt: "p", Workdir: work, Transcript: filepath.Join(work, "transcript.jsonl"),
		Server:  MCPServer{Name: "kodegopher", Command: "/bin/tap", Args: []string{"tap"}, Env: map[string]string{"HOME": "/empty", "GOOGLE_APPLICATION_CREDENTIALS": ""}},
		Timeout: time.Minute, BudgetUSD: 1.5,
	}
	c := NewCoreAgent(bin)
	res, err := c.Run(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != corpus.StatusOK || res.Provider != "vertex" || !strings.Contains(res.Answer, "DATABASE_URL") {
		t.Fatalf("got %q %q provider %q answer %q", res.Status, res.Error, res.Provider, res.Answer)
	}
	dirs, err := os.ReadFile(filepath.Join(work, "dirs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range strings.Fields(string(dirs)) {
		if !strings.HasPrefix(d, tmp) {
			t.Errorf("agent dir %s is not under TMPDIR %s", d, tmp)
		}
		if _, err := os.Stat(d); !os.IsNotExist(err) {
			t.Errorf("agent dir %s not removed after the run", d)
		}
	}
	args := strings.Join(c.Args(req, "/x/config.json"), " ")
	for _, want := range []string{"--provider vertex --model gemini-4-hydrogen", "--permission-mode allow", "--no-mcp-digest",
		"--agentic-tools=false", "--max-session-cost-usd=1.5", "--output-format stream-json"} {
		if !strings.Contains(args, want) {
			t.Errorf("args lack %q: %s", want, args)
		}
	}
	req.BudgetUSD = 0
	if args := strings.Join(c.Args(req, "/x/config.json"), " "); !strings.Contains(args, "--max-session-cost-usd=0") {
		t.Errorf("no run budget must turn core-agent's own ceiling off: %s", args)
	}
	if NewCoreAgent("x").ProviderFor("claude-haiku-4-5") != "anthropic-vertex" {
		t.Error("Claude models run on anthropic-vertex")
	}
}

// TestCoreAgentLocation: a regional Claude setup (CLOUD_ML_REGION) must
// not send Gemini runs to its region; an explicit location wins.
func TestCoreAgentLocation(t *testing.T) {
	loc := func(env []string, provider string) string {
		for _, kv := range coreAgentEnv(env, "/h", provider) {
			if v, ok := strings.CutPrefix(kv, "GOOGLE_CLOUD_LOCATION="); ok {
				return v
			}
		}
		return ""
	}
	regional := []string{"CLOUD_ML_REGION=us-east5"}
	if got := loc(regional, "vertex"); got != "global" {
		t.Errorf("gemini location = %q, want global", got)
	}
	if got := loc(regional, "anthropic-vertex"); got != "us-east5" {
		t.Errorf("claude location = %q, want us-east5", got)
	}
	if got := loc(append(regional, "GOOGLE_CLOUD_LOCATION=europe-west4"), "vertex"); got != "europe-west4" {
		t.Errorf("explicit location = %q", got)
	}
}
