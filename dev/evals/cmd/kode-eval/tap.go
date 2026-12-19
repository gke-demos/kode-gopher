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
	"syscall"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/tap"
)

// clientGrace bounds the wait for the client pump after the server exits.
const clientGrace = 2 * time.Second

// cmdTap runs an MCP server as a child, forwarding stdio unchanged and
// recording tools/call traffic to --log. It exits with the child's code.
// After the log is complete it creates <log>.done, which the runner
// waits for before reading the log.
func cmdTap(args []string) int {
	fs := flag.NewFlagSet("tap", flag.ContinueOnError)
	logPath := fs.String("log", "", "JSONL file to write tool-call records to, truncated first (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if *logPath == "" || len(rest) == 0 {
		fmt.Fprintln(os.Stderr, "usage: kode-eval tap --log file -- <command> [args...]")
		return 2
	}
	// A client that dies (a run killed at its timeout) must not take the
	// tap down with SIGPIPE before it has written its log.
	signal.Ignore(syscall.SIGPIPE)
	_ = os.Remove(tap.DoneMarker(*logPath))
	logFile, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) // #nosec G304 -- the operator's (the runner's) path
	if err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap:", err)
		return 1
	}
	rec := tap.NewRecorder(logFile)

	cmd := exec.Command(rest[0], rest[1:]...) // #nosec G204 -- the operator's MCP server command
	cmd.Stderr = os.Stderr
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
	// Pass termination on, so the server closes its sandbox claim.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		for s := range sigs {
			_ = cmd.Process.Signal(s)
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
	rec.Flush()
	if err := rec.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap: writing log:", err)
	}
	if err := logFile.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap: closing log:", err)
	}
	if err := os.WriteFile(tap.DoneMarker(*logPath), nil, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "kode-eval tap:", err)
	}
	var exit *exec.ExitError
	if errors.As(waitErr, &exit) {
		return exit.ExitCode()
	}
	if waitErr != nil {
		return 1
	}
	return 0
}
