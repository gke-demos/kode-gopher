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

package runner

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/gke-demos/kode-gopher/dev/evals/corpus"
	"github.com/gke-demos/kode-gopher/dev/evals/tap"
)

// collectCalls reads a run's tap log and kode-gopher's capture records
// and joins them into Calls. The warning says what didn't line up.
func collectCalls(dir string, j job) ([]corpus.Call, string) {
	var warns []string
	var recs []tap.Record
	f, err := os.Open(filepath.Join(dir, "tap.jsonl")) // #nosec G304 -- the run's own dir
	switch {
	case os.IsNotExist(err):
		// The agent never started the server (or made no call).
	case err != nil:
		warns = append(warns, err.Error())
	default:
		recs, err = tap.ReadRecords(f)
		f.Close()
		if err != nil {
			warns = append(warns, "tap log: "+err.Error())
		}
	}
	calls := make([]corpus.Call, 0, len(recs))
	execs := 0
	for _, rec := range recs {
		c := corpus.FromTap(rec)
		c.RunID, c.Scenario, c.Model = j.id, j.s.ID, j.model
		if c.Tool == corpus.ExecTool {
			execs++
		}
		calls = append(calls, c)
	}
	corpus.Annotate(calls)
	caps, err := corpus.ReadCaptureDir(filepath.Join(dir, "capture"))
	if err != nil {
		warns = append(warns, "capture dir: "+err.Error())
	}
	matched := corpus.JoinCapture(calls, caps)
	if len(caps) >= corpus.CaptureLimit {
		warns = append(warns, fmt.Sprintf("%d capture records: kode-gopher's ring may have dropped some", len(caps)))
	}
	if matched != execs || len(caps) != execs {
		warns = append(warns, fmt.Sprintf("%d execute_go_code calls, %d capture records, %d matched", execs, len(caps), matched))
	}
	return calls, strings.Join(warns, "; ")
}

func writeSummary(path string, sum *Summary) error {
	runs := append([]corpus.Run(nil), sum.Runs...)
	sort.Slice(runs, func(i, j int) bool { return runs[i].RunID < runs[j].RunID })
	var b strings.Builder
	passed, graded := 0, 0
	for _, r := range runs {
		if r.Grade.Method != "none" {
			graded++
			if r.Grade.Passed {
				passed++
			}
		}
	}
	fmt.Fprintf(&b, "# kode-eval summary\n\n%d runs, %d graded, %d passed, $%.2f spent (agents and judge).\n\n", len(runs), graded, passed, sum.CostUSD)
	b.WriteString("| run | status | passed | graded by | cost | turns | exec calls | ok | build err | run err | tool err | snippets | reason |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	for _, r := range runs {
		fmt.Fprintf(&b, "| %s | %s | %v | %s | $%.3f | %d | %d | %d | %d | %d | %d | %d | %s |\n",
			r.RunID, r.Status, r.Grade.Passed, r.Grade.Method, r.CostUSD, r.Turns, r.Exec.Calls, r.Exec.OK,
			r.Exec.BuildErrors, r.Exec.RunErrors, r.Exec.ToolErrors, r.Exec.Snippets,
			strings.ReplaceAll(r.Grade.Reason, "|", "/"))
	}
	return os.WriteFile(path, []byte(b.String()), 0o600)
}

// secretRE matches credential-shaped text: an OAuth access token, a
// refresh token or private key in JSON (ADC files), a PEM private key.
var secretRE = regexp.MustCompile(`ya29\.[0-9A-Za-z_-]{20,}|\\?"refresh_token\\?"\s*:\s*\\?"[^"\\]{8,}|\\?"private_key\\?"\s*:\s*\\?"-----BEGIN|-----BEGIN [A-Z ]*PRIVATE KEY-----`)

// secretScan lists the files under a run dir holding credential-shaped
// text. A snippet that reads the forwarded ADC file (gcp set) or dumps
// its environment would put a credential in the transcript, the tap log
// and the corpus; the runner warns rather than rewriting the evidence.
func secretScan(dir string) []string {
	var hits []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, err := os.ReadFile(p) // #nosec G304 G122 -- the run's own dir, written by this process and its children
		if err == nil && secretRE.Match(b) {
			rel, _ := filepath.Rel(dir, p)
			hits = append(hits, rel)
		}
		return nil
	})
	return hits
}
