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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
)

// Claude drives Claude Code headless (`claude -p`), in an empty working
// directory with an empty CLAUDE_CONFIG_DIR: no user settings, memory,
// hooks, plugins, skills or CLAUDE.md. No built-in tools; the one MCP
// server is allow-listed and permission mode dontAsk denies anything
// else.
type Claude struct {
	Binary string

	once    sync.Once
	version string
}

// NewClaude returns the Claude Code driver.
func NewClaude(binary string) *Claude {
	if binary == "" {
		binary = "claude"
	}
	return &Claude{Binary: binary}
}

// Name implements Driver.
func (c *Claude) Name() string { return "claude" }

// Version implements Driver.
func (c *Claude) Version(ctx context.Context) string {
	c.once.Do(func() {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, c.Binary, "--version").Output() // #nosec G204 -- the operator's harness binary
		if err == nil {
			c.version = strings.TrimSpace(string(out))
		}
	})
	return c.version
}

// Args builds the claude command line (without the binary).
func (c *Claude) Args(req Request, mcpConfig string) []string {
	args := []string{
		"-p", req.Prompt,
		"--model", req.Model,
		"--tools", "",
		"--allowedTools", "mcp__" + req.Server.Name,
		"--permission-mode", "dontAsk",
		"--setting-sources", "project",
		"--strict-mcp-config",
		"--mcp-config", mcpConfig,
		"--no-session-persistence",
		"--output-format", "stream-json", "--verbose",
	}
	if req.System != "" {
		args = append(args, "--append-system-prompt", req.System)
	}
	if req.BudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(req.BudgetUSD, 'f', -1, 64))
	}
	return args
}

type mcpConfigFile struct {
	MCPServers map[string]mcpServerEntry `json:"mcpServers"`
}

type mcpServerEntry struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env,omitempty"`
}

// Run implements Driver.
func (c *Claude) Run(ctx context.Context, req Request) (Result, error) {
	// The agent's cwd and Claude Code's config/cache live outside any
	// repo (see Scratch) and are thrown away after the run.
	cwd, err := Scratch("kode-eval-cwd-")
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = os.RemoveAll(cwd) }()
	cfgDir, err := Scratch("kode-eval-claude-")
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = os.RemoveAll(cfgDir) }()
	mcpPath := filepath.Join(req.Workdir, "mcp.json")
	cfg := mcpConfigFile{MCPServers: map[string]mcpServerEntry{req.Server.Name: {
		Type: "stdio", Command: req.Server.Command, Args: req.Server.Args, Env: req.Server.Env,
	}}}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return Result{}, err
	}
	if err := os.WriteFile(mcpPath, b, 0o600); err != nil {
		return Result{}, err
	}
	transcript, err := os.Create(req.Transcript)
	if err != nil {
		return Result{}, err
	}
	defer transcript.Close()

	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.Binary, c.Args(req, mcpPath)...) // #nosec G204 -- the operator's harness binary and the eval's own flags
	cmd.Dir = cwd
	cmd.Env = CleanEnv(Environ(), map[string]string{"CLAUDE_CONFIG_DIR": cfgDir})
	cmd.Stdout = transcript
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 15 * time.Second
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}
	waitErr := cmd.Wait()
	elapsed := time.Since(start)

	if _, err := transcript.Seek(0, io.SeekStart); err != nil {
		return Result{}, err
	}
	res, err := ParseClaudeStream(transcript)
	if err != nil {
		return Result{}, err
	}
	res.Duration, res.Provider = elapsed, claudeProvider(cmd.Env)
	for i := range res.ToolUses {
		res.ToolUses[i].Name = stripServer(res.ToolUses[i].Name, req.Server.Name)
	}
	switch {
	case waitErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		res.Status, res.Error = corpus.StatusTimeout, fmt.Sprintf("killed after %s", req.Timeout)
	case waitErr != nil && res.Status == corpus.StatusOK && res.Answer == "":
		res.Status, res.Error = corpus.StatusError, fmt.Sprintf("%v: %s", waitErr, tail(stderr.String(), 500))
	}
	return res, nil
}

// claudeProvider names the model API Claude Code uses, as core-agent
// names its providers.
func claudeProvider(env []string) string {
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "CLAUDE_CODE_USE_VERTEX=") && kv != "CLAUDE_CODE_USE_VERTEX=" && kv != "CLAUDE_CODE_USE_VERTEX=0":
			return "anthropic-vertex"
		case strings.HasPrefix(kv, "CLAUDE_CODE_USE_BEDROCK=") && kv != "CLAUDE_CODE_USE_BEDROCK=" && kv != "CLAUDE_CODE_USE_BEDROCK=0":
			return "bedrock"
		}
	}
	return "anthropic"
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// streamEvent is the subset of a stream-json event the parser reads.
type streamEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Model   string `json:"model"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	// result event
	Result            string  `json:"result"`
	IsError           bool    `json:"is_error"`
	NumTurns          int     `json:"num_turns"`
	TotalCostUSD      float64 `json:"total_cost_usd"`
	PermissionDenials []struct {
		ToolUseID string `json:"tool_use_id"`
	} `json:"permission_denials"`
	Usage struct {
		InputTokens              int64 `json:"input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

type contentBlock struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Text      string `json:"text"`
	ToolUseID string `json:"tool_use_id"`
	IsError   bool   `json:"is_error"`
}

// streamParser accumulates a transcript's events.
type streamParser struct {
	res      Result
	byID     map[string]int
	lastText string
	final    *streamEvent
}

func (p *streamParser) event(ev *streamEvent) {
	switch ev.Type {
	case "system":
		if ev.Subtype == "init" {
			p.res.ModelResolved = ev.Model
		}
	case "assistant":
		for _, b := range blocks(ev.Message.Content) {
			switch {
			case b.Type == "tool_use":
				p.byID[b.ID] = len(p.res.ToolUses)
				p.res.ToolUses = append(p.res.ToolUses, ToolUse{ID: b.ID, Name: b.Name})
			case b.Type == "text" && strings.TrimSpace(b.Text) != "":
				p.lastText = b.Text
			}
		}
	case "user":
		for _, b := range blocks(ev.Message.Content) {
			if i, ok := p.byID[b.ToolUseID]; ok && b.Type == "tool_result" {
				p.res.ToolUses[i].IsError = b.IsError
			}
		}
	case "result":
		p.final = ev
	}
}

// finish applies the result event, which carries the answer, cost and
// usage.
func (p *streamParser) finish() Result {
	res, final := p.res, p.final
	if final == nil {
		res.Status, res.Error, res.Answer = corpus.StatusError, "no result event", p.lastText
		return res
	}
	res.Answer = final.Result
	if res.Answer == "" && (final.IsError || final.Subtype != "success") {
		res.Answer = p.lastText
	}
	res.CostKnown = true
	res.Turns = final.NumTurns
	res.CostUSD = final.TotalCostUSD
	res.Usage = corpus.Usage{
		InputTokens: final.Usage.InputTokens, OutputTokens: final.Usage.OutputTokens,
		CacheReadTokens: final.Usage.CacheReadInputTokens, CacheWriteTokens: final.Usage.CacheCreationInputTokens,
	}
	for _, d := range final.PermissionDenials {
		if i, ok := p.byID[d.ToolUseID]; ok {
			res.ToolUses[i].Denied = true
		}
	}
	if final.IsError || final.Subtype != "success" {
		res.Status = corpus.StatusError
		if strings.Contains(final.Subtype, "budget") {
			res.Status = corpus.StatusBudget
		}
		res.Error = final.Subtype
		if res.Answer != "" {
			res.Error += ": " + tail(res.Answer, 300)
		}
	}
	return res
}

// ParseClaudeStream normalizes a `claude -p --output-format stream-json
// --verbose` transcript. Lines that aren't JSON are skipped.
func ParseClaudeStream(r io.Reader) (Result, error) {
	p := &streamParser{res: Result{Status: corpus.StatusOK}, byID: map[string]int{}}
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if ev, ok := decodeEvent(line); ok {
			p.event(ev)
		}
		if errors.Is(err, io.EOF) {
			return p.finish(), nil
		}
		if err != nil {
			return p.finish(), err
		}
	}
}

func decodeEvent(line []byte) (*streamEvent, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return nil, false
	}
	var ev streamEvent
	if json.Unmarshal(line, &ev) != nil {
		return nil, false
	}
	return &ev, true
}

// blocks decodes message content, which is a string or a block list.
func blocks(raw json.RawMessage) []contentBlock {
	var out []contentBlock
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}
	_ = json.Unmarshal(raw, &out)
	return out
}
