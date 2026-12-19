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
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gke-demos/kode-gopher/dev/evals/tap"
)

// TestMain lets the tests run this binary as `kode-eval tap`.
func TestMain(m *testing.M) {
	if os.Getenv("KODE_EVAL_TAP_TEST") == "1" {
		os.Exit(cmdTap(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// server answers one tools/call after a delay, then exits.
const server = `read line; sleep 0.3; printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}]}}'`

const request = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"execute_go_code","arguments":{"code":"x"}}}` + "\n"

func startTap(t *testing.T, logPath string) *exec.Cmd {
	t.Helper()
	return startTapWith(t, logPath, server)
}

func startTapWith(t *testing.T, logPath, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "--log", logPath, "--", "sh", "-c", script) // #nosec G204 -- this test binary
	cmd.Env = append(os.Environ(), "KODE_EVAL_TAP_TEST=1")
	return cmd
}

func readLog(t *testing.T, logPath string) []tap.Record {
	t.Helper()
	if tap.WaitDone(logPath, 5e9) != tap.Done {
		t.Fatal("no done marker")
	}
	f, err := os.Open(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	recs, err := tap.ReadRecords(f)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func TestTapForwardsAndRecords(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "tap.jsonl")
	// A stale log from an earlier run is replaced, not appended to.
	if err := os.WriteFile(logPath, []byte(`{"seq":1,"tool":"stale"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := startTap(t, logPath)
	cmd.Stdin = strings.NewReader(request)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("tap: %v", err)
	}
	if !strings.Contains(string(out), `"text":"ok"`) {
		t.Errorf("client got %q", out)
	}
	recs := readLog(t, logPath)
	if len(recs) != 1 || recs[0].Tool != "execute_go_code" || recs[0].NoResponse || len(recs[0].Result) == 0 {
		t.Errorf("records = %+v", recs)
	}
}

// TestTapClientGone: the client dies with a call in flight (a run killed
// at its timeout). The tap must survive the broken pipe and still log the
// response.
func TestTapClientGone(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "tap.jsonl")
	cmd := startTap(t, logPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := stdin.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	_ = stdout.Close() // the client is gone before the response
	_ = stdin.Close()
	_ = cmd.Wait()
	recs := readLog(t, logPath)
	if len(recs) != 1 || recs[0].NoResponse || len(recs[0].Result) == 0 {
		t.Errorf("records = %+v", recs)
	}
}

// TestTapServerGone: the server exits without answering while the client
// keeps stdin open. The tap must still exit, and log the call as
// unanswered.
func TestTapServerGone(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "tap.jsonl")
	cmd := startTapWith(t, logPath, "read line; exit 0")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := stdin.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the tap did not exit after its server did")
	}
	recs := readLog(t, logPath)
	if len(recs) != 1 || !recs[0].NoResponse {
		t.Errorf("records = %+v", recs)
	}
}

// TestTapSignalThenKill: the client sends SIGTERM with a call in flight
// and SIGKILLs the tap soon after, as Claude Code does. The call must be
// in the log, as unanswered, with the done marker written, though the
// tap never got to its normal exit path.
func TestTapSignalThenKill(t *testing.T) {
	dir := t.TempDir()
	logPath, serverPID := filepath.Join(dir, "tap.jsonl"), filepath.Join(dir, "server.pid")
	// The server ignores SIGTERM, never answers and outlives the tap.
	cmd := startTapWith(t, logPath, `echo $$ > `+serverPID+`; trap '' TERM; read line; exec sleep 30`)
	t.Cleanup(func() { killPIDFile(serverPID) })
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := stdin.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // the request reaches the recorder
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if got := tap.WaitDone(logPath, time.Second); got != tap.Done {
		t.Fatalf("WaitDone = %v, want Done", got)
	}
	recs := readLog(t, logPath)
	if len(recs) != 1 || !recs[0].NoResponse || recs[0].Tool != "execute_go_code" {
		t.Errorf("records = %+v", recs)
	}
}

// killPIDFile kills the process whose pid a test server wrote.
func killPIDFile(path string) {
	b, err := os.ReadFile(path) // #nosec G304 -- the test's own file
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// TestTapServerEnv: --env sets and unsets the server's variables itself,
// whatever environment the harness handed the tap.
func TestTapServerEnv(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "tap.jsonl")
	script := `[ -z "${GOOGLE_APPLICATION_CREDENTIALS+set}" ] && [ "$HOME" = /empty ] && [ "$KEEP" = yes ] || exit 3`
	cmd := exec.Command(os.Args[0], "--log", logPath, "--env", "GOOGLE_APPLICATION_CREDENTIALS=", "--env", "HOME=/empty",
		"--", "sh", "-c", script) // #nosec G204 -- this test binary
	cmd.Env = append(os.Environ(), "KODE_EVAL_TAP_TEST=1", "GOOGLE_APPLICATION_CREDENTIALS=/operator/adc.json", "KEEP=yes")
	cmd.Stdin = strings.NewReader("")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("server saw the wrong environment: %v %s", err, out)
	}
	bad := exec.Command(os.Args[0], "--log", logPath, "--env", "=x", "--", "true") // #nosec G204 -- this test binary
	bad.Env = append(os.Environ(), "KODE_EVAL_TAP_TEST=1")
	if err := bad.Run(); err == nil {
		t.Error("--env without a key must be refused")
	}
}

// TestWaitDoneGone: a tap killed outright leaves no marker; WaitDone must
// see that its pid is gone and return without waiting out the timeout.
func TestWaitDoneGone(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "tap.jsonl")
	cmd := startTapWith(t, logPath, "read line; sleep 3")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ { // the pid file is written at start
		if _, err := os.Stat(tap.PIDFile(logPath)); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if got := tap.WaitDone(logPath, 300*time.Millisecond); got != tap.TimedOut {
		t.Fatalf("running tap: WaitDone = %v, want TimedOut", got)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	start := time.Now()
	if got := tap.WaitDone(logPath, 10*time.Second); got != tap.Gone {
		t.Fatalf("killed tap: WaitDone = %v, want Gone", got)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("WaitDone took %s for a dead tap", d)
	}
}
