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

package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/tap"
)

// clientGrace bounds the wait for the client pump after the server exits.
const clientGrace = 2 * time.Second

// cmdTap runs an MCP server as a child, forwarding stdio unchanged and
// recording tools/call traffic to --log. It exits with the child's code.
// After the log is complete it creates <log>.done, which the runner
// waits for before reading the log; <log>.pid tells the runner whether a
// tap without a marker is still finishing or was killed.
func cmdTap(args []string) int {
	logPath, env, rest, ok := parseTapFlags(args)
	if !ok {
		fmt.Fprintln(os.Stderr, "usage: kode-eval tap --log file [--env KEY=VALUE ...] -- <command> [args...]")
		return 2
	}
	// A client that dies (a run killed at its timeout) must not take the
	// tap down with SIGPIPE before it has written its log.
	signal.Ignore(syscall.SIGPIPE)
	_ = os.Remove(tap.DoneMarker(logPath))
	if err := os.WriteFile(tap.PIDFile(logPath), []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap:", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- the operator's (the runner's) path
	if err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap:", err)
		return 1
	}
	rec := tap.NewRecorder(logFile)
	var once sync.Once
	finish := func() { once.Do(func() { finishLog(rec, logFile, logPath) }) }

	cmd := exec.Command(rest[0], rest[1:]...) // #nosec G204 -- the operator's MCP server command
	cmd.Stderr = os.Stderr
	cmd.Env = serverEnv(os.Environ(), env)
	serverIn, err := cmd.StdinPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap:", err)
		return 1
	}
	serverOut, err := cmd.StdoutPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap:", err)
		return 1
	}
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap:", err)
		return 1
	}
	// Pass termination on, so the server closes its sandbox claim, and
	// finish the log at once: a client that signals tends to follow up
	// with SIGKILL (Claude Code does), which would lose the calls still
	// in flight and the done marker. A response arriving afterwards is
	// dropped; its call is already logged as unanswered.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		for s := range sigs {
			_ = cmd.Process.Signal(s)
			finish()
		}
	}()
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		// Client EOF: close the server's stdin, its cue to shut down.
		_ = tap.Pump(serverIn, os.Stdin, rec.FromClient)
		_ = serverIn.Close()
	}()
	_ = tap.Pump(os.Stdout, serverOut, rec.FromServer)
	waitErr := cmd.Wait()
	// A request read just as the server exited may not be recorded yet.
	// Give the client pump a moment; it can't be joined outright, since a
	// client that keeps stdin open would block it forever.
	select {
	case <-clientDone:
	case <-time.After(clientGrace):
	}
	finish()
	var exit *exec.ExitError
	if errors.As(waitErr, &exit) {
		return exit.ExitCode()
	}
	if waitErr != nil {
		return 1
	}
	return 0
}

// finishLog writes the unanswered calls, closes the log and creates the
// done marker. Records reaching the recorder later have nowhere to go:
// pending calls were flushed, and a write to the closed file fails.
func finishLog(rec *tap.Recorder, logFile *os.File, logPath string) {
	rec.Flush()
	if err := rec.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap: writing log:", err)
	}
	if err := logFile.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap: closing log:", err)
	}
	if err := os.WriteFile(tap.DoneMarker(logPath), nil, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap:", err)
	}
}

// serverEnv applies --env settings to the tap's own environment. The
// runner passes the server's environment here as well as to the harness,
// so what the server gets (no Google credentials for the k8s set) doesn't
// depend on how a harness merges an MCP server's env block: one that
// skipped empty values would leave the operator's ADC path in place.
func serverEnv(environ, set []string) []string {
	drop := map[string]bool{}
	var add []string
	for _, kv := range set {
		k, v, _ := strings.Cut(kv, "=")
		drop[k] = true
		if v != "" {
			add = append(add, kv)
		}
	}
	out := make([]string, 0, len(environ)+len(add))
	for _, kv := range environ {
		if k, _, _ := strings.Cut(kv, "="); !drop[k] {
			out = append(out, kv)
		}
	}
	return append(out, add...)
}

// parseTapFlags reads --log, the --env settings and the server command.
func parseTapFlags(args []string) (logPath string, env, rest []string, ok bool) {
	fs := flag.NewFlagSet("tap", flag.ContinueOnError)
	fs.StringVar(&logPath, "log", "", "JSONL file to write tool-call records to, truncated first (required)")
	fs.Func("env", "KEY=VALUE for the server's environment, repeatable; an empty VALUE unsets KEY", func(s string) error {
		if k, _, ok := strings.Cut(s, "="); !ok || k == "" {
			return fmt.Errorf("--env %q: want KEY=VALUE", s)
		}
		env = append(env, s)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return "", nil, nil, false
	}
	rest = fs.Args()
	return logPath, env, rest, logPath != "" && len(rest) > 0
}
