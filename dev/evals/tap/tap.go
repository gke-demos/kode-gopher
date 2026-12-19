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

// Package tap records MCP tool calls at the protocol boundary.
//
// The tap sits between an MCP client (the agent under test) and a stdio
// MCP server (kode-gopher serve), forwarding every newline-delimited
// JSON-RPC message unchanged in both directions. For each tools/call
// request it writes one Record, when the response arrives, holding the
// request's arguments, the full result (structured content included)
// and the wall time between the two. Because it reads the protocol, not
// an agent's transcript, every driver (Claude Code, core-agent, Gemini)
// yields the same capture.
package tap

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Record is one tools/call request and its response.
type Record struct {
	// Seq numbers calls in the order the client sent them, from 1.
	Seq       int             `json:"seq"`
	ID        json.RawMessage `json:"id"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Start     time.Time       `json:"start"`
	LatencyMS int64           `json:"latency_ms"`
	// Result is the JSON-RPC result (a CallToolResult); Error the
	// JSON-RPC error. NoResponse: the server never answered (the
	// session ended first).
	Result     json.RawMessage `json:"result,omitempty"`
	Error      json.RawMessage `json:"error,omitempty"`
	NoResponse bool            `json:"no_response,omitempty"`
}

// message is the subset of a JSON-RPC message the tap inspects.
type message struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

type callParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// Recorder pairs requests with responses and writes finished Records
// as JSON lines. Safe for concurrent use.
type Recorder struct {
	mu      sync.Mutex
	w       io.Writer
	seq     int
	pending map[string]*Record
	now     func() time.Time
	err     error
}

// NewRecorder writes Records to w.
func NewRecorder(w io.Writer) *Recorder {
	return &Recorder{w: w, pending: map[string]*Record{}, now: time.Now}
}

// Err returns the first write error, if any.
func (r *Recorder) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// FromClient inspects one client-to-server line.
func (r *Recorder) FromClient(line []byte) {
	for _, m := range decode(line) {
		if m.Method != "tools/call" || len(m.ID) == 0 {
			continue
		}
		var p callParams
		_ = json.Unmarshal(m.Params, &p)
		r.mu.Lock()
		r.seq++
		r.pending[string(m.ID)] = &Record{
			Seq: r.seq, ID: m.ID, Tool: p.Name, Arguments: p.Arguments, Start: r.now(),
		}
		r.mu.Unlock()
	}
}

// FromServer inspects one server-to-client line.
func (r *Recorder) FromServer(line []byte) {
	for _, m := range decode(line) {
		if m.Method != "" || len(m.ID) == 0 {
			continue // a request or notification from the server
		}
		r.mu.Lock()
		rec, ok := r.pending[string(m.ID)]
		if ok {
			delete(r.pending, string(m.ID))
			rec.LatencyMS = r.now().Sub(rec.Start).Milliseconds()
			rec.Result, rec.Error = m.Result, m.Error
			r.write(rec)
		}
		r.mu.Unlock()
	}
}

// Flush writes every unanswered call with NoResponse set, in Seq order.
func (r *Recorder) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	recs := make([]*Record, 0, len(r.pending))
	for _, rec := range r.pending {
		recs = append(recs, rec)
	}
	sort.Slice(recs, func(i, j int) bool { return recs[i].Seq < recs[j].Seq })
	for _, rec := range recs {
		rec.NoResponse = true
		rec.LatencyMS = r.now().Sub(rec.Start).Milliseconds()
		r.write(rec)
	}
	r.pending = map[string]*Record{}
}

// write must be called with r.mu held.
func (r *Recorder) write(rec *Record) {
	if r.err != nil {
		return
	}
	b, err := json.Marshal(rec)
	if err == nil {
		_, err = r.w.Write(append(b, '\n'))
	}
	r.err = err
}

// decode parses a line as one JSON-RPC message or a batch. Lines that
// aren't JSON-RPC are ignored (and still forwarded).
func decode(line []byte) []message {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil
	}
	if line[0] == '[' {
		var batch []message
		if json.Unmarshal(line, &batch) != nil {
			return nil
		}
		return batch
	}
	var m message
	if json.Unmarshal(line, &m) != nil {
		return nil
	}
	return []message{m}
}

// Pump copies newline-delimited messages from src to dst unchanged,
// calling inspect on each line after it is forwarded. It returns at EOF
// on src (nil) or on the first error. Lines may be any length.
func Pump(dst io.Writer, src io.Reader, inspect func([]byte)) error {
	br := bufio.NewReaderSize(src, 64*1024)
	var werr error
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			// Record before forwarding, and keep reading after dst
			// fails (the client died): the record of a call in flight
			// is the one a killed run needs, and a writer stuck on a
			// full pipe would never exit.
			inspect(line)
			if werr == nil {
				_, werr = dst.Write(line)
			}
		}
		if errors.Is(err, io.EOF) {
			return werr
		}
		if err != nil {
			return errors.Join(werr, err)
		}
	}
}

// ReadRecords parses a tap log, sorted by Seq.
func ReadRecords(r io.Reader) ([]Record, error) {
	var out []Record
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var rec Record
			if jerr := json.Unmarshal(line, &rec); jerr != nil {
				return nil, jerr
			}
			out = append(out, rec)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	return out, nil
}

// DoneMarker is the file the tap creates once its log at logPath is
// complete (the server exited and unanswered calls were flushed).
func DoneMarker(logPath string) string { return logPath + ".done" }

// PIDFile is the file the tap writing logPath records its process id in,
// so a waiter can tell a tap that is still finishing from one its client
// killed outright.
func PIDFile(logPath string) string { return logPath + ".pid" }

// Wait is how a wait for the tap ended.
type Wait int

const (
	// Done: the tap finished and its log is complete.
	Done Wait = iota
	// Gone: the tap died without finishing (killed by its client). Its log
	// holds every answered call; calls in flight at the kill are missing.
	Gone
	// TimedOut: the tap is still running, or never recorded its pid.
	TimedOut
)

// WaitDone waits up to timeout for the tap writing logPath to finish, and
// returns early once it has died without finishing.
func WaitDone(logPath string, timeout time.Duration) Wait {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(DoneMarker(logPath)); err == nil {
			return Done
		}
		if exited(PIDFile(logPath)) {
			// It may have finished between the two checks.
			if _, err := os.Stat(DoneMarker(logPath)); err == nil {
				return Done
			}
			return Gone
		}
		if time.Now().After(deadline) {
			return TimedOut
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// exited reports whether the process named in pidFile no longer exists.
// A missing or unreadable file reports false: no evidence either way.
func exited(pidFile string) bool {
	b, err := os.ReadFile(pidFile) // #nosec G304 -- a path the runner built
	if err != nil {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return false
	}
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return true
	}
	return zombie(pid)
}

// zombie reports whether pid has exited but not been reaped (state Z in
// /proc/<pid>/stat), which signal 0 still reaches. Off Linux, or when
// /proc can't be read, it reports false.
func zombie(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)) // #nosec G304 -- procfs path from a numeric pid
	if err != nil {
		return false
	}
	// pid (comm) state ...: comm may hold spaces and parens, so read the
	// state after the last ")".
	i := bytes.LastIndexByte(b, ')')
	return i >= 0 && i+2 < len(b) && b[i+2] == 'Z'
}
