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

package tap

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestRecorderPairsCalls(t *testing.T) {
	var log bytes.Buffer
	r := NewRecorder(&log)
	clock := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return clock }

	r.FromClient([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	r.FromServer([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"x"}}`))
	r.FromClient([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"execute_go_code","arguments":{"code":"package x"}}}`))
	r.FromClient([]byte(`{"jsonrpc":"2.0","id":"s3","method":"tools/call","params":{"name":"lookup_package_docs","arguments":{"package":"fmt"}}}`))
	clock = clock.Add(1500 * time.Millisecond)
	// Responses out of order; a server notification in between.
	r.FromServer([]byte(`{"jsonrpc":"2.0","method":"notifications/message","params":{}}`))
	r.FromServer([]byte(`{"jsonrpc":"2.0","id":"s3","result":{"content":[{"type":"text","text":"doc"}]}}`))
	r.FromClient([]byte(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"execute_go_code","arguments":{}}}`))
	r.FromServer([]byte(`{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"bad"}}`))
	r.Flush()
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}

	recs, err := ReadRecords(&log)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 {
		t.Fatalf("got %d records, want 3 (initialize is not a tool call): %s", len(recs), log.String())
	}
	if recs[0].Seq != 1 || recs[0].Tool != "execute_go_code" || string(recs[0].Error) == "" || recs[0].LatencyMS != 1500 {
		t.Errorf("record 1 = %+v", recs[0])
	}
	if recs[1].Seq != 2 || recs[1].Tool != "lookup_package_docs" || string(recs[1].ID) != `"s3"` || !strings.Contains(string(recs[1].Result), "doc") {
		t.Errorf("record 2 = %+v", recs[1])
	}
	if recs[2].Seq != 3 || !recs[2].NoResponse {
		t.Errorf("record 3 = %+v, want an unanswered call", recs[2])
	}
}

func TestRecorderBatch(t *testing.T) {
	var log bytes.Buffer
	r := NewRecorder(&log)
	r.FromClient([]byte(`[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"a"}},{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"b"}}]`))
	r.FromServer([]byte(`[{"jsonrpc":"2.0","id":2,"result":{}},{"jsonrpc":"2.0","id":1,"result":{}}]`))
	recs, err := ReadRecords(&log)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[0].Tool != "a" || recs[1].Tool != "b" {
		t.Errorf("got %+v", recs)
	}
}

func TestPumpForwardsUnchanged(t *testing.T) {
	long := strings.Repeat("x", 200_000) // longer than the reader's buffer
	in := "{\"a\":1}\n" + long + "\nno trailing newline"
	var out bytes.Buffer
	var seen []string
	if err := Pump(&out, strings.NewReader(in), func(b []byte) { seen = append(seen, string(b)) }); err != nil {
		t.Fatal(err)
	}
	if out.String() != in {
		t.Error("output differs from input")
	}
	if len(seen) != 3 || len(seen[1]) != len(long)+1 {
		t.Errorf("inspected %d lines", len(seen))
	}
}

// TestWaitDoneZombie: a killed tap its parent hasn't reaped yet still
// answers signal 0; WaitDone must see it as gone, not wait out the
// timeout.
func TestWaitDoneZombie(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "tap.jsonl")
	cmd := exec.Command("sh", "-c", "exit 0")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Wait() }() // reap it at the end
	if err := os.WriteFile(PIDFile(logPath), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // it exits, unreaped
	start := time.Now()
	if got := WaitDone(logPath, 5*time.Second); got != Gone {
		t.Fatalf("WaitDone = %v, want Gone", got)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("WaitDone took %s for a zombie", d)
	}
}
