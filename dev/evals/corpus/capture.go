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

package corpus

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/gke-demos/kode-gopher/internal/mcp"
)

// CaptureLimit is kode-gopher's --capture-dir ring size (not a flag
// today). Each eval run gets its own capture directory, so a run would
// have to make this many execute_go_code calls before records drop.
const CaptureLimit = 200

// ReadCaptureDir reads the debug records `kode-gopher serve
// --capture-dir=<dir> --capture-mode=all` wrote, oldest first (file
// names sort by time, then sequence). A missing dir reads as none.
func ReadCaptureDir(dir string) ([]mcp.CaptureRecord, error) {
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if n := e.Name(); !e.IsDir() && strings.HasPrefix(n, "kg-capture-") && strings.HasSuffix(n, ".json") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	out := make([]mcp.CaptureRecord, 0, len(names))
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n)) // #nosec G304 -- the run's own capture dir
		if err != nil {
			return nil, err
		}
		var rec mcp.CaptureRecord
		if err := json.Unmarshal(b, &rec); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

// JoinCapture copies the server's view of each execute_go_code call
// (its status, e.g. normalize_error, and the stage a pre-build failure
// stopped at) onto the matching Call. A record matches the earliest
// unmatched call with the same source; calls must be in Seq order. Calls
// the server rejected as invalid input never reach the capture, so they
// don't take part (a rejected call would otherwise take its retry's
// record). Sources are compared as the capture stores them (see
// capturedForm), so a file over the capture's size limit still matches.
// It returns how many calls matched.
func JoinCapture(calls []Call, recs []mcp.CaptureRecord) int {
	used := make([]bool, len(recs))
	matched := 0
	for i := range calls {
		c := &calls[i]
		if c.Tool != ExecTool || c.CodeSHA256 == "" || c.ErrorKind == "tool:invalid_input" {
			continue
		}
		key := c.CodeSHA256
		if c.Files != nil {
			key = hashFiles(capturedForm(c.Files))
		}
		for j, rec := range recs {
			if used[j] || hashFiles(rec.Files) != key {
				continue
			}
			used[j] = true
			matched++
			c.CaptureStatus = rec.Status
			if rec.Stage != "done" {
				c.Stage = rec.Stage
			}
			if c.Outcome == OutcomeToolError && rec.Status != "" {
				c.ErrorKind = "tool:" + rec.Status
			}
			break
		}
	}
	return matched
}

// maxCapturedFileBytes is kode-gopher's per-file capture limit
// (internal/mcp/capture.go).
const maxCapturedFileBytes = 64 * 1024

// capturedForm returns files as kode-gopher's capture stores them
// (internal/mcp sanitizeCapturedFiles): paths under .kode-gopher dropped,
// each file cut to maxCapturedFileBytes at a rune boundary with a
// truncation marker. The call keeps its full source in Files.
func capturedForm(files map[string]string) map[string]string {
	out := make(map[string]string, len(files))
	for k, v := range files {
		clean := filepath.ToSlash(filepath.Clean(k))
		if clean == ".kode-gopher" || strings.HasPrefix(clean, ".kode-gopher/") {
			continue
		}
		if len(v) > maxCapturedFileBytes {
			cut := maxCapturedFileBytes
			for cut > 0 && !utf8.RuneStart(v[cut]) {
				cut--
			}
			v = v[:cut] + fmt.Sprintf("\n... [truncated %d bytes]", len(v)-cut)
		}
		out[k] = v
	}
	return out
}
