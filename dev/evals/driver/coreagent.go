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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
)

// CoreAgent drives core-agent headless (`core-agent -p`), configured as
// k8s-lookout's triage eval configures it: HOME and the working directory
// are empty scratch dirs and the agents dir (`-c`) holds only a per-run
// config.json and mcp.json, so no operator AGENTS.md, skills, memory or
// trust store. Every built-in tool is disabled and permission mode
// `allow` rejects any call the allowlist (the one MCP server) doesn't
// name. MCP response digesting, agentic tools, background agents, the
// watchdog and session titles are off, so the model sees kode-gopher's
// responses as Claude Code does.
type CoreAgent struct {
	Binary string
	// Provider pins core-agent's model provider; "" picks it from the
	// model (see ProviderFor).
	Provider string

	once    sync.Once
	version string
}

// NewCoreAgent returns the core-agent driver. binary "" means
// $CORE_AGENT_BIN, else core-agent on PATH; $CORE_AGENT_PROVIDER pins
// the provider.
func NewCoreAgent(binary string) *CoreAgent {
	if binary == "" {
		binary = os.Getenv("CORE_AGENT_BIN")
	}
	if binary == "" {
		binary = "core-agent"
	}
	// Runs start in a scratch dir, where a relative path would resolve
	// against it; bare names are looked up on PATH.
	if strings.ContainsRune(binary, filepath.Separator) {
		if abs, err := filepath.Abs(binary); err == nil {
			binary = abs
		}
	}
	return &CoreAgent{Binary: binary, Provider: os.Getenv("CORE_AGENT_PROVIDER")}
}

// coreAgentBuiltins are core-agent's built-in tools, all disabled: the
// agent's only tools are kode-gopher's.
var coreAgentBuiltins = []string{
	"bash", "read_file", "read_many_files", "view_file_outline", "write_file", "edit_file", "delete_file", "stat",
	"list_dir", "glob", "grep", "json_query", "fetch_url", "alert", "wait_and_verify", "todo", "record_plan",
	"sciontool_status",
}

// coreAgentDropEnv: credentials and settings of the operator's own
// core-agent that would change what a run does or who pays for it.
var (
	coreAgentDropEnv    = []string{"ANTHROPIC_API_KEY", "GOOGLE_API_KEY", "GEMINI_API_KEY", "CORE_AGENT_AGENT_ENGINE"}
	coreAgentDropPrefix = []string{"CORE_AGENT_MEMORY_", "OTEL_"}
)

// Name implements Driver.
func (c *CoreAgent) Name() string { return "core-agent" }

// Version implements Driver.
func (c *CoreAgent) Version(ctx context.Context) string {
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

// ProviderFor is the pinned provider, else Gemini models on vertex and
// everything else (Claude) on anthropic-vertex, so one eval can mix them.
func (c *CoreAgent) ProviderFor(model string) string {
	if c.Provider != "" {
		return c.Provider
	}
	if strings.HasPrefix(model, "gemini") {
		return "vertex"
	}
	return "anthropic-vertex"
}

// Config is the run's agents-dir config.json.
func (c *CoreAgent) Config(req Request) map[string]any {
	wall := 0
	if req.Timeout > 0 {
		wall = int(req.Timeout.Seconds())
	}
	return map[string]any{
		"version": 1,
		"model": map[string]any{
			"provider": c.ProviderFor(req.Model), "name": req.Model,
			"builtin_tools": map[string]any{"web_search": false},
		},
		"permissions": map[string]any{"mode": "allow", "use_builtin_allow": false, "allow": []string{"mcp:" + req.Server.Name + "_*"}},
		"tools":       map[string]any{"disable": coreAgentBuiltins},
		"agent":       map[string]any{"session_title": false, "max_wallclock_seconds": wall},
	}
}

// MCPConfig is the run's agents-dir mcp.json: the one stdio server,
// never digested or wrapped.
func (c *CoreAgent) MCPConfig(req Request) map[string]any {
	return map[string]any{"version": 1, "agentic_wrap": false, "servers": map[string]any{
		req.Server.Name: map[string]any{
			"transport": "stdio", "command": req.Server.Command, "args": req.Server.Args,
			"env": req.Server.Env, "agentic_never": true,
		},
	}}
}

// Args builds the core-agent command line (without the binary).
func (c *CoreAgent) Args(req Request, configPath string) []string {
	args := []string{
		"-p", req.Prompt, "-c", configPath,
		"--provider", c.ProviderFor(req.Model), "--model", req.Model,
		"--permission-mode", "allow",
		"--no-mcp-digest", "--agentic-tools=false", "--no-background-agents",
		"--checkpoint=off", "--watchdog=off", "--no-pricing-refresh",
		"--output-format", "stream-json", "-q", "--color", "never",
	}
	if req.System != "" {
		args = append(args, "--append-system-prompt", req.System)
	}
	// Always explicit: without the flag core-agent applies its own
	// unattended default ceiling; 0 turns the ceiling off, as no
	// --max-budget-usd does for Claude Code.
	args = append(args, "--max-session-cost-usd="+strconv.FormatFloat(max(req.BudgetUSD, 0), 'f', -1, 64))
	return args
}

// coreAgentEnv is the agent's environment: the operator's, minus the
// variables above, with HOME at an empty dir. Model calls authenticate
// with Google ADC, which core-agent would look for under the new HOME,
// so the real ADC file is named explicitly. GOOGLE_CLOUD_PROJECT
// defaults from the Claude Vertex project. GOOGLE_CLOUD_LOCATION, when
// not set, is `global` for Gemini on vertex (Gemini 4 models are served
// there only) and CLOUD_ML_REGION (else `global`) for Claude on
// anthropic-vertex: one eval can mix both, and a regional Claude setup
// must not send Gemini runs to its region.
func coreAgentEnv(environ []string, home, provider string) []string {
	get := func(k string) string {
		for i := len(environ) - 1; i >= 0; i-- {
			if key, v, ok := strings.Cut(environ[i], "="); ok && key == k {
				return v
			}
		}
		return ""
	}
	extra := map[string]string{"HOME": home}
	if get("GOOGLE_APPLICATION_CREDENTIALS") == "" {
		if h, err := os.UserHomeDir(); err == nil {
			adc := filepath.Join(h, ".config", "gcloud", "application_default_credentials.json")
			if _, err := os.Stat(adc); err == nil {
				extra["GOOGLE_APPLICATION_CREDENTIALS"] = adc
			}
		}
	}
	if get("GOOGLE_CLOUD_PROJECT") == "" && get("ANTHROPIC_VERTEX_PROJECT_ID") != "" {
		extra["GOOGLE_CLOUD_PROJECT"] = get("ANTHROPIC_VERTEX_PROJECT_ID")
	}
	if get("GOOGLE_CLOUD_LOCATION") == "" {
		loc := "global"
		if r := get("CLOUD_ML_REGION"); r != "" && provider != "vertex" {
			loc = r
		}
		extra["GOOGLE_CLOUD_LOCATION"] = loc
	}
	var kept []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if hasAnyPrefix(k, coreAgentDropPrefix) || contains(coreAgentDropEnv, k) {
			continue
		}
		kept = append(kept, kv)
	}
	return CleanEnv(kept, extra)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Run implements Driver.
func (c *CoreAgent) Run(ctx context.Context, req Request) (Result, error) {
	cwd, err := Scratch("kode-eval-cwd-")
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = os.RemoveAll(cwd) }()
	home, err := Scratch("kode-eval-home-")
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = os.RemoveAll(home) }()
	// The agents dir stays in the run dir as a record of the setup.
	agents := filepath.Join(req.Workdir, "core-agent")
	if err := os.MkdirAll(agents, 0o750); err != nil {
		return Result{}, err
	}
	cfgPath := filepath.Join(agents, "config.json")
	for name, v := range map[string]any{"config.json": c.Config(req), "mcp.json": c.MCPConfig(req)} {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return Result{}, err
		}
		if err := os.WriteFile(filepath.Join(agents, name), b, 0o600); err != nil {
			return Result{}, err
		}
	}
	transcript, err := os.Create(req.Transcript)
	if err != nil {
		return Result{}, err
	}
	defer transcript.Close()

	// core-agent stops itself at max_wallclock_seconds; the kill is the
	// backstop a minute later.
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Timeout+time.Minute)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.Binary, c.Args(req, cfgPath)...) // #nosec G204 -- the operator's harness binary and the eval's own flags
	cmd.Dir = cwd
	cmd.Env = coreAgentEnv(Environ(), home, c.ProviderFor(req.Model))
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
	res, err := ParseCoreAgentStream(transcript, req.Server.Name)
	if err != nil {
		return Result{}, err
	}
	res.Duration, res.Provider = elapsed, c.ProviderFor(req.Model)
	exit := 0
	var ee *exec.ExitError
	if errors.As(waitErr, &ee) {
		exit = ee.ExitCode()
	}
	if waitErr != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		res.Status, res.Error = corpus.StatusTimeout, fmt.Sprintf("killed after %s", req.Timeout+time.Minute)
		res.CostKnown = false
		return res, nil
	}
	refineCoreAgent(&res, waitErr, exit, stderr.String(), elapsed, req.Timeout)
	return res, nil
}

// coreAgentExitConfig is core-agent's exit code for a configuration error
// (runner.ExitConfigError there): it refused to start, before any model
// call, e.g. an unpriced model under a cost ceiling.
const coreAgentExitConfig = 2

var costCutRE = regexp.MustCompile(`(?i)cost.?ceiling\S*\s+guardrail cut`)

// refineCoreAgent sets what the transcript alone can't tell. In -p mode
// core-agent ends a cut run with stop_reason "error" and the model
// client's cancellation error either way: its cost ceiling names itself
// only on stderr ("cost_ceiling guardrail cut the turn in flight"), and
// max_wallclock_seconds surfaces as a context deadline.
func refineCoreAgent(res *Result, waitErr error, exit int, stderr string, elapsed, timeout time.Duration) {
	if res.Status == corpus.StatusOK {
		if waitErr != nil && res.Answer == "" {
			res.Status, res.Error = corpus.StatusError, fmt.Sprintf("%v: %s", waitErr, tail(stderr, 500))
		}
		return
	}
	if res.Error == "no result event" && exit == coreAgentExitConfig {
		// Nothing was spent; charging the run's cap would let one
		// misconfigured arm drain the budget of all the others.
		res.CostKnown, res.CostUSD = true, 0
		res.Error = fmt.Sprintf("core-agent refused to start (exit %d): %s", exit, tail(stderr, 500))
		return
	}
	switch {
	case costCutRE.MatchString(stderr):
		res.Status = corpus.StatusBudget
	case strings.Contains(res.Error, "deadline exceeded") || (timeout > 0 && elapsed >= timeout):
		res.Status = corpus.StatusTimeout
	}
	if s := tail(stderr, 500); s != "" {
		res.Error += ": " + s
	}
}

// coreAgentEvent is the subset of core-agent's stream-json events the
// parser reads (pkg/runner/output_format.go there).
type coreAgentEvent struct {
	Type       string         `json:"type"`
	Text       string         `json:"text"`
	Name       string         `json:"name"`
	Response   map[string]any `json:"response"`
	StopReason string         `json:"stop_reason"`
	Model      string         `json:"model"`
	CostUSD    float64        `json:"cost_usd"`
	Error      string         `json:"error"`
	Usage      struct {
		Turns                    int   `json:"turns"`
		UncachedInputTokens      int64 `json:"uncached_input_tokens"`
		CachedInputTokens        int64 `json:"cached_input_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
		ThoughtsTokens           int64 `json:"thoughts_tokens"`
		Unpriced                 bool  `json:"unpriced"`
	} `json:"usage"`
}

// ParseCoreAgentStream normalizes a `core-agent -p --output-format
// stream-json` transcript. core-agent emits no tool-call ids, so results
// pair with calls first-in-first-out per tool name. The result event's
// text joins every text delta, narration between tool calls included;
// the answer is the text after the last tool result. Tool names are
// reported without the server prefix (core-agent names them
// <server>_<tool>), as Claude's are.
func ParseCoreAgentStream(r io.Reader, server string) (Result, error) {
	res := Result{Status: corpus.StatusOK}
	pending := map[string][]int{}
	var tailText strings.Builder
	var final *coreAgentEvent
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, rerr := br.ReadBytes('\n')
		var ev coreAgentEvent
		if len(bytes.TrimSpace(line)) > 0 && json.Unmarshal(line, &ev) == nil {
			switch ev.Type {
			case "text_delta":
				tailText.WriteString(ev.Text)
			case "tool_call":
				pending[ev.Name] = append(pending[ev.Name], len(res.ToolUses))
				res.ToolUses = append(res.ToolUses, ToolUse{Name: stripServer(ev.Name, server)})
			case "tool_result":
				if q := pending[ev.Name]; len(q) > 0 {
					pending[ev.Name] = q[1:]
					u := &res.ToolUses[q[0]]
					msg, _ := ev.Response["error"].(string)
					isErr, _ := ev.Response["isError"].(bool)
					u.IsError = msg != "" || isErr
					u.Denied = strings.Contains(msg, "requires an allowlist entry")
				}
				tailText.Reset()
			case "result":
				e := ev
				final = &e
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return res, rerr
		}
	}
	answer := strings.TrimSpace(tailText.String())
	if final == nil {
		res.Status, res.Error, res.Answer = corpus.StatusError, "no result event", answer
		return res, nil
	}
	if answer == "" {
		answer = strings.TrimSpace(final.Text)
	}
	res.Answer, res.ModelResolved, res.Turns, res.CostUSD = answer, final.Model, final.Usage.Turns, final.CostUSD
	res.CostKnown = !final.Usage.Unpriced
	res.Usage = corpus.Usage{
		InputTokens: final.Usage.UncachedInputTokens, OutputTokens: final.Usage.OutputTokens,
		CacheReadTokens: final.Usage.CachedInputTokens, CacheWriteTokens: final.Usage.CacheCreationInputTokens,
		ReasoningTokens: final.Usage.ThoughtsTokens,
	}
	// -p writes the model's finish reason, or "error" with the error;
	// budget and timeout cuts are told apart in Run (refineCoreAgent).
	if final.Error != "" || final.StopReason == "error" {
		res.Status, res.Error = corpus.StatusError, tail(final.StopReason+": "+final.Error, 500)
	}
	return res, nil
}

// stripServer turns <server>_<tool> (core-agent) or mcp__<server>__<tool>
// (Claude Code) into <tool>; other names are kept.
func stripServer(name, server string) string {
	if server == "" {
		return name
	}
	for _, p := range []string{"mcp__" + server + "__", server + "_"} {
		if strings.HasPrefix(name, p) {
			return strings.TrimPrefix(name, p)
		}
	}
	return name
}
